package acf

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	cf "github.com/w87x/acf"

	"atlas/internal/settings"
	"atlas/internal/web"
)

// Service is the acf client the way atlas wires it: the clearance cache is the
// main database, the engines read from Settings → Integrations (the "acf" key)
// and the browser panel, and Solve is what web.Solver demands — the web fetch
// ladder calls it for a wall and the result becomes a Page like any other
// rung's. Safe for concurrent use; the underlying cf.Client is rebuilt (cheap:
// the store is the pool, nothing opens a file) whenever the settings
// fingerprint changes.
type Service struct {
	Pool     *pgxpool.Pool
	Settings *settings.Store
	// DataDir anchors the cdp engine's persistent chrome profile (its
	// user-data-dir), so the browser's own reputation accumulates across
	// solves instead of being wiped every run. Empty = the acf default.
	DataDir string

	// Logf receives the solver's log output (level, source "acf", message).
	// Nil → the acf default (stderr).
	Logf func(level, source, format string, args ...any)

	mu     sync.Mutex
	client *cf.Client
	key    string // fingerprint of the settings the client was built from
	store  *PostgresStore
}

var _ web.Solver = (*Service)(nil)

// Solve fetches rawURL through the solver chain — cached clearance first, then
// the engine chain over whatever challenge it meets — and returns the page it
// clears to. It never errors because a challenge stood unsolved: acf reports
// that as a response (Cleared false, Finding set), the way the ladder wants to
// see it.
func (s *Service) Solve(ctx context.Context, rawURL string) (*web.Solved, error) {
	cl, err := s.clientFor(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := cl.Get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	ct := ""
	if resp.Header != nil {
		ct = resp.Header.Get("Content-Type")
	}
	return &web.Solved{
		FinalURL: resp.FinalURL, Status: resp.Status, ContentType: ct,
		Body: resp.Body, Cleared: resp.Cleared, FromCache: resp.FromCache,
		Engine: resp.Engine, Trail: resp.Trail,
	}, nil
}

// Available reports whether the ladder may reach for the solver: wired (a
// pool) and not disabled in settings. The goja engine needs nothing external,
// so a wired, enabled solver is always available.
func (s *Service) Available(ctx context.Context) bool {
	if s == nil || s.Pool == nil {
		return false
	}
	return !s.cfg(ctx).Disabled
}

// Sites lists the cached hosts: clearance expiry, hit counts and cookie
// totals. Used by cf_cache.
func (s *Service) Sites(ctx context.Context) ([]*cf.SiteInfo, error) {
	return s.storeFor().Sites(ctx)
}

// ClearSite drops the cookies and the clearance for a host: the next fetch of
// anything on it solves again.
func (s *Service) ClearSite(ctx context.Context, rawURL string) error {
	return s.storeFor().ClearSite(ctx, hostOf(rawURL))
}

// InvalidateClearance drops only the stored cf_clearance (the cookies stay).
func (s *Service) InvalidateClearance(ctx context.Context, rawURL string) error {
	return s.storeFor().InvalidateClearance(ctx, hostOf(rawURL))
}

// Cookies dumps the stored cookies for a host.
func (s *Service) Cookies(ctx context.Context, rawURL string) ([]*cf.Cookie, error) {
	return s.storeFor().Cookies(ctx, hostOf(rawURL))
}

// Attempts is the solve history for a host — the read side of the attempts the
// solver logs as it works: which engine took a run at the wall, what answered,
// how long it took. cf_cache shows it; a host that keeps failing names its own
// dead end instead of guessing.
func (s *Service) Attempts(ctx context.Context, rawURL string, limit int) ([]cf.Attempt, error) {
	return s.storeFor().Attempts(ctx, hostOf(rawURL), limit)
}

// sessionFor is the tracker side of the store: the user agent a clearance for
// rawURL's host is bound to, and the host's cookies. The clearance row is the
// source of truth for the agent — it carries what the client actually fetched
// with — and the settings formula (the same one clientFor builds the client
// from) only fills in when no clearance was ever stored for the host. The
// rutracker session sends this pair back on every request: a clearance
// presented under another user agent re-triggers the challenge.
func (s *Service) sessionFor(ctx context.Context, rawURL string) (string, []*cf.Cookie, error) {
	st := s.storeFor()
	host := hostOf(rawURL)
	ua := ""
	if cl, err := st.Clearance(ctx, host); err == nil && cl != nil {
		ua = cl.UserAgent
	}
	if ua == "" {
		ac := s.cfg(ctx)
		w := settings.Load(ctx, s.Settings, settings.KeyWeb, settings.Web{})
		ua = firstNonEmpty(ac.UserAgent, w.UserAgent)
	}
	cookies, err := st.Cookies(ctx, host)
	return ua, cookies, err
}

// Close releases the client (the store is the pool: nothing to close there).
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return nil
	}
	cl := s.client
	s.client, s.key = nil, ""
	return cl.Close()
}

func (s *Service) storeFor() *PostgresStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store == nil {
		s.store = NewPostgresStore(s.Pool)
	}
	return s.store
}

func (s *Service) cfg(ctx context.Context) settings.ACF {
	return settings.Load(ctx, s.Settings, settings.KeyACF, settings.ACF{})
}

// clientFor builds the cf.Client for the current settings. The fingerprint
// covers every setting that reaches the config — a changed UA, engine chain,
// TTL or endpoint rebuilds the client on the next call; unchanged, the one
// built client is kept.
func (s *Service) clientFor(ctx context.Context) (*cf.Client, error) {
	ac := s.cfg(ctx)
	w := settings.Load(ctx, s.Settings, settings.KeyWeb, settings.Web{})
	br := settings.Load(ctx, s.Settings, settings.KeyBrowser, settings.Browser{})

	fp, _ := json.Marshal(struct {
		AC  settings.ACF `json:"acf"`
		UA  string       `json:"ua"`
		CDP string       `json:"cdp"`
		Bin string       `json:"bin"`
	}{ac, w.UserAgent, br.RemoteURL, br.ChromeBin})

	s.mu.Lock()
	defer s.mu.Unlock()
	key := fmt.Sprintf("%x", sha256.Sum256(fp))
	if s.client != nil && s.key == key {
		return s.client, nil
	}
	if s.store == nil {
		s.store = NewPostgresStore(s.Pool)
	}
	profileDir := ""
	if s.DataDir != "" {
		profileDir = filepath.Join(s.DataDir, "acf-profile")
	}
	cc := cf.Config{
		Store:             s.store,
		UserAgent:         firstNonEmpty(ac.UserAgent, w.UserAgent),
		EngineOrder:       ac.Engines,
		CDPURL:            firstNonEmpty(ac.CDPURL, br.RemoteURL),
		Browser:           br.ChromeBin,
		BrowserProfileDir: profileDir,
		LLMBaseURL:        ac.LLMBaseURL,
		LLMModel:          ac.LLMModel,
		LLMKey:            ac.LLMKey,
		SolverURL:         ac.SolverURL,
		SolverKey:         ac.SolverKey,
		ClearanceTTL:      secs(ac.ClearanceTTL, cf.DefaultClearanceTTL),
		SolveTimeout:      secs(ac.SolveTimeout, cf.DefaultSolveTimeout),
		CDPTimeout:        secs(ac.CDPTimeout, cf.DefaultCDPTimeout),
	}
	if s.Logf != nil {
		cc.Logger = slog.New(logfHandler{s.Logf})
	}
	cl, err := cf.New(cc)
	if err != nil {
		return nil, fmt.Errorf("acf: build client: %w", err)
	}
	s.client, s.key = cl, key
	return cl, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func secs(v int, def time.Duration) time.Duration {
	if v > 0 {
		return time.Duration(v) * time.Second
	}
	return def
}

// hostOf reduces a host or URL to the host the store is keyed by.
func hostOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return raw
}

// logfHandler bridges the solver's slog output into atlas's log.
type logfHandler struct {
	fn func(level, source, format string, args ...any)
}

var _ slog.Handler = logfHandler{}

func (h logfHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h logfHandler) Handle(_ context.Context, r slog.Record) error {
	msg := r.Message
	r.Attrs(func(a slog.Attr) bool {
		msg += " " + a.Key + "=" + a.Value.String()
		return true
	})
	h.fn(logfLevel(r.Level), "acf", "%s", msg)
	return nil
}

func (h logfHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h logfHandler) WithGroup(string) slog.Handler      { return h }

func logfLevel(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l < slog.LevelInfo:
		return "debug"
	default:
		return "info"
	}
}
