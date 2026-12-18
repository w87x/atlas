// Package browser drives Chrome through the DevTools protocol (chromedp): it
// renders JS-heavy pages for web_fetch and exposes interactive browser tools.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cdpbrowser "github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"github.com/chromedp/chromedp/remote"

	"atlas/internal/netguard"
	"atlas/internal/settings"
	"atlas/internal/tools"
	"atlas/internal/web"
)

// SaveFunc stores a binary artifact and returns its id and path.
type SaveFunc func(ctx context.Context, name, mime string, data []byte, by string) (int64, string, error)

// tabHandle is one named, addressable browser tab.
type tabHandle struct {
	ctx    context.Context
	cancel context.CancelFunc
	opened time.Time
}

type Manager struct {
	Settings *settings.Store
	DataDir  string
	Save     SaveFunc
	// CanRead gates the local file path browser_upload may read (wired to the same policy file_read etc.
	// use). Nil: uploads are refused (no policy to check against).
	CanRead func(ctx context.Context, path string) error
	// ResolveSecret hands back the value of a secret card, for browser_type text of the form
	// secret:<name>. Set by the app wiring; nil: the syntax is refused (no vault configured).
	ResolveSecret func(ctx context.Context, name string) (string, error)

	// secretsSeen holds every card value typed this process, so scrub() can wipe it from every
	// page view the model gets afterwards: a typed password lives on in the DOM (input .value
	// returns the real text, however the page renders it) and would ride back in the next
	// snapshot. Process lifetime is the honest bound — a tab restored after a restart is the
	// one window left open, noted here rather than papered over.
	secretMu    sync.Mutex
	secretsSeen []string

	mu      sync.Mutex
	alloc   context.CancelFunc
	browser context.Context
	bcancel context.CancelFunc
	tabs    map[string]*tabHandle // tab id -> handle; see resolveTabID
	lastErr string
	started time.Time
}

var macChrome = []string{
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	"/Applications/Chromium.app/Contents/MacOS/Chromium",
	"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
	"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
}

func (m *Manager) chromeBin(cfg settings.Browser) string {
	if cfg.ChromeBin != "" {
		return cfg.ChromeBin
	}
	for _, p := range macChrome {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, n := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome", "brave-browser", "microsoft-edge", "microsoft-edge-stable"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// Available reports whether a browser can be started or attached.
func (m *Manager) Available() bool {
	cfg := settings.Load(context.Background(), m.Settings, settings.KeyBrowser, settings.Browser{Headless: true})
	return cfg.RemoteURL != "" || m.chromeBin(cfg) != ""
}

// State is used by the status bar: off (never started / no browser), standby (installed, idle), ok (connected), error.
func (m *Manager) State() (state, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.browser != nil && m.browser.Err() == nil:
		n := len(m.tabs)
		d := "connected"
		if n > 0 {
			d = fmt.Sprintf("connected · %d tab(s)", n)
		}
		return "ok", d
	case m.lastErr != "":
		return "error", m.lastErr
	case m.Available():
		return "standby", "not started"
	}
	return "off", "no Chrome found"
}

func (m *Manager) profileDir() string { return filepath.Join(m.DataDir, "browser-profile") }

// Reap stops a Chrome left behind on atlas's profile by an earlier instance (see Reap). Safe to call at any time:
// it does nothing while this manager's own browser is running.
func (m *Manager) Reap() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.browser != nil && m.browser.Err() == nil {
		return 0
	}
	n, _ := Reap(m.profileDir())
	if n > 0 {
		m.lastErr = "" // the failure that made the status light red is gone with the orphan
	}
	return n
}

func (m *Manager) start() error {
	if m.browser != nil && m.browser.Err() == nil {
		return nil
	}
	cfg := settings.Load(context.Background(), m.Settings, settings.KeyBrowser, settings.Browser{Headless: true})
	if cfg.RemoteURL == "" && m.chromeBin(cfg) != "" {
		_, _ = Reap(m.profileDir()) // an orphan on our profile would make Chrome refuse to start
	}
	err := m.launch(cfg)
	if err != nil && cfg.RemoteURL == "" && strings.Contains(err.Error(), "SingletonLock") {
		if n, _ := Reap(m.profileDir()); n > 0 { // raced with a fresh orphan: clear it and try once more
			err = m.launch(cfg)
		}
	}
	if err != nil {
		m.lastErr = oneLine(err)
		return fmt.Errorf("could not start the browser: %w", err)
	}
	return nil
}

func (m *Manager) launch(cfg settings.Browser) error {
	var alloc context.Context
	var acancel context.CancelFunc
	if cfg.RemoteURL != "" {
		// the remote allocator moved to its own package in chromedp v0.24
		alloc, acancel = remote.NewAllocator(context.Background(), cfg.RemoteURL)
	} else {
		bin := m.chromeBin(cfg)
		if bin == "" {
			return errors.New("no Chrome/Chromium installation found; set the path or a remote DevTools URL in Settings → Browser")
		}
		profile := m.profileDir()
		_ = os.MkdirAll(profile, 0o755)
		opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
		opts = append(opts,
			chromedp.ExecPath(bin),
			chromedp.UserDataDir(profile),
			chromedp.Flag(ownerFlag, strconv.Itoa(os.Getpid())), // lets a later atlas recognise (and reap) this Chrome if we die
			chromedp.Flag("headless", cfg.Headless),
			chromedp.Flag("disable-gpu", cfg.Headless),
			chromedp.Flag("mute-audio", true),
			chromedp.Flag("hide-scrollbars", true),
			chromedp.WindowSize(1366, 900),
		)
		// Chrome does not read the environment proxy itself. On a network where egress only
		// works through one (atlas's own HTTP egress already dials via HTTP_PROXY/HTTPS_PROXY),
		// an unflagged browser renders every page to a timeout — and every fetch then falls
		// to the web archive as the only route left that worked.
		if ps := proxyServerFromEnv(); ps != "" {
			opts = append(opts, chromedp.Flag("proxy-server", ps))
		}
		alloc, acancel = chromedp.NewExecAllocator(context.Background(), opts...)
	}
	bctx, bcancel := chromedp.NewContext(alloc)
	// The first Run starts the browser and its lifetime is tied to that context, so the
	// startup timeout is a watchdog rather than a derived context. Do with no steps is
	// the v0.24 idiom for "start it": Run needs an action, Do accepts none.
	watchdog := time.AfterFunc(45*time.Second, bcancel)
	err := chromedp.Do(bctx)
	watchdog.Stop()
	if err != nil {
		bcancel()
		acancel()
		return err
	}
	m.alloc, m.browser, m.bcancel, m.lastErr, m.started = acancel, bctx, bcancel, "", time.Now()
	return nil
}

// proxyServerFromEnv reads the proxy atlas's own egress uses (netguard.Client dials through
// HTTP_PROXY/HTTPS_PROXY) and shapes it into Chrome's --proxy-server form: a scheme is added to
// a bare host:port, the first of the usual variables wins, and an unset environment means no
// flag — the browser dials directly, as before.
func proxyServerFromEnv() string {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" {
			continue
		}
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		return v
	}
	return ""
}

// Stop closes the browser (or detaches from a remote one) and every open tab.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.tabs {
		h.cancel()
	}
	m.tabs = nil
	if m.bcancel != nil {
		m.bcancel()
	}
	if m.alloc != nil {
		m.alloc()
	}
	m.browser, m.alloc, m.bcancel = nil, nil, nil
}

// allowPrivate reports whether the user let web tools reach local/LAN addresses.
func (m *Manager) allowPrivate() bool {
	return settings.Load(context.Background(), m.Settings, settings.KeyWeb, settings.Web{}).AllowPrivate
}

// guardLocation refuses to keep a page open that ended up on a private address after redirects
// (the pre-navigation check cannot see those): it blanks the tab so the content is never read.
func (m *Manager) guardLocation(ctx context.Context) error {
	if m.allowPrivate() {
		return nil
	}
	var loc string
	if l, err := chromedp.Run(ctx, chromedp.Location()); err != nil {
		return err
	} else {
		loc = l
	}
	if err := netguard.CheckURL(ctx, loc); err != nil {
		_ = chromedp.Do(ctx, chromedp.Navigate("about:blank"))
		return fmt.Errorf("navigation ended on a blocked address: %w", err)
	}
	return nil
}

// The challenge lane: a robot-check shell (Cloudflare, DataDome, PerimeterX and friends) usually
// clears ITSELF in a real browser — the shell runs its own JS, decides this tab is a person, and
// lands on the real page. That takes seconds, not the one beat the old fixed sleep allowed.
const (
	renderChallengeWait = 12 * time.Second // total patience for a shell to clear itself
	renderChallengePoll = 1 * time.Second  // between looks
)

// Render loads a URL in a throw-away tab and returns the rendered DOM. Unlike the named interactive tabs
// below, this one is never registered in m.tabs — each web_fetch(render=browser) call gets its own,
// discarded when it returns.
func (m *Manager) Render(ctx context.Context, rawURL, waitSelector string, wait time.Duration) (string, error) {
	m.mu.Lock()
	if err := m.start(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	bctx := m.browser
	m.mu.Unlock()
	tabCtx, cancel := chromedp.NewContext(bctx)
	defer cancel()
	if err := chromedp.Do(tabCtx); err != nil { // allocate the tab before deriving timeouts
		return "", fmt.Errorf("open tab: %w", err)
	}
	tctx, cancelT := context.WithTimeout(tabCtx, 50*time.Second)
	defer cancelT()
	go func() { // honour caller cancellation
		select {
		case <-ctx.Done():
			cancelT()
		case <-tctx.Done():
		}
	}()
	if wait <= 0 {
		wait = 900 * time.Millisecond
	}
	if err := chromedp.Do(tctx, chromedp.Navigate(rawURL), chromedp.WaitReady("body")); err != nil {
		return "", fmt.Errorf("render %s: %w", rawURL, err)
	}
	// Poll until the DOM stops looking like an anti-bot shell, bounded: a shell that clears
	// itself gets the seconds it needs, a real wall still answers with what it showed instead of
	// hanging a fetch on it.
	deadline := time.Now().Add(renderChallengeWait)
	for {
		probe, err := chromedp.Run(tctx, chromedp.OuterHTML("html"))
		if err != nil {
			return "", fmt.Errorf("render %s: %w", rawURL, err)
		}
		if !web.LooksLikeChallenge(probe) || !time.Now().Before(deadline) {
			break
		}
		if err := chromedp.Do(tctx, chromedp.Sleep(renderChallengePoll)); err != nil {
			return "", fmt.Errorf("render %s: %w", rawURL, err)
		}
	}
	// the shell redirect may have moved the tab: guard the FINAL location, not the first one
	if err := m.guardLocation(tctx); err != nil {
		return "", fmt.Errorf("render %s: %w", rawURL, err)
	}
	if waitSelector != "" && waitSelector != "body" {
		// the caller named the thing they came for: wait for it after any shell has cleared,
		// then give its scripts a beat to fill it
		if err := chromedp.Do(tctx, chromedp.WaitReady(waitSelector), chromedp.Sleep(wait)); err != nil {
			return "", fmt.Errorf("render %s: %w", rawURL, err)
		}
	} else if wait > 0 {
		if err := chromedp.Do(tctx, chromedp.Sleep(wait)); err != nil {
			return "", fmt.Errorf("render %s: %w", rawURL, err)
		}
	}
	out, err := chromedp.Run(tctx, chromedp.OuterHTML("html"))
	if err != nil {
		return "", fmt.Errorf("render %s: %w", rawURL, err)
	}
	return out, nil
}

// noisyHosts serve analytics and ads, never the page's own data.
var noisyHosts = []string{"google-analytics.com", "googletagmanager.com", "doubleclick.net", "sentry.io", "segment.io", "segment.com", "hotjar.com", "clarity.ms", "facebook.net", "facebook.com/tr", "amplitude.com", "mixpanel.com", "newrelic.com", "nr-data.net", "datadoghq.com", "cloudflareinsights.com", "yandex.ru/metrika", "mc.yandex.ru"}

func noisy(u string) bool {
	l := strings.ToLower(u)
	for _, h := range noisyHosts {
		if strings.Contains(l, h) {
			return true
		}
	}
	return false
}

func mediaRequest(mime, u string) bool {
	l := strings.ToLower(u)
	if i := strings.IndexAny(l, "?#"); i >= 0 {
		l = l[:i]
	}
	return strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/") || strings.Contains(mime, "mpegurl") || strings.Contains(mime, "dash+xml") ||
		strings.HasSuffix(l, ".m3u8") || strings.HasSuffix(l, ".mpd") || strings.HasSuffix(l, ".mp4") || strings.HasSuffix(l, ".webm") || strings.HasSuffix(l, ".mp3")
}

// Capture renders a page like Render and also records what the page fetched by itself: the JSON responses of its
// data API (XHR / fetch) and the media requests of its players (HLS / DASH manifests, video and audio files).
func (m *Manager) Capture(ctx context.Context, rawURL, waitSelector string, wait time.Duration) (string, web.Capture, error) {
	var cp web.Capture
	m.mu.Lock()
	if err := m.start(); err != nil {
		m.mu.Unlock()
		return "", cp, err
	}
	bctx := m.browser
	m.mu.Unlock()
	type pending struct {
		id     network.RequestID
		url    string
		status int
	}
	var mu sync.Mutex
	var pend []pending
	seenMedia := map[string]bool{}
	// v0.24 replaced ListenTarget with a context option: the listener rides on the
	// tab context itself. It is set before the first action so no early response escapes.
	tabCtx, cancel := chromedp.NewContext(bctx, chromedp.WithListener(func(ev any) {
		e, ok := ev.(*network.EventResponseReceived)
		if !ok || e.Response == nil {
			return
		}
		mime, u := strings.ToLower(e.Response.MimeType), e.Response.URL
		mu.Lock()
		defer mu.Unlock()
		cp.Requests++
		switch {
		case mediaRequest(mime, u):
			if !seenMedia[u] && len(cp.Media) < 60 {
				seenMedia[u] = true
				cp.Media = append(cp.Media, u)
			}
		case strings.Contains(mime, "json") && (e.Type == network.ResourceTypeXHR || e.Type == network.ResourceTypeFetch) && !noisy(u) && len(pend) < 40:
			pend = append(pend, pending{id: e.RequestID, url: u, status: int(e.Response.Status)})
		}
	}))
	defer cancel()
	if err := chromedp.Do(tabCtx); err != nil {
		return "", cp, fmt.Errorf("open tab: %w", err)
	}
	tctx, cancelT := context.WithTimeout(tabCtx, 70*time.Second)
	defer cancelT()
	go func() {
		select {
		case <-ctx.Done():
			cancelT()
		case <-tctx.Done():
		}
	}()
	if waitSelector == "" {
		waitSelector = "body"
	}
	if wait <= 0 {
		wait = 1500 * time.Millisecond
	}
	var out string
	err := chromedp.Do(tctx,
		chromedp.Func(func(c context.Context, t *chromedp.Target) error {
			_, err := cdp.Call(c, t, network.Enable, network.EnableParams{})
			return err
		}),
		chromedp.Navigate(rawURL),
		chromedp.WaitReady(waitSelector),
		chromedp.Sleep(wait),
	)
	if err == nil {
		// trigger lazy loading; a throwaway evaluation, not part of the void sequence
		_, err = chromedp.Run(tctx, chromedp.Evaluate[any](`window.scrollTo(0, document.body ? document.body.scrollHeight : 0)`))
	}
	if err == nil {
		err = chromedp.Do(tctx, chromedp.Sleep(900*time.Millisecond))
	}
	if err == nil {
		err = m.guardLocation(tctx)
	}
	if err == nil {
		out, err = chromedp.Run(tctx, chromedp.OuterHTML("html"))
	}
	if err != nil {
		return "", cp, fmt.Errorf("capture %s: %w", rawURL, err)
	}
	mu.Lock()
	todo := append([]pending(nil), pend...)
	mu.Unlock()
	const maxBody = 150 << 10
	for _, p := range todo {
		var body []byte
		gerr := chromedp.Do(tctx, chromedp.Func(func(c context.Context, t *chromedp.Target) error {
			res, err := cdp.Call(c, t, network.GetResponseBody, network.GetResponseBodyParams{RequestID: p.id})
			body = res.Body
			return err
		}))
		if gerr != nil || len(body) == 0 {
			continue
		}
		cj := web.CapturedJSON{URL: p.url, Status: p.status}
		if len(body) > maxBody {
			body, cj.Truncated = body[:maxBody], true
		}
		cj.Body = string(body)
		cp.JSON = append(cp.JSON, cj)
	}
	return out, cp, nil
}

var unsafeIDChars = regexp.MustCompile(`[^a-zA-Z0-9_.:-]+`)

// sanitizeID turns a tab id into something safe to use as a directory name.
func sanitizeID(id string) string {
	s := unsafeIDChars.ReplaceAllString(id, "_")
	if s == "" {
		s = "tab"
	}
	return s
}

// defaultTabID names the tab a tool call gets when it doesn't say which one: one tab per task, so
// concurrent tasks never fight over the same page, and one tab per chat session for plain conversation
// (which often has no task row at all). An agent that wants deliberate multi-tab control (comparing two
// pages, keeping a reference page open) passes its own "tab" id explicitly instead.
func defaultTabID(env *tools.Env) string {
	if env.TaskID != 0 {
		return fmt.Sprintf("task:%d", env.TaskID)
	}
	return fmt.Sprintf("session:%d", env.SessionID)
}

func resolveTabID(env *tools.Env, given string) string {
	if given != "" {
		return given
	}
	return defaultTabID(env)
}

func (m *Manager) downloadDir(id string) string {
	return filepath.Join(m.DataDir, "work", "downloads", sanitizeID(id))
}

// tabCtx returns the named interactive tab, creating it lazily. Every tab gets its own download directory
// (see downloadDir/browser_download_wait) so two tabs' downloads never collide.
func (m *Manager) tabCtx(id string) (context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.start(); err != nil {
		return nil, err
	}
	if h, ok := m.tabs[id]; ok && h.ctx.Err() == nil {
		return h.ctx, nil
	}
	tab, tcancel := chromedp.NewContext(m.browser)
	// allocate the target now: a tab's lifetime is bound to the first context it runs under
	wd := time.AfterFunc(30*time.Second, tcancel)
	err := chromedp.Do(tab)
	wd.Stop()
	if err != nil {
		tcancel()
		return nil, fmt.Errorf("could not open a browser tab: %w", err)
	}
	dldir := m.downloadDir(id)
	_ = os.MkdirAll(dldir, 0o755)
	_ = chromedp.Do(tab, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, cdpbrowser.SetDownloadBehavior, cdpbrowser.SetDownloadBehaviorParams{Behavior: cdpbrowser.SetDownloadBehaviorBehaviorAllow, DownloadPath: dldir})
		return err
	}))
	if m.tabs == nil {
		m.tabs = map[string]*tabHandle{}
	}
	m.tabs[id] = &tabHandle{ctx: tab, cancel: tcancel, opened: time.Now()}
	return tab, nil
}

// Tab returns the named tab's context (created on first use, persistent profile) for callers that drive one
// specific site themselves, keeping its logins and state.
func (m *Manager) Tab(id string) (context.Context, error) { return m.tabCtx(sanitizeID(id)) }

// closeTab closes one named tab; reports whether it was actually open.
func (m *Manager) closeTab(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.tabs[id]
	if !ok {
		return false
	}
	h.cancel()
	delete(m.tabs, id)
	return true
}

type TabInfo struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

// listTabs describes every currently open tab (across every task/session, not just the caller's), so an
// agent can discover and explicitly target one another task left open.
func (m *Manager) listTabs() []TabInfo {
	m.mu.Lock()
	ids := make([]string, 0, len(m.tabs))
	ctxs := make(map[string]context.Context, len(m.tabs))
	for id, h := range m.tabs {
		if h.ctx.Err() == nil {
			ids = append(ids, id)
			ctxs[id] = h.ctx
		}
	}
	m.mu.Unlock()
	sort.Strings(ids)
	out := make([]TabInfo, 0, len(ids))
	for _, id := range ids {
		var loc, title string
		tctx, cancel := context.WithTimeout(ctxs[id], 5*time.Second)
		if l, err := chromedp.Run(tctx, chromedp.Location()); err == nil {
			loc = l
			if t, terr := chromedp.Run(tctx, chromedp.Title()); terr == nil {
				title = t
			}
		}
		cancel()
		out = append(out, TabInfo{ID: id, URL: loc, Title: title})
	}
	return out
}

const snapshotJS = `(() => {
  const vis = e => { const r = e.getBoundingClientRect(); const s = getComputedStyle(e); return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none'; };
  document.querySelectorAll('[data-atlas-ref]').forEach(e => e.removeAttribute('data-atlas-ref'));
  const els = [...document.querySelectorAll('a[href],button,input,select,textarea,summary,[role=button],[role=link],[role=tab],[onclick]')].filter(vis).slice(0, 120);
  const items = els.map((e, i) => {
    e.setAttribute('data-atlas-ref', i + 1);
    const t = (e.innerText || e.value || e.getAttribute('aria-label') || e.placeholder || e.title || '').trim().replace(/\s+/g, ' ').slice(0, 80);
    return { ref: i + 1, tag: e.tagName.toLowerCase(), type: e.type || '', text: t, href: e.href || '', name: e.name || '', ph: e.placeholder || '' };
  });
  const text = (document.body ? document.body.innerText : '').replace(/\n{3,}/g, '\n\n').slice(0, %d);
  return JSON.stringify({ url: location.href, title: document.title, text, items });
})()`

type snapshot struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Items []struct {
		Ref  int    `json:"ref"`
		Tag  string `json:"tag"`
		Type string `json:"type"`
		Text string `json:"text"`
		Href string `json:"href"`
		Name string `json:"name"`
		PH   string `json:"ph"`
	} `json:"items"`
}

// snapshot describes tab (already resolved by the caller): visible text plus numbered interactive elements.
func (m *Manager) snapshot(tab context.Context, textLimit int) (string, error) {
	tctx, cancel := context.WithTimeout(tab, 30*time.Second)
	defer cancel()
	raw, err := chromedp.Run(tctx, chromedp.Evaluate[string](fmt.Sprintf(snapshotJS, textLimit)))
	if err != nil {
		return "", err
	}
	var s snapshot
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "URL: %s\nTitle: %s\n\n--- page text ---\n%s\n\n--- interactive elements (use ref) ---\n", s.URL, s.Title, s.Text)
	for _, it := range s.Items {
		desc := it.Tag
		if it.Type != "" && it.Type != it.Tag {
			desc += "(" + it.Type + ")"
		}
		fmt.Fprintf(&sb, "[%d] %s %q", it.Ref, desc, it.Text)
		if it.Name != "" {
			sb.WriteString(" name=" + it.Name)
		}
		if it.PH != "" && it.PH != it.Text {
			sb.WriteString(" placeholder=" + it.PH)
		}
		if it.Href != "" && it.Tag == "a" {
			sb.WriteString(" → " + it.Href)
		}
		sb.WriteByte('\n')
	}
	return m.scrub(sb.String()), nil
}

// scrub wipes every secret value typed this process out of a page view before it reaches the model.
// A one-rune secret would shred ordinary text, so only real values (2+ runes) are replaced.
func (m *Manager) scrub(s string) string {
	m.secretMu.Lock()
	seen := slices.Clone(m.secretsSeen)
	m.secretMu.Unlock()
	for _, v := range seen {
		if len([]rune(v)) < 2 {
			continue
		}
		s = strings.ReplaceAll(s, v, "[secret]")
	}
	return s
}

// resolveSecret substitutes a secret:<name> reference, or returns the text unchanged when it is
// plain text. The resolved value is remembered so scrub() can keep it out of every later view.
func (m *Manager) resolveSecret(ctx context.Context, text string) (string, error) {
	name, ok := strings.CutPrefix(text, "secret:")
	if !ok {
		return text, nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("secret: needs a card name — use secret:<name> with a name from secret_list")
	}
	if m.ResolveSecret == nil {
		return "", errors.New("no secret vault is configured on this install")
	}
	v, err := m.ResolveSecret(ctx, name)
	if err != nil {
		return "", err
	}
	m.secretMu.Lock()
	m.secretsSeen = append(m.secretsSeen, v)
	m.secretMu.Unlock()
	return v, nil
}

func sel(ref int, selector string) (string, error) {
	switch {
	case ref > 0:
		return fmt.Sprintf(`[data-atlas-ref="%d"]`, ref), nil
	case selector != "":
		return selector, nil
	}
	return "", errors.New("give either ref (from browser_snapshot) or selector")
}

// waitAfter is the action to run after a page-changing interaction: waiting for a specific selector is far
// more reliable than a blind sleep, but a sleep is kept as the default so existing behaviour is unchanged
// when the caller doesn't know what to wait for.
func waitAfter(waitSelector string, waitMS int, fallback time.Duration) chromedp.Action[chromedp.Void] {
	if waitSelector != "" {
		return chromedp.WaitVisible(waitSelector)
	}
	d := fallback
	if waitMS > 0 {
		d = time.Duration(waitMS) * time.Millisecond
	}
	return chromedp.Sleep(d)
}

func tabParam() tools.Prop {
	return tools.Str("tab", "which tab (default: a tab of your own, kept for this task/conversation). Use browser_tab_list to see others.")
}
func waitParams() []tools.Prop {
	return []tools.Prop{
		tools.Str("wait_selector", "CSS selector to wait for afterwards instead of a fixed pause (more reliable)"),
		tools.Int("wait_ms", "how long to wait when wait_selector is not given (default ~900ms)"),
	}
}

// RegisterTools installs the interactive browser tools.
func (m *Manager) RegisterTools(reg *tools.Registry) {
	reg.Register(
		// Base: "look whatever and get" is the web-facing core — an interactive chat must be able to
		// open a page without a tool_search round trip first, or a plain "check this site" request
		// cannot even start.
		&tools.Tool{
			Name: "browser_open", Category: "browser", Base: true, Risk: tools.RiskRead, Untrusted: true,
			Description: "Open a URL in an interactive browser tab (persistent profile: logins survive) and return a snapshot: page text plus numbered interactive elements you can click/type into by ref. " +
				"By default this is your own tab for this task — reuse it by calling browser_open/browser_snapshot/etc. again without 'tab'; pass 'tab' explicitly to work with more than one page at once.",
			Params: tools.Obj("url", append([]tools.Prop{tools.Str("url", "http(s) URL"), tabParam()}, waitParams()...)...),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL          string
					Tab          string
					WaitSelector string `json:"wait_selector"`
					WaitMS       int    `json:"wait_ms"`
				}](raw)
				if err != nil {
					return "", err
				}
				if !strings.HasPrefix(a.URL, "http://") && !strings.HasPrefix(a.URL, "https://") {
					return "", errors.New("http(s) URLs only")
				}
				if !m.allowPrivate() {
					if err := netguard.CheckURL(ctx, a.URL); err != nil {
						return "", err
					}
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 45*time.Second)
				defer cancel()
				if err := chromedp.Do(tctx, chromedp.Navigate(a.URL), chromedp.WaitReady("body"), waitAfter(a.WaitSelector, a.WaitMS, 700*time.Millisecond)); err != nil {
					return "", err
				}
				if err := m.guardLocation(tctx); err != nil {
					return "", err
				}
				return m.snapshot(tab, 5000)
			},
		},
		// Base: the read half of "look whatever" — after browser_open (or any click) the
		// snapshot is how the model sees the page at all; hiding it behind tool_search would
		// strand every interactive traversal after its first step.
		// BigResult: a snapshot is the page, asked for by size (max_chars) — the runner-level
		// cap must not shrink it below what the tool itself was told to return.
		&tools.Tool{
			Name: "browser_snapshot", Category: "browser", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "Snapshot a browser tab: visible text and numbered interactive elements.",
			Params:      tools.Obj("", tabParam(), tools.Int("max_chars", "max page text chars (default 5000)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Tab      string
					MaxChars int `json:"max_chars"`
				}](raw)
				if err != nil {
					return "", err
				}
				if a.MaxChars <= 0 {
					a.MaxChars = 5000
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				return m.snapshot(tab, a.MaxChars)
			},
		},
		// Base: acting on what was looked at — follow a link, press a button. Traversal
		// means open → click → snapshot; any tool in that chain that needs a search first
		// breaks the whole point of an interactive browser.
		&tools.Tool{
			Name: "browser_click", Category: "browser", Base: true, Risk: tools.RiskExec, Untrusted: true,
			Description: "Click an element by ref (from the latest snapshot) or CSS selector; returns a fresh snapshot.",
			Params: tools.Obj("", append([]tools.Prop{tools.Int("ref", "element number from the snapshot"), tools.Str("selector", "CSS selector (alternative)"),
				tabParam()}, waitParams()...)...),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Ref          int
					Selector     string
					Tab          string
					WaitSelector string `json:"wait_selector"`
					WaitMS       int    `json:"wait_ms"`
				}](raw)
				if err != nil {
					return "", err
				}
				s, err := sel(a.Ref, a.Selector)
				if err != nil {
					return "", err
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 30*time.Second)
				defer cancel()
				// Click waits for visibility itself in v0.24
				if err := chromedp.Do(tctx, chromedp.Click(s), waitAfter(a.WaitSelector, a.WaitMS, 900*time.Millisecond)); err != nil {
					return "", err
				}
				return m.snapshot(tab, 3500)
			},
		},
		// Base: filling a search box or a login field is as core as clicking — a browser the
		// model can look at but not type into cannot traverse anything with a form in the way.
		&tools.Tool{
			Name: "browser_type", Category: "browser", Base: true, Risk: tools.RiskExec, Untrusted: true,
			Description: "Type text into an input by ref or selector (replacing its content); optionally press Enter. Returns a fresh snapshot. " +
				"For a credential, type secret:<name> (a card from secret_list) instead of the value: the real value is put in at execution time, never shown to you or echoed in snapshots.",
			Params: tools.Obj("text", append([]tools.Prop{tools.Int("ref", "element number from the snapshot"), tools.Str("selector", "CSS selector (alternative)"),
				tools.Str("text", "text to type, or secret:<name> for the value of a secret card"), tools.Bool("submit", "press Enter afterwards"), tabParam()}, waitParams()...)...),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Ref          int
					Selector     string
					Text         string
					Submit       bool
					Tab          string
					WaitSelector string `json:"wait_selector"`
					WaitMS       int    `json:"wait_ms"`
				}](raw)
				if err != nil {
					return "", err
				}
				typed, err := m.resolveSecret(ctx, a.Text) // a card reference becomes the real value here, at the edge
				if err != nil {
					return "", err
				}
				s, err := sel(a.Ref, a.Selector)
				if err != nil {
					return "", err
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 30*time.Second)
				defer cancel()
				// Focus the field and clear it through the page (SetValue fails on a wrapper element or a contenteditable, which is
				// most modern search boxes), then insert the text into whatever has focus: it fires the input events frameworks listen to.
				var status string
				selJSON, _ := json.Marshal(s)
				if st, err := chromedp.Run(tctx, chromedp.Evaluate[string](fmt.Sprintf(focusAndClearJS, selJSON))); err != nil {
					return "", err
				} else {
					status = st
				}
				if status != "ok" {
					return "", fmt.Errorf("cannot type into that element (%s): pick the input field itself from the snapshot", status)
				}
				acts := []chromedp.Action[chromedp.Void]{
					chromedp.Func(func(c context.Context, t *chromedp.Target) error {
						_, err := cdp.Call(c, t, input.InsertText, input.InsertTextParams{Text: typed})
						return err
					}),
				}
				if a.Submit {
					acts = append(acts, chromedp.KeyEvent(kb.Enter), waitAfter(a.WaitSelector, a.WaitMS, 1200*time.Millisecond))
				}
				if err := chromedp.Do(tctx, acts...); err != nil {
					return "", err
				}
				return m.snapshot(tab, 3500)
			},
		},
		&tools.Tool{
			Name: "browser_upload", Category: "browser", Risk: tools.RiskWrite, Untrusted: true,
			Description: "Upload a local file into a <input type=file> element by ref or selector. The path is subject to the same read policy as file_read (e.g. your workspace, or an exported artifact).",
			Params: tools.Obj("path", tools.Int("ref", "element number from the snapshot"), tools.Str("selector", "CSS selector (alternative)"),
				tools.Str("path", "local file path to upload"), tabParam()),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Ref      int
					Selector string
					Path     string
					Tab      string
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Path) == "" {
					return "", errors.New("path is required")
				}
				if m.CanRead == nil {
					return "", errors.New("file uploads are not available")
				}
				if err := m.CanRead(ctx, a.Path); err != nil {
					return "", err
				}
				abs, err := filepath.Abs(a.Path)
				if err != nil {
					return "", err
				}
				if _, err := os.Stat(abs); err != nil {
					return "", fmt.Errorf("cannot read %s: %w", a.Path, err)
				}
				s, err := sel(a.Ref, a.Selector)
				if err != nil {
					return "", err
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 30*time.Second)
				defer cancel()
				if err := chromedp.Do(tctx, chromedp.SetUploadFiles(s, []string{abs})); err != nil {
					return "", err
				}
				return m.snapshot(tab, 3500)
			},
		},
		// Base: some downloads only start from a click inside the page (a JS button, a
		// "download" that is really a POST) — waiting for the file that click produced is
		// the "get" half of look-and-get, not a rare extra.
		&tools.Tool{
			Name: "browser_download_wait", Category: "browser", Base: true, Risk: tools.RiskRead, Untrusted: true, Auto: true,
			Description: "Wait for a file download started in this tab (e.g. by a preceding browser_click on a download link) to finish, then save it as an artifact and return its id/path. Downloads in a browser tab are private to that tab.",
			Params:      tools.Obj("", tabParam(), tools.Int("timeout_s", "max seconds to wait (default 30)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Tab      string
					TimeoutS int `json:"timeout_s"`
				}](raw)
				if err != nil {
					return "", err
				}
				tabID := resolveTabID(env, a.Tab)
				if _, err := m.tabCtx(tabID); err != nil { // ensure the tab (and its download dir) exists
					return "", err
				}
				timeout := 30 * time.Second
				if a.TimeoutS > 0 {
					timeout = time.Duration(a.TimeoutS) * time.Second
				}
				dir := m.downloadDir(tabID)
				deadline := time.Now().Add(timeout)
				var found string
				for {
					if f := completedDownload(dir); f != "" {
						found = f
						break
					}
					if time.Now().After(deadline) {
						break
					}
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-time.After(400 * time.Millisecond):
					}
				}
				if found == "" {
					return "", errors.New("no completed download detected within the timeout")
				}
				data, err := os.ReadFile(found)
				if err != nil {
					return "", err
				}
				if m.Save == nil {
					return fmt.Sprintf("download finished (%s, %d bytes) but artifact storage is unavailable", filepath.Base(found), len(data)), nil
				}
				id, p, err := m.Save(ctx, filepath.Base(found), "application/octet-stream", data, env.Agent)
				if err != nil {
					return "", err
				}
				_ = os.Remove(found)
				return fmt.Sprintf("Download saved as artifact #%d (%s).", id, p), nil
			},
		},
		// Base: seeing the page is sometimes the only way forward (a canvas app, a layout
		// the text snapshot cannot describe) — a screenshot the model cannot take is a
		// browser it is driving half-blind.
		&tools.Tool{
			Name: "browser_screenshot", Category: "browser", Base: true, Risk: tools.RiskWrite, Auto: true,
			Description: "Take a PNG screenshot of a browser tab and save it as an artifact (returns its id and path).",
			Params:      tools.Obj("", tabParam(), tools.Bool("full_page", "capture the whole page")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Tab      string
					FullPage bool `json:"full_page"`
				}](raw)
				if err != nil {
					return "", err
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 40*time.Second)
				defer cancel()
				var buf []byte
				if a.FullPage {
					buf, err = chromedp.Run(tctx, chromedp.FullScreenshot(90))
				} else {
					buf, err = chromedp.Run(tctx, chromedp.CaptureScreenshot())
				}
				if err != nil {
					return "", err
				}
				if m.Save == nil {
					return fmt.Sprintf("screenshot captured (%d bytes) but artifact storage is unavailable", len(buf)), nil
				}
				id, p, err := m.Save(ctx, "screenshot.png", "image/png", buf, env.Agent)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Screenshot saved as artifact #%d (%s).", id, p), nil
			},
		},
		// Base: the escape hatch for pages whose data the snapshot does not expose — the
		// natural continuation of "look at this site" when looking is not enough.
		&tools.Tool{
			Name: "browser_eval", Category: "browser", Base: true, Risk: tools.RiskExec, Untrusted: true,
			Description: "Evaluate JavaScript in a tab and return the JSON result (for scraping data the snapshot does not expose). An expression works, and so does a function body that ends in return; promises are awaited.",
			Params:      tools.Obj("js", tools.Str("js", "JavaScript expression"), tabParam()),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					JS  string
					Tab string
				}](raw)
				if err != nil {
					return "", err
				}
				tab, err := m.tabCtx(resolveTabID(env, a.Tab))
				if err != nil {
					return "", err
				}
				tctx, cancel := context.WithTimeout(tab, 30*time.Second)
				defer cancel()
				res, err := chromedp.Run(tctx, chromedp.Evaluate[any](a.JS, chromedp.EvalAwaitPromise))
				if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
					// a script written as a function body ("return document.title"): run it as one
					res, err = chromedp.Run(tctx, chromedp.Evaluate[any]("(async function(){\n"+a.JS+"\n})()", chromedp.EvalAwaitPromise))
				}
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(res)
				return m.scrub(string(b)), nil
			},
		},
		&tools.Tool{
			Name: "browser_tab_list", Category: "browser", Risk: tools.RiskRead, Untrusted: true, Auto: true,
			Description: "List every open browser tab (id, URL, title) — including ones other tasks left open — so you can target one explicitly with 'tab' instead of guessing.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				tabs := m.listTabs()
				if len(tabs) == 0 {
					return "No open tabs.", nil
				}
				var sb strings.Builder
				for _, t := range tabs {
					fmt.Fprintf(&sb, "%s — %s (%s)\n", t.ID, t.Title, t.URL)
				}
				return m.scrub(sb.String()), nil
			},
		},
		&tools.Tool{
			Name: "browser_tab_close", Category: "browser", Risk: tools.RiskWrite, Auto: true,
			Description: "Close one browser tab (default: your own for this task) and free its resources. The browser itself and other tabs stay open.",
			Params:      tools.Obj("", tabParam()),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ Tab string }](raw)
				if err != nil {
					return "", err
				}
				id := resolveTabID(env, a.Tab)
				if !m.closeTab(id) {
					return fmt.Sprintf("Tab %q was not open.", id), nil
				}
				return fmt.Sprintf("Tab %q closed.", id), nil
			},
		},
		&tools.Tool{
			Name: "browser_shutdown", Category: "browser", Risk: tools.RiskWrite, Auto: true,
			Description: "Close the entire browser and every tab, freeing all resources (the profile with cookies is kept). Use browser_tab_close for just your own tab.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				m.Stop()
				return "Browser closed.", nil
			},
		},
	)
}

// completedDownload returns the path of a fully-downloaded file in dir, or "" if none — Chrome names an
// in-progress download "<name>.crdownload" and renames it atomically to its final name only once complete,
// so the mere presence of a non-.crdownload file is sufficient (no separate size-stability check needed).
func completedDownload(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".crdownload") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		return filepath.Join(dir, e.Name())
	}
	return ""
}

// focusAndClearJS focuses the text field a selector points at (or the field inside a wrapper) and empties it the way a user would, so
// the page's own listeners see it. It answers "ok" or why that element cannot take text.
const focusAndClearJS = `(function(sel){var el=document.querySelector(sel);if(!el)return "no element matches";var t=el;
if(!t.matches('input,textarea,[contenteditable=""],[contenteditable="true"]')){var inner=el.querySelector('input,textarea,[contenteditable=""],[contenteditable="true"]');if(inner)t=inner}
t.scrollIntoView({block:"center"});t.focus();
if('value' in t){var proto=t instanceof HTMLTextAreaElement?HTMLTextAreaElement.prototype:HTMLInputElement.prototype;var d=Object.getOwnPropertyDescriptor(proto,'value');if(d&&d.set)d.set.call(t,'');else t.value='';t.dispatchEvent(new Event('input',{bubbles:true}));return "ok"}
if(t.isContentEditable){t.textContent='';t.dispatchEvent(new Event('input',{bubbles:true}));return "ok"}
return "it is a "+t.tagName.toLowerCase()+", not a text field"})(%s)`
