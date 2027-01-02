// Package rutracker searches rutracker.org (a large Russian torrent tracker)
// with the forum account the user configured, and turns a chosen torrent into a
// magnet staged as a t: token in the link store. Raw magnets and tracker links
// never enter the conversation: the download side (synology ds_add) resolves the
// token and pulls the torrent itself.
//
// The real rutracker.org is unreachable from the development sandbox (the
// network proxy blocks it), so the client is verified entirely against
// httptest fakes that mimic the three documented endpoints: forum/login.php,
// forum/tracker.php and forum/dl.php. The endpoint mechanics — the Russian
// submit button value, the bb_data session cookie, the windows-1251 search
// table — come from reference implementations of the rutracker web forum.
//
// The site sits behind Cloudflare / DDoS-Guard interstitials. A challenge is
// detected (isChallenge), solved once through a ChallengeSolver (the Solver
// field), and the retried request carries the clearance cookies together with
// the user agent they were solved under — the solver contract: a clearance
// under another user agent re-triggers the challenge, so the pair always
// travels together. The app wires the built-in acf solver into the knob
// (acf.NewTrackerSolver), so a challenge on the tracker is solved in place;
// a Service with no solver turns a challenge into an honest not-configured
// error.
package rutracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html/charset"

	"atlas/internal/linkstore"
	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// errNotConfigured is what every tool returns until a username and password
// are set.
var errNotConfigured = errors.New("Rutracker is not configured — Settings → Integrations.")

// errSessionExpired marks a reply that is the login page instead of what was
// asked for: the bb_data cookie died and one fresh login may fix it.
var errSessionExpired = errors.New("rutracker session expired")

// errChallenge marks a reply that is a Cloudflare / DDoS-Guard interstitial
// instead of what was asked for: the session needs a fresh clearance (see
// solveChallengeLocked) and one retry.
var errChallenge = errors.New("the site demanded a Cloudflare challenge")

// Defaults applied when the matching setting is 0.
const defaultTimeoutSeconds = 30

// maxResponseBytes caps what a single reply may occupy in memory; a search
// page is a few hundred kilobytes at most, a .torrent file far less.
const maxResponseBytes = 8 << 20

// userAgent is sent because sites commonly reject the default Go client
// string before any of the interesting logic is reached.
const userAgent = "Mozilla/5.0 (compatible; atlas)"

// Solution is one solved challenge: the cookies to send with every request
// and the user agent they are bound to (see the ChallengeSolver contract).
type Solution struct {
	Cookies []SolutionCookie
	UA      string
}

// SolutionCookie is one clearance cookie by name and value. The other fields
// of a solver's reply (domain, expiry, path) are dropped on purpose: the
// consumer reaches one known host, the domain binding was decided when it
// picked the URL to solve, and the browser that produced the cookie stores
// nothing that outlives the session anyway.
type SolutionCookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ChallengeSolver is the call surface rutracker needs from a challenge solver:
// pass the challenge in front of rawURL and return the clearance cookies
// together with the user agent they are bound to. It is an interface so tests
// can stub the solver and count solves; nil means "not wired" and behaves
// like a solver that is not configured.
type ChallengeSolver interface {
	Solve(ctx context.Context, rawURL string) (Solution, error)
}

// Service wires the rutracker tools to the settings and the token store.
// Construct it with Settings and Links; a single Service is safe for
// concurrent use — its mutable state, the session snapshot (the bb_data
// cookie and, once a challenge was solved, the clearance pair), is guarded by
// mu, and a login or a solve never runs twice for one expiry.
type Service struct {
	Settings *settings.Store
	Links    *linkstore.Store
	// Solver passes Cloudflare / DDoS-Guard challenges for the tracker (a
	// ChallengeSolver). nil (the default — the built-in acf solver serves the
	// web fetch ladder, not the tracker client) is tolerated and turns a
	// challenge into an honest not-configured error.
	Solver ChallengeSolver
	// Sim: the runtime sim lane — search and fetch answer from fixtures (see
	// sim.go) instead of the tracker.
	Sim bool

	mu       sync.Mutex
	sess     session
	solveGen int // bumped by every successful solve; callers compare it to tell a solved challenge from their own
}

// session is the state every request must carry: the bb_data forum cookie,
// and once a challenge was solved the clearance cookies together with the
// user agent they are bound to. The pair travels as one unit (the solver
// contract: a clearance under another user agent re-triggers the challenge),
// so ua is stored beside cf, not in a separate knob.
type session struct {
	cookie string            // bb_data value of the current session; "" = not logged in yet
	cf     map[string]string // challenge clearance cookies by name
	ua     string            // the user agent the clearance was solved under; "" = the default
}

// userAgent is the UA every request of this session sends.
func (s session) userAgent() string {
	if s.ua != "" {
		return s.ua
	}
	return userAgent
}

// cookieHeader merges bb_data with the clearance cookies. The order is
// deterministic (sorted cookie names after bb_data) so a logged request
// reads the same every time.
func (s session) cookieHeader() string {
	parts := make([]string, 0, len(s.cf)+1)
	if s.cookie != "" {
		parts = append(parts, "bb_data="+s.cookie)
	}
	names := make([]string, 0, len(s.cf))
	for name := range s.cf {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		parts = append(parts, name+"="+s.cf[name])
	}
	return strings.Join(parts, "; ")
}

// apply sets the headers every request of this session carries.
func (s session) apply(req *http.Request) {
	req.Header.Set("User-Agent", s.userAgent())
	if ch := s.cookieHeader(); ch != "" {
		req.Header.Set("Cookie", ch)
	}
}

// SearchQuery is one tracker.php lookup. MinSeeders and Limit are applied
// client-side after the page is parsed, because the site itself has no
// server-side equivalents.
type SearchQuery struct {
	Query      string
	Offset     int    // first result to show (the start= parameter)
	Sort       string // seeds (default) | date | size | downloads | title
	MinSeeders int
	Limit      int // 0 = keep everything the page holds
}

// sortParams maps the friendly sort names to the s (column) and o (order)
// parameters the tracker understands; o=2 is descending, o=1 ascending.
var sortParams = map[string][2]string{
	"seeds":     {"10", "2"},
	"date":      {"1", "2"},
	"size":      {"7", "2"},
	"downloads": {"4", "2"},
	"title":     {"2", "1"},
}

// config loads the rutracker settings and applies defaults. A missing
// username or password means the user has not configured the integration.
func (s *Service) config(ctx context.Context) (settings.Rutracker, error) {
	cfg := settings.Load(ctx, s.Settings, settings.KeyRutracker, settings.DefaultRutracker())
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		// The site is behind mirrors in many countries; the default keeps the
		// plain setting working, and BaseURL lets the user point at the mirror
		// that answers for them.
		cfg.BaseURL = "https://rutracker.org"
	}
	if strings.TrimSpace(cfg.Username) == "" || strings.TrimSpace(cfg.Password) == "" {
		return cfg, errNotConfigured
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeoutSeconds
	}
	return cfg, nil
}

// httpClient returns a netguard-guarded client that never follows redirects.
// That is deliberate: the login POST answers 302 and its Set-Cookie must be
// read off that very response, and the search/download endpoints redirect
// only when the session died — following would silently render the login page
// as if it were the payload.
func httpClient(cfg settings.Rutracker) *http.Client {
	c := netguard.Client(cfg.AllowPrivate, time.Duration(cfg.TimeoutSeconds)*time.Second)
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// login establishes a fresh session.
func (s *Service) login(ctx context.Context, cfg settings.Rutracker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.loginLocked(ctx, cfg)
	return err
}

// loginLocked performs the login POST and stores the bb_data cookie. The
// caller holds mu, so concurrent searches that all find the session dead still
// log in exactly once. The POST itself can be challenged; one solve and one
// retry handle that, and the bb_data that comes back rides in the same solved
// session — the clearance and the forum cookie are one snapshot from then on.
func (s *Service) loginLocked(ctx context.Context, cfg settings.Rutracker) (session, error) {
	cookie, err := s.loginAttempt(ctx, cfg)
	if errors.Is(err, errChallenge) {
		if err := s.solveChallengeLocked(ctx, cfg); err != nil {
			return session{}, err
		}
		cookie, err = s.loginAttempt(ctx, cfg)
	}
	if err != nil {
		return session{}, err
	}
	s.sess.cookie = cookie
	return s.sess, nil
}

// loginAttempt POSTs the login form once, with the headers the current
// session dictates. The caller holds mu.
func (s *Service) loginAttempt(ctx context.Context, cfg settings.Rutracker) (string, error) {
	form := url.Values{
		"login_username": {cfg.Username},
		"login_password": {cfg.Password},
		// The literal Russian submit button value the site expects; the form
		// is rejected without it.
		"login": {"Вход"},
	}
	endpoint := cfg.BaseURL + "/forum/login.php"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.sess.apply(req)

	resp, err := httpClient(cfg).Do(req)
	if err != nil {
		return "", fmt.Errorf("rutracker login request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := readCapped(resp)
	if err != nil {
		return "", err
	}
	if isChallenge(resp.StatusCode, resp.Header, body) {
		return "", errChallenge
	}

	// A successful login answers 302 with a bb_data session cookie. A 307,
	// or any reply that carries no bb_data cookie, means the site refused the
	// credentials or demanded a captcha — atlas cannot solve captchas, so
	// this is an honest dead end rather than a retry loop.
	var cookie string
	for _, c := range resp.Cookies() {
		if c.Name == "bb_data" && c.Value != "" {
			cookie = c.Value
		}
	}
	if cookie == "" {
		return "", fmt.Errorf("rutracker login failed (HTTP %d): wrong username or password, or the site demanded a captcha, which atlas cannot solve", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("rutracker login failed with HTTP %d", resp.StatusCode)
	}
	return cookie, nil
}

// session returns the current session snapshot together with the solve
// generation it was taken at, logging in when there is no session yet. The
// generation lets a caller later tell whether a challenge it ran into was
// already solved by another goroutine while its request was in flight.
func (s *Service) session(ctx context.Context, cfg settings.Rutracker) (session, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess.cookie != "" {
		return s.sess, s.solveGen, nil
	}
	sess, err := s.loginLocked(ctx, cfg)
	if err != nil {
		return session{}, 0, err
	}
	return sess, s.solveGen, nil
}

// refresh renews the session after a request reported the old cookie dead.
// stale is the cookie that failed: when another goroutine already re-logged
// in, its fresh cookie is reused and no second POST is made. The clearance
// of a solved challenge survives a re-login — both live in one session.
func (s *Service) refresh(ctx context.Context, cfg settings.Rutracker, stale string) (session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess.cookie != "" && s.sess.cookie != stale {
		return s.sess, nil
	}
	return s.loginLocked(ctx, cfg)
}

// withSession runs fn with the current session snapshot and, when fn reports
// the session dead or the site challenged, repairs the session once and runs
// fn again. One retry of one kind is the whole story: a challenge that
// survives its solve, or a second expiry, means something else is wrong, and
// looping would only hammer the site.
func (s *Service) withSession(ctx context.Context, cfg settings.Rutracker, fn func(sess session) error) error {
	sess, gen, err := s.session(ctx, cfg)
	if err != nil {
		return err
	}
	err = fn(sess)
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, errChallenge):
		sess, err = s.resolveChallenge(ctx, cfg, gen)
	case errors.Is(err, errSessionExpired):
		sess, err = s.refresh(ctx, cfg, sess.cookie)
	default:
		return err
	}
	if err != nil {
		return err
	}
	return fn(sess)
}

// resolveChallenge renews the challenge clearance. gen is the solve
// generation the failed request ran at: a caller that had to wait on mu
// while another goroutine solved the same challenge finds the generation
// bumped and reuses that solution instead of starting a second browser —
// concurrent challenges collapse into exactly one solve.
func (s *Service) resolveChallenge(ctx context.Context, cfg settings.Rutracker, gen int) (session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.solveGen != gen {
		return s.sess, nil
	}
	if err := s.solveChallengeLocked(ctx, cfg); err != nil {
		return session{}, err
	}
	return s.sess, nil
}

// solveChallengeLocked asks the solver for a fresh clearance of the tracker
// root and records it in the session. The caller holds mu. Solving BaseURL is
// enough: the clearance cookie is domain-bound, so every forum path inherits
// it — which is also why solves stay rare, one per challenge, not per
// request.
func (s *Service) solveChallengeLocked(ctx context.Context, cfg settings.Rutracker) error {
	if s.Solver == nil {
		// Both facts, honestly: the site demanded a Cloudflare-style
		// interstitial, and no solver is wired for the tracker client.
		return errors.New("rutracker is behind a Cloudflare / DDoS-Guard challenge and no challenge solver is wired for the tracker client")
	}
	sol, err := s.Solver.Solve(ctx, cfg.BaseURL)
	if err != nil {
		// An unreachable solver surfaces its own reason here, which names
		// the missing piece too.
		return fmt.Errorf("solving the Cloudflare challenge: %w", err)
	}
	cf := make(map[string]string, len(sol.Cookies))
	for _, c := range sol.Cookies {
		if c.Name != "" && c.Value != "" {
			cf[c.Name] = c.Value
		}
	}
	if sol.UA == "" {
		// The contract needs the user agent the clearance is bound to; the
		// wiring enforces it, a stub may not. Cookies may ride empty: a wall
		// can fall without leaving a cookie behind (see acf.TrackerSolver),
		// and the session then sends the bound agent alone.
		return errors.New("the solver's solution carries no user agent")
	}
	s.sess.cf = cf
	s.sess.ua = sol.UA
	s.solveGen++
	return nil
}

// challengeBodyBytes bounds the body sniff: a challenge page is a few
// kilobytes of HTML, so the first 64 KiB say everything a full scan would.
const challengeBodyBytes = 64 << 10

// challengeMarkers are the strings Cloudflare and DDoS-Guard leave in their
// interstitial pages.
var challengeMarkers = []string{
	"Just a moment",
	"challenge-platform",
	"__cf_chl",
	"cf-browser-verification",
	"ddos-guard",
}

// isChallenge reports whether a reply is a Cloudflare / DDoS-Guard challenge
// rather than an answer. Both facts must hold: the status is a challenge
// status (403 or 503) AND the reply carries a marker of the challenge
// machinery. 429 is deliberately excluded: rate limiting is not a challenge,
// a clearance cookie does not lift it, and retrying into a rate limit would
// only hammer the site harder. The Cf-Mitigated header is checked first
// because it is authoritative; the body sniff exists for DDoS-Guard, which
// sends no such header.
func isChallenge(status int, header http.Header, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusServiceUnavailable {
		return false
	}
	if strings.EqualFold(header.Get("Cf-Mitigated"), "challenge") {
		return true
	}
	if len(body) > challengeBodyBytes {
		body = body[:challengeBodyBytes]
	}
	for _, marker := range challengeMarkers {
		if bytes.Contains(body, []byte(marker)) {
			return true
		}
	}
	return false
}

// search runs one query and returns the parsed, filtered results.
func (s *Service) search(ctx context.Context, q SearchQuery) ([]Result, error) {
	page, err := s.searchPage(ctx, q)
	if err != nil {
		return nil, err
	}
	return page.Results, nil
}

// searchPage is the search flow proper: log in as needed, fetch the page,
// re-login once when the reply turns out to be the login page, then filter.
// The site total is kept alongside so the tool can say how much was trimmed.
func (s *Service) searchPage(ctx context.Context, q SearchQuery) (searchPage, error) {
	if s.Sim {
		return s.simSearchPage(q), nil
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return searchPage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	hc := httpClient(cfg)

	var page searchPage
	err = s.withSession(ctx, cfg, func(sess session) error {
		var err error
		page, err = s.fetchSearch(ctx, hc, cfg, sess, q)
		return err
	})
	if errors.Is(err, errSessionExpired) {
		return searchPage{}, fmt.Errorf("rutracker search landed on the login page even after a fresh login: %w", err)
	}
	if errors.Is(err, errChallenge) {
		return searchPage{}, fmt.Errorf("rutracker search stayed behind a Cloudflare challenge even after one solve: %w", err)
	}
	if err != nil {
		return searchPage{}, err
	}

	results := page.Results
	if q.MinSeeders > 0 {
		filtered := results[:0]
		for _, r := range results {
			if r.Seeders >= q.MinSeeders {
				filtered = append(filtered, r)
			}
		}
		results = filtered
	}
	if q.Limit > 0 && len(results) > q.Limit {
		results = results[:q.Limit]
	}
	page.Results = results
	return page, nil
}

// fetchSearch requests one tracker.php page with the given session.
func (s *Service) fetchSearch(ctx context.Context, hc *http.Client, cfg settings.Rutracker, sess session, q SearchQuery) (searchPage, error) {
	p := url.Values{}
	p.Set("nm", q.Query)
	if q.Offset > 0 {
		p.Set("start", strconv.Itoa(q.Offset))
	}
	so := sortParams[sortKey(q.Sort)]
	p.Set("s", so[0])
	p.Set("o", so[1])
	endpoint := cfg.BaseURL + "/forum/tracker.php?" + p.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return searchPage{}, err
	}
	sess.apply(req)

	resp, err := hc.Do(req)
	if err != nil {
		return searchPage{}, fmt.Errorf("rutracker search request failed: %w", err)
	}
	defer resp.Body.Close()
	if isLoginRedirect(resp) {
		return searchPage{}, errSessionExpired
	}
	body, err := readCapped(resp)
	if err != nil {
		return searchPage{}, err
	}
	if isChallenge(resp.StatusCode, resp.Header, body) {
		return searchPage{}, errChallenge
	}
	if resp.StatusCode >= 400 {
		return searchPage{}, fmt.Errorf("rutracker search failed with HTTP %d: %s", resp.StatusCode, errorSnippet(body))
	}
	if bytes.Contains(body, []byte(`name="login_password"`)) {
		// A logged-out reply can be a 200 that renders the login form instead
		// of a redirect; both mean the cookie died.
		return searchPage{}, errSessionExpired
	}

	// The tracker page is windows-1251 (its Content-Type says so); decoding
	// through x/net/html/charset keeps the Cyrillic titles readable no matter
	// which encoding the page actually declares.
	cr, err := charset.NewReader(bytes.NewReader(body), resp.Header.Get("Content-Type"))
	if err != nil {
		return searchPage{}, fmt.Errorf("decoding search page: %w", err)
	}
	return parsePage(cr)
}

// fetch downloads the .torrent file of a topic.
func (s *Service) fetch(ctx context.Context, topicID int64) ([]byte, error) {
	if s.Sim {
		return simTorrent(topicID), nil
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	hc := httpClient(cfg)

	var body []byte
	err = s.withSession(ctx, cfg, func(sess session) error {
		var err error
		body, err = s.fetchTorrent(ctx, hc, cfg, sess, topicID)
		return err
	})
	if errors.Is(err, errSessionExpired) {
		return nil, fmt.Errorf("rutracker answered the login page instead of the .torrent file for topic %d, even after a fresh login", topicID)
	}
	if errors.Is(err, errChallenge) {
		return nil, fmt.Errorf("rutracker kept answering the .torrent request for topic %d with a Cloudflare challenge even after one solve", topicID)
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

// fetchTorrent requests dl.php once with the given session.
func (s *Service) fetchTorrent(ctx context.Context, hc *http.Client, cfg settings.Rutracker, sess session, topicID int64) ([]byte, error) {
	endpoint := cfg.BaseURL + "/forum/dl.php?t=" + strconv.FormatInt(topicID, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	sess.apply(req)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rutracker download request failed: %w", err)
	}
	defer resp.Body.Close()
	if isLoginRedirect(resp) {
		return nil, errSessionExpired
	}
	body, err := readCapped(resp)
	if err != nil {
		return nil, err
	}
	if isChallenge(resp.StatusCode, resp.Header, body) {
		return nil, errChallenge
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("torrent not found: topic %d", topicID)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("rutracker download failed with HTTP %d: %s", resp.StatusCode, errorSnippet(body))
	}
	// Without a valid session dl.php answers HTML instead of the bencoded
	// file; the content type and a leading tag both betray it.
	if strings.Contains(resp.Header.Get("Content-Type"), "text/html") || (len(body) > 0 && body[0] == '<') {
		return nil, errSessionExpired
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("rutracker returned an empty file for topic %d", topicID)
	}
	return body, nil
}

// isLoginRedirect reports whether resp bounces to the login page.
func isLoginRedirect(resp *http.Response) bool {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return false
	}
	loc := resp.Header.Get("Location")
	return strings.Contains(loc, "login.php")
}

// readCapped drains a reply up to maxResponseBytes; anything larger is an
// error, not a silent truncation.
func readCapped(resp *http.Response) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxResponseBytes {
		return nil, fmt.Errorf("rutracker reply exceeds %d bytes", maxResponseBytes)
	}
	return b, nil
}

// errorSnippet renders a short body excerpt for error messages.
func errorSnippet(body []byte) string {
	if len(body) > 512 {
		body = body[:512]
	}
	return strings.TrimSpace(string(body))
}
