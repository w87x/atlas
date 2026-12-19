package agent

// Deep-research tests. The rig wires the real web tools (web_search, web_fetch — the exact code
// path research drives in production) to fakes: AnySearch stands in for the search provider,
// because its base URL comes from settings, so nothing inside internal/web is stubbed or
// overridden; an httptest server stands in for the pages themselves. The one fake LLM plays the
// two models research talks to — the query planner and the report writer — and its failures
// test the fallbacks.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
	"atlas/internal/web"
)

// fakeHit is one result row in the fake AnySearch reply.
type fakeHit struct{ Title, URL, Snippet string }

// researchRig is an engine plus fakes, configured per test through the fn fields.
type researchRig struct {
	e    *Engine
	fake *testutil.FakeLLM
	st   *settings.Store

	planFail bool   // the planner model call fails (fallback: the topic itself is searched)
	planJSON string // what the fake planner answers
	report   string // what the fake report writer answers

	pageURL    func(path string) string
	sawPrompt  []string // user messages the report writer received
	phases     []string // run.research event phases emitted
	sources    *tools.Sources
	searchedMu sync.Mutex
	searched   []string       // queries the fake provider received
	pageHits   map[string]int // page paths fetched (by the real web_fetch)
	searchFn   func(q string) []fakeHit
	pageFn     func(path string) (int, string)
}

// researchRunSeq hands every rig's tool call a distinct run id: the search guard dedupes
// near-repeat queries per run, and one test's queries must not get another test's refused.
var researchRunSeq atomic.Int64

func newResearchRig(t *testing.T, plan []string, report string) *researchRig {
	t.Helper()
	h := newHarness(t) // engine + registry with the agent tools (research among them) + fake model
	r := &researchRig{e: h.e, fake: h.fake, st: h.st, pageHits: map[string]int{}, sources: &tools.Sources{}}
	if b, err := json.Marshal(plan); err != nil {
		t.Fatal(err)
	} else {
		r.planJSON = string(b)
	}
	r.report = report

	// the fake model: dispatch on the system prompt, the same way the two calls differ in production
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		sys, user := "", ""
		if ms, ok := req["messages"].([]any); ok {
			if len(ms) > 0 {
				sys, _ = ms[0].(map[string]any)["content"].(string)
			}
			if len(ms) > 1 {
				user, _ = ms[1].(map[string]any)["content"].(string)
			}
		}
		switch {
		case strings.Contains(sys, "web research"): // the planner (research_plan)
			if r.planFail {
				return testutil.Reply{Status: 500}
			}
			return testutil.Reply{Content: r.planJSON}
		case strings.Contains(sys, "research report"): // the writer (research)
			r.searchedMu.Lock()
			r.sawPrompt = append(r.sawPrompt, user)
			r.searchedMu.Unlock()
			return testutil.Reply{Content: r.report}
		}
		return testutil.Reply{Content: "SEARCH"} // anything else: the search guard's judge, off in these tests
	}

	// the fake search provider — the AnySearch wire shape, behind the real web_search tool
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.searchedMu.Lock()
		r.searched = append(r.searched, body.Query)
		fn := r.searchFn
		r.searchedMu.Unlock()
		if fn == nil { // stands in for "the search provider is down"
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		type item struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		}
		var out []item
		for _, h := range fn(body.Query) {
			out = append(out, item{h.Title, h.URL, h.Snippet})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
	}))
	t.Cleanup(searchSrv.Close)

	// the fake page server — behind the real web_fetch (netguard, header, markdown rendering)
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.searchedMu.Lock()
		r.pageHits[req.URL.Path]++
		fn := r.pageFn
		r.searchedMu.Unlock()
		if fn == nil {
			fn = func(path string) (int, string) { // a plain readable page
				return 200, "<html><head><title>" + path + "</title></head><body><p>Content of " + path + ".</p></body></html>"
			}
		}
		status, body := fn(req.URL.Path)
		if status == 200 {
			w.Header().Set("Content-Type", "text/html")
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(pageSrv.Close)
	r.pageURL = func(path string) string { return pageSrv.URL + path }

	// the real web tools, registered against the fakes. AllowPrivate: the fakes live on loopback —
	// the same opt-in production has for a self-hosted provider on a private host. GuardModelOff:
	// the search guard stays rule-based, because the one fake model is busy playing two other parts.
	(&web.Service{Settings: h.st, Fetcher: &web.Fetcher{Settings: h.st}, LLM: h.e.LLM}).RegisterTools(h.e.Tools)
	if err := h.st.Set(context.Background(), settings.KeyWeb, settings.Web{
		SearchOrder:   []string{"anysearch"},
		AnySearchKey:  "test",
		AnySearchURL:  searchSrv.URL,
		AllowPrivate:  true,
		GuardModelOff: true,
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// call runs the research tool the way the runner would.
func (r *researchRig) call(t *testing.T, args string) (string, error) {
	t.Helper()
	tt, ok := r.e.Tools.Get("core_research")
	if !ok {
		t.Fatal("core_research tool not registered")
	}
	env := &tools.Env{
		Agent: AtlasName,
		RunID: researchRunSeq.Add(1),
		Emit: func(kind string, data any) {
			r.searchedMu.Lock()
			r.phases = append(r.phases, kind)
			r.searchedMu.Unlock()
		},
		Sources: r.sources,
	}
	return tt.Run(context.Background(), env, json.RawMessage(args))
}

func (r *researchRig) gotQueries() []string {
	r.searchedMu.Lock()
	defer r.searchedMu.Unlock()
	return append([]string(nil), r.searched...)
}

func (r *researchRig) hits(path string) int {
	r.searchedMu.Lock()
	defer r.searchedMu.Unlock()
	return r.pageHits[path]
}

// TestResearchLoopRunsEndToEnd drives the whole pass: the fake planner's JSON becomes the
// searches, the pages come back through web_fetch, and the report's sources are exactly the
// pages that were read.
func TestResearchLoopRunsEndToEnd(t *testing.T) {
	rig := newResearchRig(t, []string{"widget overview", "widget pricing"}, "Widgets are versatile [1] and priced fairly [2].")
	rig.searchFn = func(q string) []fakeHit {
		switch q {
		case "widget overview":
			return []fakeHit{{Title: "Overview", URL: rig.pageURL("/a")}, {Title: "Guide", URL: rig.pageURL("/b")}}
		case "widget pricing":
			return []fakeHit{{Title: "Pricing", URL: rig.pageURL("/c")}}
		}
		return nil
	}
	out, err := rig.call(t, `{"topic":"widgets","depth":3}`)
	if err != nil {
		t.Fatal(err)
	}

	// the planner JSON was parsed into the subqueries actually searched (order-insensitive:
	// the subqueries fan out in parallel, so arrival order is whatever the race produced)
	if q := rig.gotQueries(); len(q) != 2 ||
		!slices.Contains(q, "widget overview") || !slices.Contains(q, "widget pricing") {
		t.Fatalf("searched %v, want the planned subqueries", q)
	}
	// three distinct pages, each fetched exactly once
	for _, p := range []string{"/a", "/b", "/c"} {
		if n := rig.hits(p); n != 1 {
			t.Fatalf("page %s fetched %d times, want 1", p, n)
		}
	}
	// the report the caller relays: body, citations, sources (round-robin order: /a, /c, /b —
	// the first hit of every query before any query's second), footer
	for _, want := range []string{"Widgets are versatile [1]", "Sources:", "[1] /a", "[2] /c", "[3] /b", "research pass:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("result missing %q:\n%s", want, out)
		}
	}
	// the writer saw numbered sources matching the fetched pages, and nothing invented
	if len(rig.sawPrompt) != 1 {
		t.Fatalf("report writer called %d times, want 1", len(rig.sawPrompt))
	}
	for _, want := range []string{"SOURCE 1", "SOURCE 3", "/a", "/c", "Content of /a"} {
		if !strings.Contains(rig.sawPrompt[0], want) {
			t.Fatalf("synthesis prompt missing %q", want)
		}
	}
	// the run's seen-sources record the pages even if a report were later cut
	if !rig.sources.HasURL(rig.pageURL("/a")) || !rig.sources.HasURL(rig.pageURL("/c")) {
		t.Fatal("fetched pages not recorded in env.Sources")
	}
	// progress went out as events, not chat interims (a tool Run has no RunSpec to post with)
	rig.searchedMu.Lock()
	kinds := strings.Join(rig.phases, ",")
	rig.searchedMu.Unlock()
	if !strings.Contains(kinds, "run.research") {
		t.Fatalf("no run.research events emitted: %v", rig.phases)
	}
}

// TestResearchDedupesAndCapsDepth: one URL returned by two queries is fetched once, and depth
// stops the crawl — candidates beyond the cap are never fetched at all.
func TestResearchDedupesAndCapsDepth(t *testing.T) {
	rig := newResearchRig(t, []string{"q one", "q two"}, "Two pages are enough [1] [2].")
	rig.searchFn = func(q string) []fakeHit {
		switch q {
		case "q one":
			return []fakeHit{{Title: "One", URL: rig.pageURL("/u1")}, {Title: "Two", URL: rig.pageURL("/u2")}}
		case "q two":
			return []fakeHit{{Title: "Two again", URL: rig.pageURL("/u2")}, {Title: "Three", URL: rig.pageURL("/u3")}}
		}
		return nil
	}
	out, err := rig.call(t, `{"topic":"thing","depth":2}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := rig.hits("/u2"); n != 1 { // the duplicate was deduplicated, not re-fetched
		t.Fatalf("/u2 fetched %d times, want 1", n)
	}
	if n := rig.hits("/u3"); n != 0 { // depth 2: the third candidate was never fetched
		t.Fatalf("/u3 fetched %d times, want 0", n)
	}
	if strings.Count(out, "— "+rig.pageURL("")) != 2 { // exactly two numbered sources
		t.Fatalf("expected exactly 2 sources, got:\n%s", out)
	}
	if strings.Contains(out, "/u3") {
		t.Fatalf("unfetched page leaked into the result:\n%s", out)
	}
}

// TestResearchSkipsDeadPages: an unreachable page and an error-status page are skipped and
// reported, never cited, and the pass still produces its report from what it could read.
func TestResearchSkipsDeadPages(t *testing.T) {
	rig := newResearchRig(t, []string{"one query"}, "What survived [1].")
	refused := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	refusedURL := refused.URL + "/refused"
	refused.Close() // now unreachable: connection refused, the other dead-page shape
	rig.searchFn = func(string) []fakeHit {
		return []fakeHit{
			{Title: "Good one", URL: rig.pageURL("/good1")},
			{Title: "Dead", URL: refusedURL},
			{Title: "Error", URL: rig.pageURL("/broken")},
			{Title: "Good two", URL: rig.pageURL("/good2")},
		}
	}
	rig.pageFn = func(path string) (int, string) {
		if path == "/broken" {
			return 500, "server error"
		}
		return 200, "<html><head><title>" + path + "</title></head><body><p>Content of " + path + ".</p></body></html>"
	}
	out, err := rig.call(t, `{"topic":"thing","depth":4}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Not read (skipped):") || !strings.Contains(out, "/broken") || !strings.Contains(out, "/refused") {
		t.Fatalf("failed pages must be named in the result:\n%s", out)
	}
	if strings.Contains(out, "[3]") { // only two sources exist; nothing may cite the dead ones
		t.Fatalf("a dead page made it into the citations:\n%s", out)
	}
	for _, p := range []string{"/good1", "/good2"} {
		if n := rig.hits(p); n != 1 {
			t.Fatalf("page %s fetched %d times, want 1", p, n)
		}
	}
	if !strings.Contains(out, "2 page(s) skipped") {
		t.Fatalf("footer should count the skipped pages:\n%s", out)
	}
}

// TestResearchFoundNothing: the searches answered but every page was unreadable — an honest
// empty result naming what failed, not an error and not a fabricated report.
func TestResearchFoundNothing(t *testing.T) {
	rig := newResearchRig(t, []string{"unlucky query"}, "should never be written")
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL + "/gone"
	dead.Close() // now unreachable
	rig.searchFn = func(string) []fakeHit { return []fakeHit{{Title: "Dead", URL: deadURL}} }
	out, err := rig.call(t, `{"topic":"nothing"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "found nothing usable") || !strings.Contains(out, deadURL) || strings.Contains(out, "Sources:") {
		t.Fatalf("want an honest empty result naming the failed page, got:\n%s", out)
	}
	if len(rig.sawPrompt) != 0 {
		t.Fatal("no report should have been synthesised")
	}
}

// TestResearchSearchDown: every provider failed — a clear error naming the cause, so the model
// can relay it instead of guessing.
func TestResearchSearchDown(t *testing.T) {
	rig := newResearchRig(t, []string{"widgets"}, "never reached")
	rig.searchFn = nil // the fake provider answers 500
	_, err := rig.call(t, `{"topic":"widgets"}`)
	if err == nil || !strings.Contains(err.Error(), "could not search") {
		t.Fatalf("want a clear search-down error, got %v", err)
	}
}

// TestResearchPlanFallsBackToTopic: a broken planner model degrades the pass to one search with
// the topic itself, rather than failing the whole tool.
func TestResearchPlanFallsBackToTopic(t *testing.T) {
	rig := newResearchRig(t, []string{"never used"}, "Fine [1].")
	rig.planFail = true
	rig.searchFn = func(string) []fakeHit { return []fakeHit{{Title: "Hit", URL: rig.pageURL("/a")}} }
	if _, err := rig.call(t, `{"topic":"the topic itself"}`); err != nil {
		t.Fatal(err)
	}
	if q := rig.gotQueries(); len(q) != 1 || q[0] != "the topic itself" {
		t.Fatalf("fallback query should be the topic, searched %v", q)
	}
}

// ── the pure pieces ──────────────────────────────────────────────────────────

// TestParseSearchListing: the numbered result rows of a web_search reply parse back into hits,
// and the noise around them (guard notes, the bookmark section) does not.
func TestParseSearchListing(t *testing.T) {
	out := `Note: private details were left out of the search (an email address).
From your bookmarks (saved links and descriptions; pages have not been checked in this call):
1. Saved thing — https://bookmark.example/x
   a saved description, not a snippet
Results (via ddg): search snippets only; linked pages have not been opened.
1. First
   https://a.example/1
   Snippet: one
2. Second
   https://b.example/2?x=1
   Snippet: `
	hits := parseSearchListing(out)
	if len(hits) != 2 {
		t.Fatalf("want 2 hits, got %d: %+v", len(hits), hits)
	}
	if hits[0].title != "First" || hits[0].url != "https://a.example/1" || hits[1].url != "https://b.example/2?x=1" {
		t.Fatalf("bad parse: %+v", hits)
	}
}

// TestParseFetchHeaderAndBody: web_fetch's provenance header (final URL, title, status) splits
// off the page body, keeping the truncation marker that tells the model the page was cut.
func TestParseFetchHeaderAndBody(t *testing.T) {
	out := "URL: https://final.example/x\nFetched at: 2026-12-05T12:00:00Z\nStatus: 200\nTitle: The Title\n\nbody text\n…[10 more chars; continue with offset=3500]"
	u, title, status := parseFetchHeader(out)
	if u != "https://final.example/x" || title != "The Title" || status != 200 {
		t.Fatalf("bad header parse: %q %q %d", u, title, status)
	}
	if body := fetchBody(out); body != "body text\n…[10 more chars; continue with offset=3500]" {
		t.Fatalf("bad body split: %q", body)
	}
}

// TestResearchCandidates: round-robin across queries, then URL dedupe — the first hit of every
// query is read before any query's second hit, and a URL seen twice is fetched once.
func TestResearchCandidates(t *testing.T) {
	a := researchHit{"A", "https://x/a"}
	b := researchHit{"B", "https://x/b"}
	c := researchHit{"C", "https://x/c"}
	got := researchCandidates([][]researchHit{{a, b}, {a, c}})
	if len(got) != 3 || got[0].url != a.url || got[1].url != b.url || got[2].url != c.url {
		t.Fatalf("bad order: %+v", got)
	}
	if got := researchCandidates(nil); len(got) != 0 {
		t.Fatalf("no queries must give no candidates, got %+v", got)
	}
}

// TestResearchURLKey: fragments fold (never sent to the server), everything non-http(s) is not a
// fetchable candidate.
func TestResearchURLKey(t *testing.T) {
	if researchURLKey("https://x.example/a#frag") != "https://x.example/a" {
		t.Fatal("fragment should be dropped")
	}
	if researchURLKey("https://x.example/a#frag") != researchURLKey("https://x.example/a") {
		t.Fatal("fragment variants must be one page")
	}
	for _, bad := range []string{"javascript:alert(1)", "ftp://x.example/a", "not a url", ""} {
		if k := researchURLKey(bad); k != "" {
			t.Fatalf("%q should be rejected, got %q", bad, k)
		}
	}
}
