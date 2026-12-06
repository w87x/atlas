package opds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// ── canned OPDS feeds ───────────────────────────────────────────────────────

// defaultRootXML is a Calibre-like root: navigation entries plus an
// OpenSearch rel="search" link whose template is root-relative.
const defaultRootXML = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Test Library</title>
  <id>urn:uuid:root</id>
  <updated>2026-01-01T00:00:00Z</updated>
  <link rel="self" href="/opds" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>
  <link rel="search" href="/opds/osd" type="application/opensearchdescription+xml"/>
  <entry>
    <title>By Author</title>
    <link rel="subsection" type="application/atom+xml;profile=opds-catalog;kind=navigation" href="/opds/sections/authors"/>
  </entry>
  <entry>
    <title>By Title</title>
    <link rel="subsection" type="application/atom+xml;profile=opds-catalog;kind=navigation" href="/opds/titles"/>
  </entry>
  <entry>
    <title>Fantasy shelf</title>
    <link rel="subsection" type="application/atom+xml;profile=opds-catalog;kind=acquisition" href="/opds/sections/fantasy"/>
  </entry>
</feed>`

const osdXML = `<?xml version="1.0"?>
<OpenSearchDescription xmlns="http://a9.com/-/spec/opensearch/1.1/">
  <Url type="text/html" template="/search?q={searchTerms}"/>
  <Url type="application/atom+xml" template="/opds/search?query={searchTerms}"/>
</OpenSearchDescription>`

// duneXML is one acquisition entry: authors, a genre label, an HTML summary
// and format links — plus a text/html alternate that must NOT count as a
// download (the module's acquisition filter).
const duneXML = `
  <entry>
    <title>Dune</title>
    <author><name>Frank Herbert</name></author>
    <category term="sf" label="Science Fiction"/>
    <summary>&lt;p&gt;Spice &amp; sand.&lt;/p&gt;</summary>
    <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/opds/download/epub/1"/>
    <link rel="alternate" type="text/html" href="/book/1"/>
  </entry>`

const duneMessiahXML = `
  <entry>
    <title>Dune Messiah</title>
    <author><name>Frank Herbert</name></author>
    <category term="sf" label="Science Fiction"/>
    <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/opds/download/epub/2"/>
  </entry>`

const searchFeedPage1 = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Search: dune</title>
  <link rel="self" href="/opds/search?query=dune" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
  <link rel="next" href="/opds/search?query=dune&amp;p=2" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
` + duneXML + `</feed>`

const searchFeedPage2 = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Search: dune</title>
  <link rel="self" href="/opds/search?query=dune&amp;p=2" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
` + duneMessiahXML + `</feed>`

const emptySearchFeed = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Search results</title>
</feed>`

// fantasyFeed is a book shelf whose More line comes from rel="next".
const fantasyFeed = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Fantasy shelf</title>
  <link rel="next" href="/opds/sections/fantasy?p=2" type="application/atom+xml;profile=opds-catalog;kind=acquisition"/>
` + duneXML + duneMessiahXML + `</feed>`

// authorsNavFeed lists authors; each entry points at a book detail feed
// (Calibre's kind=acquisition navigation links).
const authorsNavFeed = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Authors</title>
  <link rel="self" href="/opds/sections/authors" type="application/atom+xml;profile=opds-catalog;kind=navigation"/>
  <entry>
    <title>Frank Herbert (3 books)</title>
    <link rel="subsection" type="application/atom+xml;profile=opds-catalog;kind=acquisition" href="/opds/detail/42"/>
  </entry>
</feed>`

// detailXML renders one book with every format and a very long description.
func detailXML(summary string) string {
	return `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Dune</title>
  <entry>
    <title>Dune</title>
    <author><name>Frank Herbert</name></author>
    <category term="sf" label="Science Fiction"/>
    <summary>` + summary + `</summary>
    <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/opds/download/epub/1"/>
    <link rel="http://opds-spec.org/acquisition" type="application/x-mobipocket-ebook" href="/opds/download/mobi/1"/>
    <link rel="http://opds-spec.org/acquisition" type="application/fb2+zip" href="/opds/download/fb2/1"/>
  </entry>
</feed>`
}

// ── fixture ──────────────────────────────────────────────────────────────────

// catalogFixture is a canned OPDS server plus the full stack behind it: the
// settings store (catalog configured), the service and the registry.
type catalogFixture struct {
	t   *testing.T
	srv *httptest.Server
	st  *settings.Store
	reg *tools.Registry

	mu          sync.Mutex
	rootHits    int
	searchQuery string
	rootXMLFn   func() string
	searchReply func(q url.Values) string
	authUser    string
	authPass    string
	call        func(tool string, args any) (string, error)
}

func newFixture(t *testing.T, amend func(*settings.Opds)) *catalogFixture {
	t.Helper()
	c := &catalogFixture{
		t:         t,
		rootXMLFn: func() string { return defaultRootXML },
		searchReply: func(q url.Values) string {
			if q.Get("query") == "dune" {
				if q.Get("p") == "" {
					return searchFeedPage1
				}
				return searchFeedPage2
			}
			return emptySearchFeed
		},
	}
	c.srv = httptest.NewServer(http.HandlerFunc(c.handle))
	t.Cleanup(c.srv.Close)

	d := testutil.DB(t)
	c.st = settings.New(d.Pool)
	cfg := settings.Opds{URL: c.srv.URL + "/opds", AllowPrivate: true, TimeoutSeconds: 5}
	if amend != nil {
		amend(&cfg)
	}
	if err := c.st.Set(context.Background(), settings.KeyOpds, cfg); err != nil {
		t.Fatal(err)
	}
	svc := New(c.st)
	c.reg = tools.NewRegistry(d.Pool)
	RegisterTools(c.reg, svc)
	c.call = func(tool string, args any) (string, error) {
		t.Helper()
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		tl, ok := c.reg.Get(tool)
		if !ok {
			t.Fatalf("tool %q was not registered", tool)
		}
		return tl.Run(context.Background(), &tools.Env{Agent: "t"}, b)
	}
	return c
}

func (c *catalogFixture) must(tool string, args any) string {
	c.t.Helper()
	out, err := c.call(tool, args)
	if err != nil {
		c.t.Fatalf("%s: %v", tool, err)
	}
	return out
}

// handle routes the canned paths; with auth configured, every request must
// carry the matching basic-auth header.
func (c *catalogFixture) handle(w http.ResponseWriter, r *http.Request) {
	if c.authUser != "" || c.authPass != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != c.authUser || p != c.authPass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	switch r.URL.Path {
	case "/opds":
		c.mu.Lock()
		c.rootHits++
		c.mu.Unlock()
		fmt.Fprint(w, c.rootXMLFn())
	case "/opds/osd":
		fmt.Fprint(w, osdXML)
	case "/opds/search":
		c.mu.Lock()
		c.searchQuery = r.URL.Query().Get("query")
		c.mu.Unlock()
		fmt.Fprint(w, c.searchReply(r.URL.Query()))
	case "/opds/sections/fantasy":
		fmt.Fprint(w, fantasyFeed)
	case "/opds/sections/authors":
		fmt.Fprint(w, authorsNavFeed)
	case "/opds/detail/42":
		fmt.Fprint(w, detailXML(strings.Repeat("Blend ", 400)))
	default:
		http.NotFound(w, nil)
	}
}

func (c *catalogFixture) roots() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rootHits
}

func (c *catalogFixture) lastSearchQuery() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.searchQuery
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestRegisterToolsFlags(t *testing.T) {
	d := testutil.DB(t)
	svc := New(settings.New(d.Pool))
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)

	for _, name := range []string{"opds_search", "opds_list_shelves", "opds_browse", "opds_get_book"} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("tool %s is not registered", name)
			continue
		}
		if tool.Category != "opds" {
			t.Errorf("%s: category = %q, want opds", name, tool.Category)
		}
		if tool.Risk != tools.RiskRead {
			t.Errorf("%s: risk = %v, want RiskRead", name, tool.Risk)
		}
		if !tool.Untrusted {
			t.Errorf("%s: output is remote catalog text — it must be Untrusted", name)
		}
		if tool.Params == nil {
			t.Errorf("%s: params schema missing", name)
		}
	}
}

func TestShelvesListsSectionsAndCachesRoot(t *testing.T) {
	f := newFixture(t, nil)

	out := f.must("opds_list_shelves", nil)
	if !strings.Contains(out, "Test Library — shelves and sections:") {
		t.Errorf("output missing the catalog header:\n%s", out)
	}
	for _, want := range []string{
		"• By Author — " + f.srv.URL + "/opds/sections/authors",
		"• Fantasy shelf — " + f.srv.URL + "/opds/sections/fantasy",
		"Browse one with opds_browse",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	// The second listing is served from the cached root feed.
	if out2 := f.must("opds_list_shelves", nil); out2 != out {
		t.Errorf("second listing differs:\n%s", out2)
	}
	if n := f.roots(); n != 1 {
		t.Errorf("root fetched %d times, want 1 (cached)", n)
	}

	// A settings change invalidates the cache (the fingerprint covers URL
	// and credentials).
	cfg := settings.Opds{URL: f.srv.URL + "/opds", Username: "u", AllowPrivate: true}
	if err := f.st.Set(context.Background(), settings.KeyOpds, cfg); err != nil {
		t.Fatal(err)
	}
	f.must("opds_list_shelves", nil)
	if n := f.roots(); n != 2 {
		t.Errorf("root fetched %d times after a settings change, want 2", n)
	}
}

func TestSearchFindsBooksAndFollowsPagination(t *testing.T) {
	f := newFixture(t, nil)

	out := f.must("opds_search", map[string]any{"query": "dune"})
	if !strings.Contains(out, `OPDS search "dune" — 2 books:`) {
		t.Errorf("header missing or miscounted:\n%s", out)
	}
	for _, want := range []string{
		"• Dune — Frank Herbert\n  Genres: Science Fiction\n",
		"  Download: epub " + f.srv.URL + "/opds/download/epub/1\n",
		"  Spice & sand.\n",
		"• Dune Messiah — Frank Herbert",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The text/html alternate must not appear as a download format.
	if strings.Contains(out, "/book/1") {
		t.Errorf("text/html alternate leaked into the download links:\n%s", out)
	}
	if q := f.lastSearchQuery(); q != "dune" {
		t.Errorf("server saw query %q, want dune", q)
	}
}

func TestSearchEscapesQueryAndRespectsLimit(t *testing.T) {
	f := newFixture(t, nil)

	// A query with URL metacharacters must arrive exactly once, decoded.
	f.must("opds_search", map[string]any{"query": "a&b c"})
	if q := f.lastSearchQuery(); q != "a&b c" {
		t.Errorf("server saw query %q, want %q", q, "a&b c")
	}

	out := f.must("opds_search", map[string]any{"query": "dune", "limit": 1})
	if !strings.Contains(out, `OPDS search "dune" — 1 books:`) {
		t.Errorf("limit not applied:\n%s", out)
	}
	if strings.Contains(out, "Dune Messiah") {
		t.Errorf("limit 1 returned page-2 entries:\n%s", out)
	}
}

func TestSearchNoResultsAndRequiredQuery(t *testing.T) {
	f := newFixture(t, nil)
	if out := f.must("opds_search", map[string]any{"query": "nothing"}); out != `No books found for "nothing".` {
		t.Errorf("no-results line = %q", out)
	}
	if _, err := f.call("opds_search", map[string]any{"query": " "}); err == nil || !strings.Contains(err.Error(), "query is required") {
		t.Errorf("blank query err = %v, want the required-query error", err)
	}
}

func TestSearchWithoutSearchEndpoint(t *testing.T) {
	f := newFixture(t, nil)
	f.rootXMLFn = func() string {
		return `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>No Search Catalog</title>
  <entry>
    <title>Only shelf</title>
    <link rel="subsection" type="application/atom+xml;profile=opds-catalog;kind=navigation" href="/opds/sections/authors"/>
  </entry>
</feed>`
	}
	_, err := f.call("opds_search", map[string]any{"query": "dune"})
	if err == nil || !strings.Contains(err.Error(), "does not advertise a search endpoint") {
		t.Errorf("err = %v, want the no-search-endpoint guidance", err)
	}
	// Browsing still works there.
	if out := f.must("opds_list_shelves", nil); !strings.Contains(out, "No Search Catalog") {
		t.Errorf("shelves should still work without search:\n%s", out)
	}
}

func TestSearchAbsoluteAtomTemplate(t *testing.T) {
	f := newFixture(t, nil)
	f.rootXMLFn = func() string {
		return `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Abs Catalog</title>
  <link rel="search" href="` + f.srv.URL + `/opds/search?query={searchTerms}" type="application/atom+xml"/>
</feed>`
	}
	out := f.must("opds_search", map[string]any{"query": "dune"})
	if !strings.Contains(out, "• Dune — Frank Herbert") {
		t.Errorf("absolute atom template did not resolve:\n%s", out)
	}
	if q := f.lastSearchQuery(); q != "dune" {
		t.Errorf("server saw query %q, want dune", q)
	}
}

func TestBrowseRootSectionsAndNavFeed(t *testing.T) {
	f := newFixture(t, nil)

	// Empty path = the catalog root.
	out := f.must("opds_browse", nil)
	if !strings.Contains(out, "Test Library — 3 sections:") || !strings.Contains(out, "• By Author — ") {
		t.Errorf("root browse:\n%s", out)
	}

	// A navigation feed: sections with resolvable paths.
	out = f.must("opds_browse", map[string]any{"path": "/opds/sections/authors"})
	if !strings.Contains(out, "Authors — 1 sections:") {
		t.Errorf("nav feed header:\n%s", out)
	}
	if !strings.Contains(out, "• Frank Herbert (3 books) — "+f.srv.URL+"/opds/detail/42") {
		t.Errorf("nav entry missing its detail path:\n%s", out)
	}
}

func TestBrowseAcquisitionFeedWithMore(t *testing.T) {
	f := newFixture(t, nil)
	out := f.must("opds_browse", map[string]any{"path": "/opds/sections/fantasy"})
	if !strings.Contains(out, "Fantasy shelf — 2 books:") {
		t.Errorf("acquisition header:\n%s", out)
	}
	if !strings.Contains(out, "• Dune — Frank Herbert") || !strings.Contains(out, "• Dune Messiah — Frank Herbert") {
		t.Errorf("books missing from the shelf listing:\n%s", out)
	}
	if !strings.Contains(out, "More: "+f.srv.URL+"/opds/sections/fantasy?p=2") {
		t.Errorf("rel=next not surfaced as a More line:\n%s", out)
	}
}

func TestBookDetailFull(t *testing.T) {
	f := newFixture(t, nil)
	out := f.must("opds_get_book", map[string]any{"book": "/opds/detail/42"})

	summary := truncateRunes(stripHTML(strings.Repeat("Blend ", 400)), detailSummaryRunes)
	if !strings.Contains(out, summary) {
		t.Errorf("full description missing or not cut at %d runes:\n%s", detailSummaryRunes, out)
	}
	if strings.Contains(out, strings.Repeat("Blend ", 400)) {
		t.Errorf("description was not truncated:\n%.200s…", out)
	}
	for _, want := range []string{
		"• Dune — Frank Herbert\n  Genres: Science Fiction\n",
		"epub " + f.srv.URL + "/opds/download/epub/1",
		"mobi " + f.srv.URL + "/opds/download/mobi/1",
		"fb2.zip " + f.srv.URL + "/opds/download/fb2/1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestBookOnSectionErrorsWithGuidance(t *testing.T) {
	f := newFixture(t, nil)
	_, err := f.call("opds_get_book", map[string]any{"book": "/opds/sections/authors"})
	if err == nil || !strings.Contains(err.Error(), "is a section") || !strings.Contains(err.Error(), "opds_browse") {
		t.Errorf("err = %v, want the browse-this-section guidance", err)
	}
	_, err = f.call("opds_get_book", map[string]any{"book": " "})
	if err == nil || !strings.Contains(err.Error(), "detail path or URL") {
		t.Errorf("blank err = %v, want the required-argument error", err)
	}
	_, err = f.call("opds_get_book", map[string]any{"book": "/opds/missing"})
	if err == nil || !strings.Contains(err.Error(), "book feed failed") {
		t.Errorf("404 err = %v, want the fetch failure", err)
	}
}

func TestBasicAuth(t *testing.T) {
	f := newFixture(t, func(c *settings.Opds) { c.Username, c.Password = "u", "p" })
	f.authUser, f.authPass = "u", "p"

	if out := f.must("opds_list_shelves", nil); !strings.Contains(out, "Test Library") {
		t.Errorf("authenticated shelves failed:\n%s", out)
	}

	// Wrong credentials after a settings change; the fixture answers 401.
	if err := f.st.Set(context.Background(), settings.KeyOpds, settings.Opds{
		URL: f.srv.URL + "/opds", Username: "u", Password: "wrong", AllowPrivate: true,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := f.call("opds_list_shelves", nil)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("bad credentials err = %v, want an HTTP 401 report", err)
	}
}

func TestNotConfigured(t *testing.T) {
	d := testutil.DB(t)
	svc := New(settings.New(d.Pool))
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)
	b, _ := json.Marshal(nil)
	for _, name := range []string{"opds_search", "opds_list_shelves", "opds_browse", "opds_get_book"} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		_, err := tool.Run(context.Background(), &tools.Env{Agent: "t"}, b)
		if err == nil || !strings.Contains(err.Error(), "no OPDS catalog configured") {
			t.Errorf("%s err = %v, want the not-configured error", name, err)
		}
	}
}

func TestConcurrentToolCalls(t *testing.T) {
	f := newFixture(t, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				if _, err := f.call("opds_list_shelves", nil); err != nil {
					t.Error(err)
				}
			case 1:
				if _, err := f.call("opds_search", map[string]any{"query": "dune"}); err != nil {
					t.Error(err)
				}
			case 2:
				if _, err := f.call("opds_browse", map[string]any{"path": "/opds/sections/fantasy"}); err != nil {
					t.Error(err)
				}
			case 3:
				if _, err := f.call("opds_get_book", map[string]any{"book": "/opds/detail/42"}); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
}
