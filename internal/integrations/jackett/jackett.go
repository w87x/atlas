// Package jackett searches torrent trackers through a local Jackett instance
// (the Torznab JSON API) and stages every result as a short t: token in the
// link store. Raw magnets and tracker links never enter the conversation:
// the download side (synology ds_add) resolves the token and pulls from
// Jackett itself.
package jackett

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"atlas/internal/linkstore"
	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// errNotConfigured is what every tool returns until a URL and API key are set.
var errNotConfigured = errors.New("Jackett is not configured — Settings → Integrations.")

// Defaults applied when the matching setting is 0.
const (
	defaultTimeoutSeconds        = 120 // whole-search cap
	defaultIndexerTimeoutSeconds = 20  // per-indexer fan-out cap
)

// indexerCacheTTL bounds how long a discovered indexer list is reused before a
// fresh discovery request is made.
const indexerCacheTTL = 10 * time.Minute

// maxResponseBytes caps what a single Jackett response may occupy in memory.
const maxResponseBytes = 8 << 20

// Service wires the torrent_search tool to the user's settings and the token
// store. Construct it with Settings and Links; a single Service is safe for
// concurrent searches — its only mutable state, the discovered-indexer cache,
// is guarded by mu.
type Service struct {
	Settings *settings.Store
	Links    *linkstore.Store
	// Sim: the runtime sim lane — searches answer from fixtures (see sim.go)
	// instead of a Jackett instance.
	Sim bool

	mu             sync.Mutex
	cachedIndexers []struct{ ID, Name string }
	cacheAt        time.Time
	cacheFor       string // URL\x00API key the cached list was discovered with
}

// config loads the Jackett settings and applies defaults. The zero value (or a
// missing URL/API key) means the user has not configured the integration.
func (s *Service) config(ctx context.Context) (settings.Jackett, error) {
	cfg := settings.Load(ctx, s.Settings, settings.KeyJackett, settings.DefaultJackett())
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if cfg.URL == "" || strings.TrimSpace(cfg.APIKey) == "" {
		if s.Sim { // the sim lane searches without a Jackett behind it
			if cfg.TimeoutSeconds <= 0 {
				cfg.TimeoutSeconds = defaultTimeoutSeconds
			}
			return cfg, nil
		}
		return cfg, errNotConfigured
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeoutSeconds
	}
	if cfg.IndexerTimeoutSeconds <= 0 {
		cfg.IndexerTimeoutSeconds = defaultIndexerTimeoutSeconds
	}
	return cfg, nil
}

// httpClient returns a fresh netguard-guarded client for cfg. Jackett usually
// lives on the LAN, so AllowPrivate is honoured; cfg.TimeoutSeconds is the
// per-request ceiling (each fan-out request is additionally bounded by its own
// per-indexer deadline).
func httpClient(cfg settings.Jackett) *http.Client {
	return netguard.Client(cfg.AllowPrivate, time.Duration(cfg.TimeoutSeconds)*time.Second)
}

// discover lists the indexers Jackett reports as configured. The dedicated
// listing endpoint (/api/v2.0/indexers) only answers logged-in dashboard
// sessions, so the list is read off a throwaway combined search's own
// Indexers metadata instead. The result is cached for indexerCacheTTL, and a
// settings change (different URL or API key) invalidates it immediately.
func (s *Service) discover(ctx context.Context, cfg settings.Jackett) ([]struct{ ID, Name string }, error) {
	if s.Sim {
		return s.simDiscover(ctx, cfg)
	}
	fp := cfg.URL + "\x00" + cfg.APIKey

	s.mu.Lock()
	if len(s.cachedIndexers) > 0 && time.Since(s.cacheAt) < indexerCacheTTL && s.cacheFor == fp {
		cached := append([]struct{ ID, Name string }(nil), s.cachedIndexers...)
		s.mu.Unlock()
		return cached, nil
	}
	s.mu.Unlock()

	p := url.Values{
		"apikey": {cfg.APIKey},
		"Query":  {"a"},
	}
	endpoint := cfg.URL + "/api/v2.0/indexers/all/results?" + p.Encode()
	var resp apiResponse
	if err := fetchJSON(ctx, httpClient(cfg), endpoint, &resp); err != nil {
		return nil, fmt.Errorf("discovering indexers: %w", err)
	}

	var found []struct{ ID, Name string }
	for _, ix := range resp.Indexers {
		if ix.ID == "" {
			continue
		}
		found = append(found, struct{ ID, Name string }{ix.ID, ix.Name})
	}
	if len(found) == 0 {
		return nil, errors.New("Jackett reports no configured indexers")
	}

	s.mu.Lock()
	s.cachedIndexers = found
	s.cacheAt = time.Now()
	s.cacheFor = fp
	s.mu.Unlock()

	return append([]struct{ ID, Name string }(nil), found...), nil
}

// fetchJSON GETs endpoint and decodes the JSON body into out. Beyond a 4xx it
// reports the status with a snippet of the body; the body read is capped.
func fetchJSON(ctx context.Context, hc *http.Client, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// searchIndexer queries one indexer ID (never "all" — the fan-out calls this
// per tracker) and returns its parsed results.
func searchIndexer(ctx context.Context, hc *http.Client, cfg settings.Jackett, indexer, query string, catID int) ([]apiResult, error) {
	p := url.Values{
		"apikey": {cfg.APIKey},
		"Query":  {query},
	}
	if catID > 0 {
		p.Set("Category[]", strconv.Itoa(catID))
	}
	endpoint := fmt.Sprintf("%s/api/v2.0/indexers/%s/results?%s", cfg.URL, url.PathEscape(indexer), p.Encode())
	var resp apiResponse
	if err := fetchJSON(ctx, hc, endpoint, &resp); err != nil {
		return nil, err
	}
	return resp.Results, nil
}

// apiResult is one torrent as Jackett's results API reports it.
type apiResult struct {
	Title        string `json:"Title"`
	Tracker      string `json:"Tracker"`
	CategoryDesc string `json:"CategoryDesc"`
	Size         int64  `json:"Size"`
	Seeders      int    `json:"Seeders"`
	PublishDate  string `json:"PublishDate"`
	MagnetUri    string `json:"MagnetUri"`
	Link         string `json:"Link"`
}

// apiResponse is the shape of every /api/v2.0/indexers/*/results reply. The
// same call that returns results also lists the indexers it polled — which is
// how discovery reads the tracker list.
type apiResponse struct {
	Results  []apiResult `json:"Results"`
	Indexers []struct {
		ID   string `json:"ID"`
		Name string `json:"Name"`
	} `json:"Indexers"`
}
