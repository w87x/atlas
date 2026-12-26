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
package rutracker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// Defaults applied when the matching setting is 0.
const defaultTimeoutSeconds = 30

// maxResponseBytes caps what a single reply may occupy in memory; a search
// page is a few hundred kilobytes at most, a .torrent file far less.
const maxResponseBytes = 8 << 20

// userAgent is sent because sites commonly reject the default Go client
// string before any of the interesting logic is reached.
const userAgent = "Mozilla/5.0 (compatible; atlas)"

// Service wires the rutracker tools to the settings and the token store.
// Construct it with Settings and Links; a single Service is safe for
// concurrent use — its only mutable state, the bb_data session cookie, is
// guarded by mu, and a login never runs twice for one expiry.
type Service struct {
	Settings *settings.Store
	Links    *linkstore.Store

	mu     sync.Mutex
	cookie string // bb_data value of the current session; "" = not logged in yet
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

// login establishes a fresh session and stores the bb_data cookie.
func (s *Service) login(ctx context.Context, cfg settings.Rutracker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.loginLocked(ctx, cfg)
	return err
}

// loginLocked performs the login POST. The caller holds mu, so concurrent
// searches that all find the session dead still log in exactly once.
func (s *Service) loginLocked(ctx context.Context, cfg settings.Rutracker) (string, error) {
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
	req.Header.Set("User-Agent", userAgent)

	resp, err := httpClient(cfg).Do(req)
	if err != nil {
		return "", fmt.Errorf("rutracker login request failed: %w", err)
	}
	defer resp.Body.Close()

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
	s.cookie = cookie
	return cookie, nil
}

// session returns the current cookie, logging in when there is no session yet.
func (s *Service) session(ctx context.Context, cfg settings.Rutracker) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cookie != "" {
		return s.cookie, nil
	}
	return s.loginLocked(ctx, cfg)
}

// refresh renews the session after a request reported the old cookie dead.
// stale is the cookie that failed: when another goroutine already re-logged
// in, its fresh cookie is reused and no second POST is made.
func (s *Service) refresh(ctx context.Context, cfg settings.Rutracker, stale string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cookie != "" && s.cookie != stale {
		return s.cookie, nil
	}
	return s.loginLocked(ctx, cfg)
}

// withSession runs fn with the current session cookie and, when fn reports
// the session expired, renews it once and runs fn again. One retry is the
// whole story: a second expiry means something else is wrong, and looping
// would only hammer the site.
func (s *Service) withSession(ctx context.Context, cfg settings.Rutracker, fn func(cookie string) error) error {
	cookie, err := s.session(ctx, cfg)
	if err != nil {
		return err
	}
	if err := fn(cookie); err == nil || !errors.Is(err, errSessionExpired) {
		return err
	}
	cookie, err = s.refresh(ctx, cfg, cookie)
	if err != nil {
		return err
	}
	return fn(cookie)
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
	cfg, err := s.config(ctx)
	if err != nil {
		return searchPage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	hc := httpClient(cfg)

	var page searchPage
	err = s.withSession(ctx, cfg, func(cookie string) error {
		var err error
		page, err = s.fetchSearch(ctx, hc, cfg, cookie, q)
		return err
	})
	if errors.Is(err, errSessionExpired) {
		return searchPage{}, fmt.Errorf("rutracker search landed on the login page even after a fresh login: %w", err)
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

// fetchSearch requests one tracker.php page with the given cookie.
func (s *Service) fetchSearch(ctx context.Context, hc *http.Client, cfg settings.Rutracker, cookie string, q SearchQuery) (searchPage, error) {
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
	req.Header.Set("Cookie", "bb_data="+cookie)
	req.Header.Set("User-Agent", userAgent)

	resp, err := hc.Do(req)
	if err != nil {
		return searchPage{}, fmt.Errorf("rutracker search request failed: %w", err)
	}
	defer resp.Body.Close()
	if isLoginRedirect(resp) {
		return searchPage{}, errSessionExpired
	}
	if resp.StatusCode >= 400 {
		return searchPage{}, fmt.Errorf("rutracker search failed with HTTP %d: %s", resp.StatusCode, errorSnippet(resp))
	}
	body, err := readCapped(resp)
	if err != nil {
		return searchPage{}, err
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
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	hc := httpClient(cfg)

	var body []byte
	err = s.withSession(ctx, cfg, func(cookie string) error {
		var err error
		body, err = s.fetchTorrent(ctx, hc, cfg, cookie, topicID)
		return err
	})
	if errors.Is(err, errSessionExpired) {
		return nil, fmt.Errorf("rutracker answered the login page instead of the .torrent file for topic %d, even after a fresh login", topicID)
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

// fetchTorrent requests dl.php once with the given cookie.
func (s *Service) fetchTorrent(ctx context.Context, hc *http.Client, cfg settings.Rutracker, cookie string, topicID int64) ([]byte, error) {
	endpoint := cfg.BaseURL + "/forum/dl.php?t=" + strconv.FormatInt(topicID, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", "bb_data="+cookie)
	req.Header.Set("User-Agent", userAgent)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rutracker download request failed: %w", err)
	}
	defer resp.Body.Close()
	if isLoginRedirect(resp) {
		return nil, errSessionExpired
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("torrent not found: topic %d", topicID)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("rutracker download failed with HTTP %d: %s", resp.StatusCode, errorSnippet(resp))
	}
	body, err := readCapped(resp)
	if err != nil {
		return nil, err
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
func errorSnippet(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return strings.TrimSpace(string(b))
}
