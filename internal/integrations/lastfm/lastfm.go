// Package lastfm is the music-recall corner of atlas: tracks similar
// to ones the user names, an artist's top tracks and albums, and an album's
// tracklist — through Last.fm's public API on a fixed host. The free API key
// lives in settings and rides along on every request; everything here is a
// read-only client with no user-scoped data.
package lastfm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

const (
	apiBase          = "https://ws.audioscrobbler.com/2.0/"
	clientTimeout    = 10 * time.Second
	maxResponseBytes = 4 << 20
)

// errNotConfigured is what every tool returns until an API key is set.
var errNotConfigured = errors.New("Last.fm is not configured — Settings → Integrations.")

// Service wires the Last.fm API. Construct it with New; RegisterTools
// installs the lastfm_* tools. A single Service is safe for concurrent use:
// it holds only the settings store and an HTTP client.
type Service struct {
	Settings *settings.Store
	client   *http.Client
	baseURL  string // tests point this at a fake API
	// Sim: the runtime sim lane — API answers come from fixtures (see sim.go).
	Sim bool
}

// New returns a Last.fm service reading its API key from the settings store.
// The API is public, so the client never allows private destinations.
func New(st *settings.Store) *Service {
	return &Service{
		Settings: st,
		client:   netguard.Client(false, clientTimeout),
		baseURL:  apiBase,
	}
}

// config loads the API key. An empty key means the user has not configured
// the integration (jackett's convention).
func (s *Service) config(ctx context.Context) (settings.LastFM, error) {
	cfg := settings.Load(ctx, s.Settings, settings.KeyLastfm, settings.LastFM{})
	if strings.TrimSpace(cfg.APIKey) == "" {
		if s.Sim { // the sim lane reads without a key behind it
			return cfg, nil
		}
		return cfg, errNotConfigured
	}
	return cfg, nil
}

// call issues one API GET and decodes the JSON body into out. The api_key
// and format=json ride along on every call (the module's scheme). Last.fm
// reports API errors inside a 200's JSON — callers read Error/Message out of
// out; gateway failures come back as HTML and surface as HTTP errors, the
// module's convention.
func (s *Service) call(ctx context.Context, apiKey string, params url.Values, out any) error {
	if s.Sim {
		return s.simCall(params, out)
	}
	params.Set("api_key", apiKey)
	params.Set("format", "json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("Last.fm API: %w", err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("Last.fm API: HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("Last.fm API: decode response: %w", err)
	}
	return nil
}

// ├── helpers (the module's, kept as-is) ─────────────────────────────────────

// parseArtistTrack splits "Artist - Track" on the first " - ".
func parseArtistTrack(s string) (artist, track string) {
	idx := strings.Index(s, " - ")
	if idx < 0 {
		return "", s // no separator — caller should surface the format error
	}
	return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+3:])
}

// roundPct snaps a 0–1 match ratio to a percentage with one decimal.
func roundPct(v float64) float64 {
	return float64(int(v*1000+0.5)) / 10
}

// formatDuration renders Last.fm's seconds-as-string as m:ss.
func formatDuration(s string) string {
	if s == "" || s == "0" {
		return ""
	}
	var sec int
	fmt.Sscanf(s, "%d", &sec)
	if sec == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}
