// Package opds reads an OPDS 1.x e-book catalog — a LAN Calibre, Calibre-Web,
// COPS or any other Atom-based catalog — through the read flow a personal
// atlas needs: search, the root shelves, browsing by feed and one book's
// detail. The catalog URL, optional HTTP basic auth and the transport knobs
// come from settings. Everything here is a read-only client: acquisitions
// surface as URLs and are never downloaded.
package opds

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

const (
	// defaultTimeoutSeconds caps one HTTP request (the toolbox module's 20 s).
	defaultTimeoutSeconds = 20
	// maxResponseBytes caps what a single feed may occupy in memory.
	maxResponseBytes = 8 << 20
	// listSummaryRunes / detailSummaryRunes are the summary cuts in list and
	// book-detail views.
	listSummaryRunes   = 300
	detailSummaryRunes = 1200
	// searchMaxPages bounds how many rel="next" pages a search follows.
	searchMaxPages = 3
	// defaultSearchLimit / maxSearchLimit bound a search's result list.
	defaultSearchLimit = 15
	maxSearchLimit     = 40
	// bookDetailLimit bounds how many acquisition entries opds_get_book renders
	// in full before pointing at opds_browse.
	bookDetailLimit = 10
)

// catalogUserAgent is what the module sent: some catalogs sniff browsers.
const catalogUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

// errNotConfigured is what every tool returns until a catalog URL is set.
var errNotConfigured = errors.New("no OPDS catalog configured — Settings → Integrations.")

// Service is the OPDS integration state: the settings store plus the catalog
// root (title, shelves, search template) cached per settings generation, so
// opds_list_shelves and search-template discovery cost an extra request only once
// per settings change. A single Service is safe for concurrent use.
type Service struct {
	Settings *settings.Store
	// Sim: the runtime sim lane — the catalog answers from fixtures (see sim.go).
	Sim bool

	mu      sync.Mutex
	rootFor string    // settings fingerprint the cached root belongs to
	root    *rootFeed // nil until the first successful fetch
}

// New returns an OPDS service reading its catalog from the settings store.
func New(st *settings.Store) *Service {
	return &Service{Settings: st}
}

// rootFeed is the cached catalog root: its title, its navigation sections
// (the shelves opds_browse drills into) and the resolved search template.
type rootFeed struct {
	title          string
	sections       []navSection
	searchTemplate string
}

// navSection is one root entry: where it lives and the path to browse it.
type navSection struct {
	Title string
	Path  string
}

// config loads the catalog settings and applies defaults. A missing URL
// means the integration is not configured.
func (s *Service) config(ctx context.Context) (settings.Opds, error) {
	cfg := settings.Load(ctx, s.Settings, settings.KeyOpds, settings.DefaultOpds())
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if cfg.URL == "" {
		if s.Sim { // the sim lane answers from fixtures even unconfigured
			return cfg, nil
		}
		return cfg, errNotConfigured
	}
	if !strings.HasPrefix(cfg.URL, "http://") && !strings.HasPrefix(cfg.URL, "https://") {
		return cfg, errors.New("the configured OPDS URL must start with http:// or https://")
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeoutSeconds
	}
	return cfg, nil
}

// fingerprint identifies the settings generation a cached root feed belongs
// to: connection-relevant fields only (jackett's cache-key convention).
func fingerprint(cfg settings.Opds) string {
	return cfg.URL + "\x00" + cfg.Username + "\x00" + cfg.Password + "\x00" +
		fmt.Sprint(cfg.InsecureTLS) + "\x00" + fmt.Sprint(cfg.TimeoutSeconds)
}

// httpClient builds a netguard-guarded client for one call: the dialer
// refuses private destinations unless allowed, redirects are re-checked by
// name, and InsecureTLS opts into the self-signed certificates a LAN server
// usually carries (the synology client's pattern).
func httpClient(cfg settings.Opds) *http.Client {
	d := netguard.Dialer(cfg.AllowPrivate)
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         d.DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	}
	if cfg.InsecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}
	allowPrivate := cfg.AllowPrivate
	return &http.Client{
		Timeout:   time.Duration(cfg.TimeoutSeconds) * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return errors.New("too many redirects")
			}
			if !allowPrivate {
				return netguard.CheckURL(req.Context(), req.URL.String())
			}
			return nil
		},
	}
}

// ensureRoot returns the cached root for the current settings, fetching and
// caching it on a miss. Unlike the module, failures are not cached: a catalog
// that was unreachable gets retried on the next call.
func (s *Service) ensureRoot(ctx context.Context, hc *http.Client, cfg settings.Opds) (*rootFeed, error) {
	if s.Sim {
		return s.simRoot(cfg), nil
	}
	fp := fingerprint(cfg)

	s.mu.Lock()
	if s.root != nil && s.rootFor == fp {
		r := s.root
		s.mu.Unlock()
		return r, nil
	}
	s.mu.Unlock()

	feed, err := s.fetchFeed(ctx, hc, cfg, cfg.URL)
	if err != nil {
		return nil, err
	}
	tmpl, err := discoverSearchTemplate(ctx, hc, cfg, feed)
	if err != nil {
		return nil, err
	}

	r := &rootFeed{title: feed.Title, searchTemplate: tmpl}
	for _, e := range feed.Entries {
		if href, ok := entryNavPath(e, cfg.URL); ok {
			r.sections = append(r.sections, navSection{Title: strings.TrimSpace(e.Title), Path: href})
		}
	}

	s.mu.Lock()
	s.root, s.rootFor = r, fp
	s.mu.Unlock()
	return r, nil
}

// discoverSearchTemplate resolves the catalog's search URL template from the
// root feed's rel="search" link: an Atom link is the template itself, an
// OpenSearch description document carries it inside. An empty result means
// the catalog does not advertise search; the caller decides what to say.
func discoverSearchTemplate(ctx context.Context, hc *http.Client, cfg settings.Opds, feed *atomFeed) (string, error) {
	for _, l := range feed.Links {
		if l.Rel != "search" {
			continue
		}
		if strings.Contains(l.Type, "application/atom+xml") {
			return l.Href, nil
		}
		body, err := fetch(ctx, hc, cfg, resolveHrefAgainst(l.Href, cfg.URL))
		if err != nil {
			return "", fmt.Errorf("fetch OpenSearch description: %w", err)
		}
		var osd struct {
			URLs []struct {
				Type     string `xml:"type,attr"`
				Template string `xml:"template,attr"`
			} `xml:"Url"`
		}
		if err := xml.Unmarshal(body, &osd); err != nil {
			return "", fmt.Errorf("parse OpenSearch description: %w", err)
		}
		for _, u := range osd.URLs {
			if strings.Contains(u.Type, "application/atom+xml") {
				return u.Template, nil
			}
		}
	}
	return "", nil
}

// searchURL builds the first page of a search from the catalog's template
// (its {searchTerms} placeholder swapped for the escaped query, the module's
// scheme). A relative template is resolved against the catalog root, which
// the module never needed (its configured catalogs were absolute) but a LAN
// Calibre's OpenSearch template is not.
func searchURL(tmpl, query, base string) string {
	u := strings.ReplaceAll(tmpl, "{searchTerms}", url.QueryEscape(query))
	ref, err := url.Parse(u)
	if err != nil {
		return u
	}
	if ref.IsAbs() {
		return u
	}
	b, err := url.Parse(base)
	if err != nil {
		return u
	}
	return b.ResolveReference(ref).String()
}

// ├── HTTP ────────────────────────────────────────────────────────────────────

// fetch GETs rawURL — the catalog's basic auth, if configured, attached —
// and returns the capped body. A non-200 reports the status with the URL.
// The browser-like user agent and wide Accept header are the module's.
func fetch(ctx context.Context, hc *http.Client, cfg settings.Opds, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", catalogUserAgent)
	req.Header.Set("Accept", "application/atom+xml, application/xml, text/xml, */*")
	if cfg.Username != "" || cfg.Password != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
}

// fetchFeed fetches and parses one Atom feed. Non-UTF-8 charset declarations
// pass the bytes through undecoded (stdlib-only house rule; UTF-8 is native).
func (s *Service) fetchFeed(ctx context.Context, hc *http.Client, cfg settings.Opds, rawURL string) (*atomFeed, error) {
	if s.Sim {
		return s.simFetch(cfg, rawURL), nil
	}
	body, err := fetch(ctx, hc, cfg, rawURL)
	if err != nil {
		return nil, err
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	var feed atomFeed
	if err := dec.Decode(&feed); err != nil {
		return nil, fmt.Errorf("parse feed from %s: %w", rawURL, err)
	}
	return &feed, nil
}

// ├── Atom / OPDS XML ────────────────────────────────────────────────────────

type atomFeed struct {
	Title   string      `xml:"title"`
	Links   []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry"`
}

// nextURL is the feed's rel="next" page, empty when none follows.
func (f *atomFeed) nextURL() string {
	for _, l := range f.Links {
		if l.Rel == "next" {
			return l.Href
		}
	}
	return ""
}

type atomLink struct {
	Rel   string `xml:"rel,attr"`
	Type  string `xml:"type,attr"`
	Href  string `xml:"href,attr"`
	Title string `xml:"title,attr"`
}

type atomEntry struct {
	Title      string         `xml:"title"`
	Authors    []atomAuthor   `xml:"author"`
	Summary    string         `xml:"summary"`
	Content    atomContent    `xml:"content"`
	Links      []atomLink     `xml:"link"`
	Categories []atomCategory `xml:"category"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomContent struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type atomCategory struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

// acquisitionLinks filters to links with the OPDS acquisition rel and a type
// that isn't text/html — a real acquisition points at a downloadable format,
// never a webpage (some catalogs tag plain pages with acquisition rels).
func acquisitionLinks(links []atomLink) []atomLink {
	const prefix = "http://opds-spec.org/acquisition"
	var out []atomLink
	for _, l := range links {
		if strings.HasPrefix(l.Rel, prefix) && l.Type != "text/html" {
			out = append(out, l)
		}
	}
	return out
}

// isNavLink reports whether a link points to another OPDS feed.
func isNavLink(l atomLink) bool {
	return strings.Contains(l.Type, "profile=opds-catalog") ||
		strings.Contains(l.Type, "application/atom+xml")
}

// feedIsAcquisition reports whether the feed holds book entries (at least one
// with an acquisition link) rather than a navigation menu of sub-catalogs.
func feedIsAcquisition(feed *atomFeed) bool {
	for _, e := range feed.Entries {
		if len(acquisitionLinks(e.Links)) > 0 {
			return true
		}
	}
	return false
}

// entryNavPath picks the feed path for one navigation entry: its nav-ish
// link, or its alternate/self link as a fallback (the module's selection,
// on the page of one entry instead of its off-by-title check). The second
// result reports whether any usable link existed at all.
func entryNavPath(e atomEntry, base string) (string, bool) {
	for _, l := range e.Links {
		if l.Href != "" && isNavLink(l) {
			return resolveHrefAgainst(l.Href, base), true
		}
	}
	for _, l := range e.Links {
		if l.Href != "" && (l.Rel == "alternate" || l.Rel == "self" || l.Rel == "") {
			return resolveHrefAgainst(l.Href, base), true
		}
	}
	return "", false
}

// resolveHrefAgainst resolves href against a base URL string; absolute hrefs
// are kept as-is (the module's resolver, used everywhere a path is relative).
func resolveHrefAgainst(href, base string) string {
	ref, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return href
	}
	if ref.IsAbs() {
		return strings.TrimSpace(href)
	}
	b, err := url.Parse(base)
	if err != nil {
		return strings.TrimSpace(href)
	}
	return b.ResolveReference(ref).String()
}

// ├── book rendering ─────────────────────────────────────────────────────────

// book is one catalog entry parsed down to what the tools print.
type book struct {
	Title    string
	Authors  []string
	Genres   []string
	Summary  string            // HTML stripped; truncation happens at render time
	Download map[string]string // format → absolute URL
}

// entryToBook reduces an Atom entry to a book, the module's bookJSON flow:
// authors kept as written, genre labels deduplicated, the summary from
// <summary> or <content> with HTML stripped, and one download URL per format.
func entryToBook(e atomEntry, base string) book {
	var authors []string
	for _, a := range e.Authors {
		if n := strings.TrimSpace(a.Name); n != "" {
			authors = append(authors, n)
		}
	}

	var genres []string
	seen := map[string]bool{}
	for _, c := range e.Categories {
		label := strings.TrimSpace(c.Label)
		if label == "" {
			label = strings.TrimSpace(c.Term)
		}
		if label != "" && !seen[label] {
			seen[label] = true
			genres = append(genres, label)
		}
	}

	summary := strings.TrimSpace(e.Summary)
	if summary == "" {
		summary = strings.TrimSpace(e.Content.Value)
	}

	dl := make(map[string]string)
	for _, l := range acquisitionLinks(e.Links) {
		dl[mimeToFormat(l.Type)] = resolveHrefAgainst(l.Href, base)
	}

	return book{
		Title:    strings.TrimSpace(e.Title),
		Authors:  authors,
		Genres:   genres,
		Summary:  stripHTML(summary),
		Download: dl,
	}
}

// mimeToFormat converts a MIME type to a short format label (the module's
// table), falling back to the readable tail of the MIME itself.
func mimeToFormat(mime string) string {
	switch {
	case strings.Contains(mime, "fb2+zip"), strings.Contains(mime, "fb2.zip"):
		return "fb2.zip"
	case strings.Contains(mime, "fb2"):
		return "fb2"
	case strings.Contains(mime, "epub"):
		return "epub"
	case strings.Contains(mime, "mobipocket"), strings.Contains(mime, "mobi"):
		return "mobi"
	case strings.Contains(mime, "pdf"):
		return "pdf"
	case strings.Contains(mime, "djvu"), strings.Contains(mime, "djv"):
		return "djvu"
	case strings.Contains(mime, "zip"):
		return "zip"
	default:
		mime = strings.TrimPrefix(mime, "application/")
		return strings.TrimPrefix(mime, "x-")
	}
}

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// stripHTML removes tags and entities and normalizes whitespace.
func stripHTML(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(html.UnescapeString(s)), " ")
}

// truncateRunes cuts s to at most max runes, marking a cut with an ellipsis.
func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}
