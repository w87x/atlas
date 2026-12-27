// Package flaresolverr drives a self-hosted FlareSolverr instance (usually on
// the LAN at http://127.0.0.1:8191) to pass the Cloudflare / DDoS-Guard
// challenge in front of a page, and hands back the clearance cookies that a
// plain HTTP client can reuse.
//
// CONTRACT, straight from the FlareSolverr README: the clearance cookies and
// the solution user agent are one unit. A request that carries the cookies
// under a different user agent re-triggers the challenge, so every consumer
// must send Solution.UA together with Solution.Cookies on each request —
// including the one it retries after the solve. A reply with cookies but no
// user agent (or the other way around) is therefore a failure, not a partial
// success, and Solve reports it as one.
//
// There is one FlareSolverr service and one answer to where it lives: the
// endpoint is resolved by a three-step chain (see resolve) — the flaresolverr
// settings key, then the web fetcher panel (settings key "web", where a user
// may have already entered the URL for web_fetch), then a zero-config probe
// of the default bind. A solver that works for web_fetch therefore works for
// rutracker too, without a second place to configure it.
//
// internal/web keeps its own fetch-through FlareSolverr client by design:
// the web fetcher wants the rendered HTML of a page, while the consumers of
// this package want the cookies and the user agent so their own direct
// requests pass; the two clients only share the resolution chain above.
//
// Each request.get spins up a fresh headless browser, which is why solving is
// rare by design here: the mutex serializes concurrent calls, and a short
// per-host cache hands the finished solution to the callers that waited, so a
// burst of challenged requests costs one browser run, not one per request.
// Consumers on their side solve only when a challenge was actually detected,
// never per request.
package flaresolverr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// errNotConfigured is what Solve reports when no step of the resolution
// chain yielded a URL: not the flaresolverr key, not the web key, and the
// probe of the default bind found nothing either.
var errNotConfigured = errors.New("FlareSolverr is not configured — Settings → Integrations.")

const (
	// defaultTimeoutSeconds is the solve deadline when the setting is 0.
	defaultTimeoutSeconds = 60

	// defaultBind is the well-known FlareSolverr bind — what every
	// FlareSolverr container listens on. The zero-config step of the
	// resolution chain probes it with one cheap GET /health.
	defaultBind = "http://127.0.0.1:8191"

	// probeTimeout is the /health probe deadline: long enough for a LAN
	// round trip, short enough that a refused or hung bind costs the caller
	// that triggered the probe almost nothing.
	probeTimeout = 3 * time.Second

	// probeTTL bounds how long one probe of the default bind is trusted,
	// found or not: a user who starts the container later gets picked up
	// within this window, and a refused dial is practically free, but a hung
	// port must not be re-dialled on every solve either.
	probeTTL = 10 * time.Minute

	// maxTimeoutSlackSeconds is added on top of the solve deadline for the
	// HTTP client only. FlareSolverr itself enforces maxTimeout and answers
	// right at that moment, so cutting the connection at exactly the same
	// instant would race a solved-but-undelivered reply.
	maxTimeoutSlackSeconds = 10

	// solutionTTL bounds how long a solved clearance is reused without
	// starting another browser. Long enough that a burst of challenged
	// requests shares one solve; short enough that a clearance the site has
	// already forgotten is replaced rather than served to every caller for
	// hours.
	solutionTTL = 5 * time.Minute

	// maxResponseBytes caps the JSON reply. returnOnlyCookies keeps the body
	// small, but the endpoint is user-configured: a wrong URL may answer with
	// an arbitrary page, and a runaway reply must be an error, not a memory
	// sink.
	maxResponseBytes = 1 << 20
)

// Service talks to the FlareSolverr instance resolved from the settings. It
// is safe for concurrent use.
type Service struct {
	Settings *settings.Store

	// ProbeURL overrides the default bind the zero-config step probes; tests
	// point it at an httptest fake. Empty → defaultBind.
	ProbeURL string

	mu       sync.Mutex
	cache    map[string]cacheEntry // host → the latest solution
	probeURL string                // the default bind once a probe found it; "" while none was found
	probeAt  time.Time             // when the default bind was last probed
}

// cacheEntry is one remembered solution and when it was solved.
type cacheEntry struct {
	sol Solution
	at  time.Time
}

// Solution is one solved challenge: the cookies to send with every request
// and the user agent they are bound to (see the package contract).
type Solution struct {
	Cookies []Cookie
	UA      string
}

// Cookie is one clearance cookie by name and value. The other fields of the
// FlareSolverr reply (domain, expiry, path) are dropped on purpose: the
// consumer reaches one known host, the domain binding was decided when it
// picked the URL to solve, and the browser that produced the cookie stores
// nothing that outlives the session anyway.
type Cookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// resolve returns the settings with the URL filled in by the three-step
// chain, applying the defaults. There is one FlareSolverr service and one
// answer to where it lives — a solver that works for web_fetch must work for
// rutracker too:
//
//  1. the flaresolverr key — the explicit override, it wins;
//  2. the web key (settings.Web.FlareSolverrURL) — the web fetcher panel is
//     where a user may have already told atlas where the solver lives; that
//     is where it lives, period;
//  3. a zero-config probe of the default bind — the same behavior the web
//     fetcher gives a user who just runs the FlareSolverr container.
//
// Timeout and AllowPrivate keep coming from the flaresolverr key alone: the
// web key has no equivalents, and the defaults (60 s, private allowed) are
// right for a LAN service. Only when no step yields a URL is the solver not
// configured. The caller holds mu (the probe caches under it).
func (s *Service) resolve(ctx context.Context) (settings.FlareSolverr, error) {
	cfg := settings.Load(ctx, s.Settings, settings.KeyFlaresolverr, settings.DefaultFlaresolverr())
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeoutSeconds
	}
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if cfg.URL != "" {
		return cfg, nil
	}
	if web := settings.Load(ctx, s.Settings, settings.KeyWeb, settings.Web{}); strings.TrimSpace(web.FlareSolverrURL) != "" {
		cfg.URL = strings.TrimRight(strings.TrimSpace(web.FlareSolverrURL), "/")
		return cfg, nil
	}
	cfg.URL = s.probe(ctx)
	if cfg.URL == "" {
		return cfg, errNotConfigured
	}
	return cfg, nil
}

// probe looks for FlareSolverr on the default bind with one cheap GET
// /health (the same idiom as the web fetcher, see internal/web/fetch.go
// resolveFlare). Loopback stays reachable through the netguard client with
// private addresses allowed, because the default bind is this host. The
// result — found or refused — is trusted for probeTTL, so a user who starts
// the container later is picked up within the window while a hung port is
// not re-dialled on every solve. The caller holds mu.
func (s *Service) probe(ctx context.Context) string {
	if s.probeURL != "" || time.Since(s.probeAt) < probeTTL {
		return s.probeURL // a hit, or a fresh negative: trust it for the TTL
	}
	base := strings.TrimRight(s.ProbeURL, "/")
	if base == "" {
		base = defaultBind
	}
	s.probeAt = time.Now()
	c, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(c, http.MethodGet, base+"/health", nil)
	resp, err := netguard.Client(true, probeTimeout).Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			s.probeURL = base
		}
	}
	return s.probeURL
}

// Configured reports whether a solver endpoint can be resolved right now:
// the explicit key, the web key, or a probe hit on the default bind — any of
// the three counts.
func (s *Service) Configured(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.resolve(ctx)
	return err == nil
}

// Solve passes the challenge in front of rawURL and returns the clearance
// cookies with the user agent they are bound to. The whole call runs under
// mu: a browser is memory-heavy, so concurrent callers queue instead of
// racing each other into a second one, and a caller that queued behind a
// finished solve of the same host finds it in the cache and starts no browser
// of its own. The clearance is domain-bound, so the cache is keyed by host:
// solving any URL of the host clears them all.
func (s *Service) Solve(ctx context.Context, rawURL string) (Solution, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return Solution{}, fmt.Errorf("FlareSolverr cannot solve for %q: not an absolute URL", rawURL)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.cache[u.Hostname()]; ok && time.Since(e.at) < solutionTTL {
		return e.sol, nil
	}
	cfg, err := s.resolve(ctx)
	if err != nil {
		return Solution{}, err
	}
	sol, err := solveOnce(ctx, cfg, rawURL)
	if err != nil {
		return Solution{}, err
	}
	if s.cache == nil {
		s.cache = map[string]cacheEntry{}
	}
	s.cache[u.Hostname()] = cacheEntry{sol: sol, at: time.Now()}
	return sol, nil
}

// solveRequest is the request.get command. returnOnlyCookies keeps the reply
// small: the HTML body is never used, only the cookies and the user agent are
// harvested.
type solveRequest struct {
	Cmd               string `json:"cmd"`
	URL               string `json:"url"`
	MaxTimeout        int    `json:"maxTimeout"`
	ReturnOnlyCookies bool   `json:"returnOnlyCookies"`
}

// solveResponse is the subset of the FlareSolverr reply this package needs.
// The status/message pair is checked before anything in solution is trusted.
type solveResponse struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Solution struct {
		Cookies []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"cookies"`
		UserAgent string `json:"userAgent"`
	} `json:"solution"`
}

// solveOnce performs one request.get against the configured instance.
func solveOnce(ctx context.Context, cfg settings.FlareSolverr, target string) (Solution, error) {
	payload, err := json.Marshal(solveRequest{
		Cmd:               "request.get",
		URL:               target,
		MaxTimeout:        cfg.TimeoutSeconds * 1000, // FlareSolverr wants milliseconds
		ReturnOnlyCookies: true,
	})
	if err != nil {
		return Solution{}, err
	}
	// FlareSolverr is a LAN service, hence the netguard client with
	// AllowPrivate honoured from the settings.
	hc := netguard.Client(cfg.AllowPrivate, time.Duration(cfg.TimeoutSeconds+maxTimeoutSlackSeconds)*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL+"/v1", bytes.NewReader(payload))
	if err != nil {
		return Solution{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return Solution{}, fmt.Errorf("reaching FlareSolverr at %s: %w", cfg.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Solution{}, fmt.Errorf("FlareSolverr answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return Solution{}, err
	}
	if len(body) > maxResponseBytes {
		return Solution{}, fmt.Errorf("FlareSolverr reply exceeds %d bytes", maxResponseBytes)
	}
	var reply solveResponse
	if err := json.Unmarshal(body, &reply); err != nil {
		return Solution{}, fmt.Errorf("decoding the FlareSolverr reply: %w", err)
	}
	if reply.Status != "ok" {
		if strings.TrimSpace(reply.Message) == "" {
			reply.Message = "no message was given"
		}
		// The message is the human-readable reason (bad URL, timeout, solver
		// crash); passing it through instead of a generic failure keeps the
		// fix actionable.
		return Solution{}, fmt.Errorf("FlareSolverr could not solve the challenge: %s", reply.Message)
	}

	var sol Solution
	for _, c := range reply.Solution.Cookies {
		if c.Name == "" || c.Value == "" {
			continue // a cookie with no name or value is nothing to send
		}
		sol.Cookies = append(sol.Cookies, Cookie{Name: c.Name, Value: c.Value})
	}
	sol.UA = strings.TrimSpace(reply.Solution.UserAgent)
	if len(sol.Cookies) == 0 {
		return Solution{}, errors.New("FlareSolverr returned no cookies, so the solve produced no clearance")
	}
	if sol.UA == "" {
		// The README contract: the cookies only work under the exact user
		// agent the challenge was solved with. Without it the cookies are
		// unusable, so this is a failure, not a partial success.
		return Solution{}, errors.New("FlareSolverr returned no user agent, so the clearance cookies cannot be used (they must travel under the exact user agent of the solve)")
	}
	return sol, nil
}
