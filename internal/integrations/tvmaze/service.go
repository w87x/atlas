// Package tvmaze tracks TV series through the TVMaze public API: a persisted
// watchlist (keyed by TVMaze show ID, so renames never lose a show), next
// episodes and an air-date window over the tracked shows. No API key and no
// settings are required. The API allows roughly 20 requests per 10 s
// unauthenticated, which the strictly sequential per-show request pattern of
// these tools stays well under.
package tvmaze

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/netguard"
)

const (
	apiBase          = "https://api.tvmaze.com"
	clientTimeout    = 10 * time.Second
	maxResponseBytes = 8 << 20
)

// errNotFound is what a 404 decodes to; callers wrap it with the show they
// asked for ("show ID 169: not found") so the model gets guidance, not a code.
var errNotFound = errors.New("not found")

// trackedShow is one watchlist row: the TVMaze ID the entry is keyed by and
// the name as of the time it was added.
type trackedShow struct {
	ID   int
	Name string
}

// Service wires the TVMaze API client and the watchlist table. A single
// Service is safe for concurrent use: it holds no mutable state beyond the
// pool. Construct it with New; RegisterTools installs the tv_* tools.
type Service struct {
	db      *pgxpool.Pool
	client  *http.Client
	baseURL string // tests point this at a fake API server
	// Sim: the runtime sim lane — API answers come from fixtures (see sim.go).
	Sim bool
}

// New returns a TVMaze service that keeps its watchlist in db.
func New(db *pgxpool.Pool) *Service {
	return &Service{
		db:      db,
		client:  netguard.Client(false, clientTimeout),
		baseURL: apiBase,
	}
}

// get issues a GET against the API and decodes the JSON body into out. A 404
// decodes to errNotFound rather than the raw status; anything else non-OK is
// reported with its status code. The body read is capped.
func (s *Service) get(ctx context.Context, path string, out any) error {
	if s.Sim {
		return s.simGet(path, out)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("TVMaze API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TVMaze API: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// ── watchlist store ────────────────────────────────────────────────────────

// listTracked returns the tracked shows in the order they were added.
func (s *Service) listTracked(ctx context.Context) ([]trackedShow, error) {
	rows, err := s.db.Query(ctx, `SELECT tvmaze_id, name FROM tvmaze_watchlist ORDER BY added_at, tvmaze_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []trackedShow
	for rows.Next() {
		var t trackedShow
		if err := rows.Scan(&t.ID, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// addTracked records a show under its TVMaze ID. It reports false when the
// show was already tracked, in which case nothing changes.
func (s *Service) addTracked(ctx context.Context, id int, name string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO tvmaze_watchlist (tvmaze_id, name) VALUES ($1, $2)
		 ON CONFLICT (tvmaze_id) DO NOTHING`, id, name)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// removeTracked deletes a show by its TVMaze ID and reports whether a row was
// actually removed.
func (s *Service) removeTracked(ctx context.Context, id int) (bool, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM tvmaze_watchlist WHERE tvmaze_id = $1`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ── TVMaze API types ───────────────────────────────────────────────────────

type tvShow struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Premiered string `json:"premiered"`
	Summary   string `json:"summary"`
	Network   *struct {
		Name string `json:"name"`
	} `json:"network"`
	WebChannel *struct {
		Name string `json:"name"`
	} `json:"webChannel"`
	Embedded struct {
		NextEpisode     *tvEpisode `json:"nextepisode"`
		PreviousEpisode *tvEpisode `json:"previousepisode"`
	} `json:"_embedded"`
}

type tvEpisode struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Season  int    `json:"season"`
	Number  *int   `json:"number"` // null for specials
	Airdate string `json:"airdate"`
	Summary string `json:"summary"`
}

type searchResult struct {
	Score float64 `json:"score"`
	Show  tvShow  `json:"show"`
}

// ── resolution ─────────────────────────────────────────────────────────────

// resolveOneShow resolves a name or TVMaze ID to the full show record.
// Numeric strings are used as IDs directly; anything else is searched and the
// top result is the match. Errors guide the model: a miss points at tv_search.
func (s *Service) resolveOneShow(ctx context.Context, name string) (*tvShow, error) {
	if id, err := strconv.Atoi(name); err == nil {
		var sh tvShow
		if err := s.get(ctx, fmt.Sprintf("/shows/%d", id), &sh); err != nil {
			return nil, fmt.Errorf("show ID %d: %w", id, err)
		}
		return &sh, nil
	}
	var results []searchResult
	if err := s.get(ctx, "/search/shows?q="+url.QueryEscape(name), &results); err != nil {
		return nil, fmt.Errorf("search %q: %w", name, err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("no show found for %q — use tv_search to find the exact name", name)
	}
	sh := results[0].Show
	return &sh, nil
}

// ── formatting helpers ─────────────────────────────────────────────────────

// episodeCode renders the SxxEyy code downstream search flows parse; specials
// (no episode number) come out as "Sxx Special – name".
func episodeCode(ep *tvEpisode) string {
	if ep.Number == nil || *ep.Number == 0 {
		return fmt.Sprintf("S%02d Special – %s", ep.Season, ep.Name)
	}
	return fmt.Sprintf("S%02dE%02d – %s", ep.Season, *ep.Number, ep.Name)
}

// networkName picks a show's network or web channel, whichever it airs on.
func networkName(s tvShow) string {
	if s.Network != nil {
		return s.Network.Name
	}
	if s.WebChannel != nil {
		return s.WebChannel.Name
	}
	return "N/A"
}

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

func stripHTML(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

// truncate cuts s to at most n runes, marking a cut with an ellipsis.
func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n-1]) + "…"
}
