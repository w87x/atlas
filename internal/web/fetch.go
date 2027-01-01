package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html/charset"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// Renderer renders a page in a real browser (implemented by package browser).
type Renderer interface {
	Render(ctx context.Context, rawURL, waitSelector string, wait time.Duration) (html string, err error)
	Available() bool
}

// Solver passes the challenges in front of a URL and returns the page it
// clears to (implemented by internal/integrations/acf, which drives the acf
// library). The web package keeps its own result type so the dependency
// points the other way, exactly as with Renderer: the solver does the
// fetching, the fetcher turns what comes back into a Page — charset decoding
// included.
type Solver interface {
	Solve(ctx context.Context, rawURL string) (*Solved, error)
	// Available reports whether the solver may run at all (wired and not
	// disabled in settings): the goja engine needs nothing external, so a
	// wired solver is always available.
	Available(ctx context.Context) bool
}

// Solved is the result of a Solver call: the page a challenge cleared to,
// plus what the solver did to get there.
type Solved struct {
	FinalURL    string
	Status      int
	ContentType string
	Body        []byte // the raw body; the fetcher decodes it
	Cleared     bool   // a challenge was solved (or a cached clearance was valid)
	FromCache   bool   // a stored clearance still verified on a fresh fetch
	Engine      string // goja | cdp | llm | cache | "" when nothing was needed
	Trail       []string
}

type Page struct {
	URL               string
	FinalURL          string
	Status            int
	ContentType       string
	Body              string // raw body (HTML or text)
	Rendered          bool   // came from the browser
	Via               string // http | flare | acf | browser | archive: how it was fetched
	Learned           bool   // the method was chosen because it worked for this site before
	WallNote          string // a blocked page: what was tried and what the wall looked like
	Engine            string // the solver's engine when Via is acf (goja | cdp | llm | cache)
	ArchiveSource     string
	ArchiveTimestamp  string
	ArchiveCollection string
	ArchiveURL        string
}

type Fetcher struct {
	Settings *settings.Store
	Browser  Renderer
	// Solver passes Cloudflare-style challenges for the auto ladder and the
	// render=acf lane (implemented by internal/integrations/acf). Nil (tests,
	// or no wiring) keeps the ladder exactly as it was.
	Solver               Solver
	AllowPrivate         bool   // tests / advanced users; also settings.Web.AllowPrivate
	ArchiveBase          string // wayback mirror for the blocked-page fallback (tests override)
	ArquivoBase          string // Arquivo.pt base (tests override)
	CommonCrawlIndexBase string // test overrides
	CommonCrawlDataBase  string
	FlareProbeURL        string // tests override; the default is the FlareSolverr bind (see resolveFlare)

	prefMu sync.Mutex
	prefs  map[string]hostPref // host -> the fetch method that worked (see learn)

	downMu sync.Mutex
	down   map[string]time.Time // hostname -> when its DNS lookup last failed outright

	flareMu      sync.Mutex
	flareURL     string    // the auto-detected FlareSolverr base URL ("" while none was found)
	flareProbeAt time.Time // when the default port was last probed
}

// hostDownCooldown: once a host's DNS lookup fails outright ("no such host"), skip it for this long instead
// of re-resolving it on every subsequent web_fetch call — a host that doesn't exist right now won't exist a
// second later either, and repeatedly hammering it (or the resolver) on every retry helps nobody.
const hostDownCooldown = 10 * time.Minute

// hostDownSince reports whether host's DNS lookup recently failed outright, and when. A stale entry (past
// the cooldown) is treated as expired and cleared, so a host that recovers is tried again normally.
func (f *Fetcher) hostDownSince(host string) (time.Time, bool) {
	f.downMu.Lock()
	defer f.downMu.Unlock()
	t, ok := f.down[host]
	if ok && time.Since(t) > hostDownCooldown {
		delete(f.down, host)
		return time.Time{}, false
	}
	return t, ok
}

func (f *Fetcher) markHostDown(host string) {
	f.downMu.Lock()
	defer f.downMu.Unlock()
	if f.down == nil {
		f.down = map[string]time.Time{}
	}
	f.down[host] = time.Now()
}

// isHostNotFound reports a DNS resolution failure specifically (the host does not exist), as opposed to a
// timeout or connection refusal — those can be transient network/firewall blips and are not grounds to stop
// trying, but "no such host" is a much stronger signal worth a real cooldown.
func isHostNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// checkURL validates the scheme; private-address blocking happens in netguard (dial time and per request).
func checkURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid URL %q (http/https only)", raw)
	}
	return u, nil
}

func (f *Fetcher) allowPrivate(cfg settings.Web) bool { return f.AllowPrivate || cfg.AllowPrivate }

// Fetch retrieves a page. mode: "auto" (HTTP, escalating to the acf solver,
// FlareSolverr or the browser when the page looks blocked or client-rendered),
// "http", "browser", "flare" or "acf".
func (f *Fetcher) Fetch(ctx context.Context, raw, mode, waitSel string, wait time.Duration) (*Page, error) {
	u, err := checkURL(raw)
	if err != nil {
		return nil, err
	}
	if since, down := f.hostDownSince(u.Hostname()); down {
		if mode != "http" && mode != "browser" {
			if p, err := f.autoArchive(ctx, settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{}), u); err == nil {
				return p, nil
			}
		}
		return nil, fmt.Errorf("%s was unreachable %s ago (DNS lookup failed) — not retrying yet to avoid hammering a dead host; try again later or with render=browser", u.Hostname(), time.Since(since).Round(time.Second))
	}
	cfg := settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{})
	if !f.allowPrivate(cfg) {
		if err := netguard.CheckURL(ctx, u.String()); err != nil {
			if isHostNotFound(err) && mode != "http" && mode != "browser" {
				if p, aerr := f.autoArchive(ctx, cfg, u); aerr == nil {
					return p, nil
				}
			}
			return nil, err
		}
	}
	if mode == "browser" {
		return f.viaBrowser(ctx, u.String(), waitSel, wait)
	}
	if mode == "flare" {
		// render=flare is the explicit lane: the caller names the solver, and a solver that is
		// neither configured nor running is a straight honest error — not a silent fallthrough
		// that would hide the wiring problem behind the plain page it was meant to beat.
		if fu := f.resolveFlare(ctx, cfg); fu != "" {
			cfg.FlareSolverrURL = fu
			return f.viaFlare(ctx, cfg, u.String())
		}
		return nil, errors.New("FlareSolverr is not reachable: set its URL in Settings → Web (the default bind is http://127.0.0.1:8191) — or start its container, and Atlas will find it there automatically")
	}
	if mode == "acf" {
		// the explicit solver lane, same honest-error rule as flare
		if f.Solver != nil && f.Solver.Available(ctx) {
			return f.viaACF(ctx, u.String())
		}
		return nil, errors.New("the acf solver is not available: it is wired by the app, and Settings → Integrations (acf) can take it out — put it back there, or use render=auto")
	}
	if mode == "http" {
		return f.viaHTTP(ctx, u, cfg)
	}
	// auto: a method that worked for this site before goes first, so a protected site is not fetched the slow way
	// on every visit
	if via := f.learned(ctx, u.Hostname()); via != "" {
		var p *Page
		var err error
		switch via {
		case "flare":
			if fu := f.resolveFlare(ctx, cfg); fu != "" { // the setting, or the default bind a container owns
				cfg.FlareSolverrURL = fu
				p, err = f.viaFlare(ctx, cfg, u.String())
			}
		case "acf":
			if f.Solver != nil && f.Solver.Available(ctx) {
				p, err = f.viaACF(ctx, u.String())
			}
		case "browser":
			if f.Browser != nil && f.Browser.Available() {
				p, err = f.viaBrowser(ctx, u.String(), waitSel, wait)
			}
		case "archive":
			// Old archive preferences must not hide a recovered live site.
			f.learn(ctx, u.Hostname(), "")
		}
		if p != nil && err == nil && p.Status/100 == 2 && !LooksLikeChallenge(p.Body) {
			p.Learned = true
			return p, nil
		}
		f.learn(ctx, u.Hostname(), "") // it no longer works: forget it and take the normal route
	}
	page, err := f.fetchAuto(ctx, u, cfg, waitSel, wait)
	if err == nil && page != nil && page.Status/100 == 2 {
		f.learn(ctx, u.Hostname(), map[string]string{"flare": "flare", "acf": "acf", "browser": "browser"}[page.Via])
	}
	return page, err
}

// fetchAuto is the default route: plain HTTP, escalating to the acf solver,
// FlareSolverr or the browser when the page is blocked or needs JavaScript.
func (f *Fetcher) fetchAuto(ctx context.Context, u *url.URL, cfg settings.Web, waitSel string, wait time.Duration) (*Page, error) {
	page, herr := f.viaHTTP(ctx, u, cfg)
	// A wall is a wall however it answers. DataDome, Akamai, PerimeterX and friends often refuse
	// with a bare 403/429/503 and no challenge text at all — the status alone is the signal, and
	// the browser (the one client that looks like a person) deserves its chance before anything
	// else. A robot-check shell may also answer 200: a 2xx HTML body shaped like a challenge is a
	// block, not a page.
	blocked := herr == nil && (page.Status == 403 || page.Status == 429 || page.Status == 503)
	challenge := herr == nil && page.Status/100 == 2 && strings.Contains(page.ContentType, "html") && LooksLikeChallenge(page.Body)
	needsJS := herr == nil && page.Status/100 == 2 && strings.Contains(page.ContentType, "html") && clientRendered(page.Body)
	// tried records what the wall was answered with, so the page can name its own dead end when
	// nothing worked — a model that reads "FlareSolverr not configured" goes around the wall
	// instead of grinding six scripts against it.
	var tried []string
	if blocked || challenge {
		// acf first: the in-process solver with its own clearance cache — a solved host costs one
		// HTTP request next time, and its engine chain (goja → cdp → llm) attacks the challenge
		// without a second browser. FlareSolverr and the browser stay behind it for the walls acf
		// does not pass.
		if f.Solver != nil && f.Solver.Available(ctx) {
			p, err := f.viaACF(ctx, u.String())
			switch {
			case err != nil:
				tried = append(tried, "acf failed: "+briefErr(err))
			case LooksLikeChallenge(p.Body): // the solver answered with another shell: it did not pass
				tried = append(tried, "acf came back with another challenge shell")
			default:
				return p, nil
			}
		}
		if fu := f.resolveFlare(ctx, cfg); fu != "" {
			cfg.FlareSolverrURL = fu
			p, err := f.viaFlare(ctx, cfg, u.String())
			switch {
			case err != nil:
				tried = append(tried, "FlareSolverr failed: "+briefErr(err))
			case LooksLikeChallenge(p.Body): // the solver answered with another shell: it did not pass
				tried = append(tried, "FlareSolverr came back with another challenge shell")
			default:
				return p, nil
			}
		} else {
			tried = append(tried, "FlareSolverr not configured (Settings → Web — or just start its container: the default bind http://127.0.0.1:8191 is found automatically)")
		}
	}
	if (herr != nil || blocked || challenge || needsJS) && f.Browser != nil && f.Browser.Available() {
		if p, err := f.viaBrowser(ctx, u.String(), waitSel, wait); err == nil && p != nil && !LooksLikeChallenge(p.Body) {
			return p, nil
		} else if herr == nil && !blocked && !challenge && !needsJS {
			return page, nil
		}
		if blocked || challenge {
			tried = append(tried, "the browser could not pass the wall either")
		}
	} else if blocked || challenge {
		tried = append(tried, "no browser on this machine")
	}
	// a page that still looks hard-blocked after flare/browser: read its latest wayback snapshot
	// instead — anti-bot walls deny the live site to us, not the memory of it. A bare 403/429/503
	// counts here too: it was tried through the browser above, not skipped.
	stillBlocked := herr != nil || (page != nil && (blocked || challenge || page.Status == 403 || page.Status == 404 || page.Status == 410 || page.Status == 429 || page.Status >= 500))
	if stillBlocked && ctx.Err() == nil {
		if p, err := f.autoArchive(ctx, cfg, u); err == nil && p != nil {
			return p, nil
		}
		if blocked || challenge {
			tried = append(tried, "no archived snapshot found")
		}
	}
	// The wall stands: hand the page back with its dead end named — the status alone reads as bad
	// luck and invites retry grinding; the note tells the model this is a wall and which doors it
	// already knocked on.
	if (blocked || challenge) && page != nil && len(tried) > 0 {
		page.WallNote = "this page answered like an anti-bot wall (HTTP " + strconv.Itoa(page.Status) + "); tried: " + strings.Join(tried, "; ") + ". Do not retry this URL — go around it (web_archive_search, the site RSS/JSON surface, or another source)."
	}
	return page, herr
}

// LooksLikeChallenge reports whether a page body is an anti-bot shell rather than content —
// the markers of the interstitials vendors serve, not the word of the vendor: half the web runs
// behind Cloudflare and says so in its markup, and a contact form with a captcha is a real page,
// so loose words like those must not judge a fetched page (they did: a browser render of a
// perfectly good page was thrown away as "still blocked"). Every string below belongs to a
// robot-check shell across vendors (Cloudflare, DataDome, PerimeterX and friends) and to
// nothing a person would call the content they asked for.
func LooksLikeChallenge(body string) bool {
	l := strings.ToLower(body)
	return strings.Contains(l, "just a moment") || // Cloudflare interstitial
		strings.Contains(l, "cf-chl") || // Cloudflare challenge parameter
		strings.Contains(l, "challenge-platform") || // Cloudflare bundle path
		strings.Contains(l, "checking your browser") || // Cloudflare, older
		strings.Contains(l, "attention required") || // Cloudflare hard block
		strings.Contains(l, "verify you are human") || // DataDome and friends
		strings.Contains(l, "human verification") ||
		strings.Contains(l, "bot verification") ||
		strings.Contains(l, "press & hold") || // PerimeterX press-and-hold
		strings.Contains(l, "px-captcha") || // PerimeterX
		strings.Contains(l, "datadome") ||
		strings.Contains(l, "challenge-form") // DuckDuckGo anomaly shell
}

// briefErr keeps one line of an error for the wall note: the caller needs the reason, not the
// whole stack of a dead container.
func briefErr(err error) string {
	s := err.Error()
	if r := []rune(s); len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

// clientRendered guesses that the visible text is tiny compared to the markup (SPA shell).
func clientRendered(body string) bool {
	if len(body) < 300 {
		return false
	}
	doc, err := Parse(body)
	if err != nil {
		return false
	}
	txt := len(textOf(mainNode(doc)))
	return txt < 200 && (strings.Contains(body, "id=\"root\"") || strings.Contains(body, "id=\"app\"") || strings.Contains(body, "__NEXT_DATA__") || strings.Contains(strings.ToLower(body), "enable javascript"))
}

func (f *Fetcher) viaHTTP(ctx context.Context, u *url.URL, cfg settings.Web) (*Page, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("User-Agent", userAgent(cfg))
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,text/plain;q=0.8,*/*;q=0.5")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,ru;q=0.6")
	resp, err := netguard.Client(f.allowPrivate(cfg), 40*time.Second).Do(req)
	if err != nil {
		if isHostNotFound(err) {
			f.markHostDown(u.Hostname())
		}
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 6<<20))
	if err != nil {
		return nil, err
	}
	return &Page{URL: u.String(), FinalURL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: decodeBody(b, resp.Header.Get("Content-Type")), Via: "http"}, nil
}

func (f *Fetcher) viaBrowser(ctx context.Context, raw, waitSel string, wait time.Duration) (*Page, error) {
	if f.Browser == nil || !f.Browser.Available() {
		return nil, errors.New("browser is not available (install Chrome or configure a remote DevTools URL)")
	}
	h, err := f.Browser.Render(ctx, raw, waitSel, wait)
	if err != nil {
		return nil, err
	}
	return &Page{URL: raw, FinalURL: raw, Status: 200, ContentType: "text/html", Body: h, Rendered: true, Via: "browser"}, nil
}

// viaArchive reads the page's latest web.archive.org snapshot. Mirrors the fetcher's own http client
// (netguard re-checks the archive URL; its dial-time guard also re-checks each redirect hop). A missing
// or unreachable snapshot returns an error — callers fall back to the blocked live page.
func (f *Fetcher) viaArchive(ctx context.Context, cfg settings.Web, u *url.URL) (*Page, error) {
	if f.isArchiveHost(u) {
		return nil, errors.New("archive fallback for an archive page makes no sense")
	}
	if _, err := f.publicArchiveTarget(ctx, u.String()); err != nil {
		return nil, err
	}
	base := f.waybackBase()
	au, err := url.Parse(strings.TrimRight(base, "/") + "/web/latest/" + u.String())
	if err != nil {
		return nil, err
	}
	if !f.allowPrivate(cfg) {
		if err := netguard.CheckURL(ctx, au.String()); err != nil {
			return nil, err
		}
	}
	p, err := f.archiveHTTP(ctx, au, cfg)
	if err != nil {
		return nil, err
	}
	final, parseErr := url.Parse(p.FinalURL)
	if parseErr != nil || !sameAuthority(final, au) {
		return nil, errors.New("archive redirected outside its host")
	}
	if p.Status/100 != 2 || p.Body == "" || LooksLikeChallenge(p.Body) {
		return nil, fmt.Errorf("no usable snapshot: archive returned HTTP %d", p.Status)
	}
	stamp := archiveTimestamp(p.FinalURL)
	return &Page{URL: u.String(), FinalURL: p.FinalURL, Status: p.Status, ContentType: p.ContentType, Body: p.Body, Via: "archive", ArchiveSource: "wayback", ArchiveTimestamp: stamp, ArchiveURL: p.FinalURL}, nil
}

func (f *Fetcher) isArchiveHost(u *url.URL) bool {
	for _, base := range []string{f.waybackBase(), f.arquivoBase()} {
		if bu, err := url.Parse(base); err == nil && sameAuthority(bu, u) {
			return true
		}
	}
	return false
}

func archiveTimestamp(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, p := range parts {
		if (p == "web" || p == "replay" || p == "wayback") && i+1 < len(parts) {
			v := parts[i+1]
			if len(v) >= 14 {
				v = v[:14]
				if _, err := archiveDate(v); err == nil {
					return v
				}
			}
		}
	}
	return ""
}

// viaFlare solves Cloudflare-style challenges through a FlareSolverr instance. The client is
// netguard's (proxy-aware): a remote FlareSolverr behind an environment proxy stays reachable,
// while a local one (127.0.0.1) is never sent through a proxy — Go's ProxyFromEnvironment keeps
// loopback direct. Private addresses stay allowed: FlareSolverr usually runs on this host.
// flareProbeTTL: how long one probe of the default FlareSolverr port is trusted, found or not. A
// user who starts the container later gets picked up within this window; a refused dial is
// practically free, but a hung port should not be re-dialled on every fetch either.
const flareProbeTTL = 10 * time.Minute

// resolveFlare returns the FlareSolverr base URL to use: the setting wins; empty means try the
// well-known default bind (http://127.0.0.1:8191 — what every FlareSolverr container listens on)
// with one cheap /health probe. This is what makes the connection first-class: a user who just
// runs the container gets a working solver without ever learning that settings exist.
func (f *Fetcher) resolveFlare(ctx context.Context, cfg settings.Web) string {
	if cfg.FlareSolverrURL != "" {
		return strings.TrimRight(cfg.FlareSolverrURL, "/")
	}
	f.flareMu.Lock()
	defer f.flareMu.Unlock()
	if f.flareURL != "" || time.Since(f.flareProbeAt) < flareProbeTTL {
		return f.flareURL // a hit, or a fresh negative: trust it for the TTL
	}
	base := f.FlareProbeURL
	if base == "" {
		base = "http://127.0.0.1:8191"
	}
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	f.flareProbeAt = time.Now()
	req, _ := http.NewRequestWithContext(c, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
	resp, err := netguard.Client(true, 3*time.Second).Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			f.flareURL = strings.TrimRight(base, "/")
		}
	}
	return f.flareURL
}

func (f *Fetcher) viaFlare(ctx context.Context, cfg settings.Web, target string) (*Page, error) {
	body, _ := json.Marshal(map[string]any{"cmd": "request.get", "url": target, "maxTimeout": 60000})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.FlareSolverrURL, "/")+"/v1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := netguard.Client(true, 75*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Status   string `json:"status"`
		Message  string `json:"message"`
		Solution struct {
			URL      string `json:"url"`
			Status   int    `json:"status"`
			Response string `json:"response"`
		} `json:"solution"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	if r.Status != "ok" {
		return nil, fmt.Errorf("flaresolverr: %s", r.Message)
	}
	return &Page{URL: target, FinalURL: r.Solution.URL, Status: r.Solution.Status, ContentType: "text/html", Body: r.Solution.Response, Rendered: true, Via: "flare"}, nil
}

// viaACF fetches target through the acf solver: the engine chain (goja → cdp →
// llm) passes whatever challenge stands in front, the clearance cache in the
// atlas database makes the next visit of the same host a single request, and
// what comes back is decoded exactly like any other body. Engine is kept for
// the head note — the page can say it was fetched by acf via goja, not merely
// "rendered".
func (f *Fetcher) viaACF(ctx context.Context, target string) (*Page, error) {
	s, err := f.Solver.Solve(ctx, target)
	if err != nil {
		return nil, err
	}
	ct := s.ContentType
	page := &Page{
		URL: target, FinalURL: s.FinalURL, Status: s.Status,
		ContentType: ct, Body: decodeBody(s.Body, ct),
		Rendered: s.Engine != "", Via: "acf", Engine: s.Engine,
	}
	return page, nil
}

// decodeBody converts the body to UTF-8 using the declared charset (header, BOM or <meta>), so
// windows-1251/koi8-r/shift-jis pages come out readable.
func decodeBody(b []byte, ct string) string {
	// a PDF must reach the extractor as its raw bytes: running binary through a
	// charset decoder would replace its byte streams with U+FFFD and break
	// pdfText even on servers that label a PDF with a charset by mistake
	if strings.Contains(strings.ToLower(ct), "pdf") {
		return string(b)
	}
	r, err := charset.NewReader(bytes.NewReader(b), ct)
	if err != nil {
		return string(b)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return string(b)
	}
	return string(out)
}

// ── what worked for a site ──────────────────────────────────────────────────

const learnedTTL = 14 * 24 * time.Hour

type hostPref struct {
	Via string    `json:"via"`
	At  time.Time `json:"at"`
}

func (f *Fetcher) loadPrefs(ctx context.Context) {
	f.prefMu.Lock()
	defer f.prefMu.Unlock()
	if f.prefs == nil {
		f.prefs = map[string]hostPref{}
		if f.Settings != nil {
			f.prefs = settings.Load(ctx, f.Settings, "web.hosts", map[string]hostPref{})
			if f.prefs == nil {
				f.prefs = map[string]hostPref{}
			}
		}
	}
}

func (f *Fetcher) learned(ctx context.Context, host string) string {
	f.loadPrefs(ctx)
	f.prefMu.Lock()
	defer f.prefMu.Unlock()
	p, ok := f.prefs[host]
	if !ok || time.Since(p.At) > learnedTTL {
		return ""
	}
	return p.Via
}

// learn records which method produced a good page for host ("" clears the entry); it writes only when something
// changed, and keeps the table small.
func (f *Fetcher) learn(ctx context.Context, host, via string) {
	f.loadPrefs(ctx)
	f.prefMu.Lock()
	cur, had := f.prefs[host]
	switch {
	case via == "" && !had:
		f.prefMu.Unlock()
		return
	case via == "":
		delete(f.prefs, host)
	case had && cur.Via == via && time.Since(cur.At) < learnedTTL/2:
		f.prefMu.Unlock()
		return
	default:
		f.prefs[host] = hostPref{Via: via, At: time.Now()}
	}
	if len(f.prefs) > 300 {
		for h, p := range f.prefs {
			if time.Since(p.At) > learnedTTL {
				delete(f.prefs, h)
			}
		}
	}
	snapshot := make(map[string]hostPref, len(f.prefs))
	for k, v := range f.prefs {
		snapshot[k] = v
	}
	f.prefMu.Unlock()
	if f.Settings != nil {
		_ = f.Settings.Set(ctx, "web.hosts", snapshot)
	}
}

// ── network capture ─────────────────────────────────────────────────────────

// CapturedJSON is a JSON response the page fetched by itself while loading (its data API).
type CapturedJSON struct {
	URL       string `json:"url"`
	Status    int    `json:"status"`
	Body      string `json:"body"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Capture is what a page's own network traffic revealed.
type Capture struct {
	JSON     []CapturedJSON `json:"json"`
	Media    []string       `json:"media"` // stream / video / audio URLs the player requested
	Requests int            `json:"requests"`
}

// Capturer is a renderer that can also record the page's network traffic.
type Capturer interface {
	Capture(ctx context.Context, rawURL, waitSelector string, wait time.Duration) (html string, c Capture, err error)
}

// CaptureFetch renders a page in the browser and records its JSON API responses and media requests. Many sites
// load their data from such calls, and stream URLs never appear in the HTML at all.
func (f *Fetcher) CaptureFetch(ctx context.Context, raw, waitSel string, wait time.Duration) (*Page, *Capture, error) {
	u, err := checkURL(raw)
	if err != nil {
		return nil, nil, err
	}
	cfg := settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{})
	if !f.allowPrivate(cfg) {
		if err := netguard.CheckURL(ctx, u.String()); err != nil {
			return nil, nil, err
		}
	}
	cp, ok := f.Browser.(Capturer)
	if f.Browser == nil || !ok || !f.Browser.Available() {
		return nil, nil, errors.New("network capture needs the browser (install Chrome or configure a remote DevTools URL)")
	}
	h, c, err := cp.Capture(ctx, u.String(), waitSel, wait)
	if err != nil {
		return nil, nil, err
	}
	return &Page{URL: u.String(), FinalURL: u.String(), Status: 200, ContentType: "text/html", Body: h, Rendered: true, Via: "browser"}, &c, nil
}
