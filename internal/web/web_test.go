package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

const page = `<!doctype html><html><head><title>Shop &amp; News</title><style>.x{}</style><script>alert(1)</script></head>
<body><nav>MENU HOME ABOUT</nav><main><h1>Latest</h1>
<div class="item"><a href="/a/1">First article</a><p>Desc one</p></div>
<div class="item"><a href="/a/2">Second article</a><p>Desc two</p></div>
<ul><li>alpha</li><li>beta</li></ul>
<table><tr><th>Item</th><th>Price</th></tr><tr><td>Milk</td><td>1.20</td></tr></table>
<pre>code  here</pre></main><footer>FOOTER JUNK</footer></body></html>`

func TestMarkdownAndCompact(t *testing.T) {
	doc, err := Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://shop.example/news/")
	md := Markdown(doc, base, true)
	for _, want := range []string{"# Latest", "[First article](https://shop.example/a/1)", "- alpha", "| Milk | 1.20 |", "```\ncode  here\n```"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q in:\n%s", want, md)
		}
	}
	for _, bad := range []string{"MENU", "FOOTER", "alert(1)"} {
		if strings.Contains(md, bad) {
			t.Errorf("markdown should not contain %q", bad)
		}
	}
	if Title(doc) != "Shop & News" {
		t.Errorf("title = %q", Title(doc))
	}
	c := Compact(doc, base)
	if strings.Contains(c, "alert") || strings.Contains(c, "<style") || !strings.Contains(c, `href="https://shop.example/a/1"`) {
		t.Errorf("compact wrong: %s", c)
	}
	if len(c) > len(page) {
		t.Errorf("compact should be smaller than source")
	}
	j := DOMJSON(BuildDOM(doc, DOMOptions{Base: base}))
	var n DOMNode
	if err := json.Unmarshal([]byte(j), &n); err != nil || n.Tag != "html" {
		t.Fatalf("dom json: %v %s", err, j[:80])
	}
	chunks := Chunk(strings.Repeat("<p>hello world</p>", 500), 1000)
	if len(chunks) < 8 || strings.Join(chunks, "") == "" {
		t.Fatalf("chunking: %d", len(chunks))
	}
	for _, ch := range chunks {
		if len(ch) > 1000 {
			t.Fatalf("chunk too big: %d", len(ch))
		}
	}
}

func TestYandexXML(t *testing.T) {
	raw := `<yandexsearch><response><results><grouping><group><doc><url>https://a.example</url><title>A <hlword>hit</hlword></title><headline>head</headline></doc></group>
	<group><doc><url>https://b.example</url><title>B</title><passages><passage>pass <hlword>x</hlword></passage></passages></doc></group></grouping></results></response></yandexsearch>`
	res, err := parseYandexXML([]byte(raw), 5)
	if err != nil || len(res) != 2 || res[0].Title != "A hit" || res[1].Snippet != "pass x" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestExtractPipeline(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		user := ms[len(ms)-1].(map[string]any)["content"].(string)
		if !strings.Contains(user, "https://shop.example/a/1") {
			return testutil.Reply{Content: `{"data": []}`}
		}
		return testutil.Reply{Content: `{"data":[{"title":"First article","link":"https://shop.example/a/1"},{"title":"Second article","link":"https://shop.example/a/2"}]}`}
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, strings.ReplaceAll(page, "/a/", "https://shop.example/a/"))
	}))
	defer site.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true}
	p, err := f.Fetch(context.Background(), site.URL, "http", "", 0)
	if err != nil || p.Status != 200 {
		t.Fatalf("fetch: %v %+v", err, p)
	}
	res, err := (&Extractor{LLM: r}).Extract(context.Background(), p, "all articles with title and link", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), "Second article") {
		t.Fatalf("extract result: %s", b)
	}

	// SSRF guard blocks private targets by default
	f2 := &Fetcher{Settings: st}
	if _, err := f2.Fetch(context.Background(), site.URL, "http", "", 0); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("expected SSRF block, got %v", err)
	}
	_ = settings.KeyWeb
}

func TestNonUTF8PagesAreDecoded(t *testing.T) {
	// "Привет, мир" in windows-1251
	body := []byte{0xCF, 0xF0, 0xE8, 0xE2, 0xE5, 0xF2, 0x2C, 0x20, 0xEC, 0xE8, 0xF0}
	if got := decodeBody(body, "text/html; charset=windows-1251"); got != "Привет, мир" {
		t.Fatalf("declared charset: %q", got)
	}
	meta := append([]byte(`<html><head><meta charset="windows-1251"></head><body>`), append(body, []byte(`</body></html>`)...)...)
	if got := decodeBody(meta, "text/html"); !strings.Contains(got, "Привет, мир") {
		t.Fatalf("meta charset: %q", got)
	}
	if got := decodeBody([]byte("plain ascii — ok"), "text/html; charset=utf-8"); got != "plain ascii — ok" {
		t.Fatalf("utf-8 must pass through: %q", got)
	}
}

// A hard-blocked page (bare 403, no challenge text — the Akamai shape) must fall through the solver/browser
// to its latest wayback snapshot, and future fetches must still try the live site.
func TestFetchFallsBackToArchiveAndLearnsIt(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	var live, archived atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		live.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		archived.Add(1)
		if !strings.HasPrefix(r.URL.Path, "/web/latest/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>the page as the archive remembers it</body></html>")
	}))
	defer archive.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: archive.URL}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Via != "archive" || !strings.Contains(p.Body, "archive remembers it") {
		t.Fatalf("expected the wayback copy, got via=%s body=%q", p.Via, p.Body)
	}
	if live.Load() != 1 || archived.Load() != 1 {
		t.Fatalf("first fetch: live=%d archived=%d, want 1/1", live.Load(), archived.Load())
	}

	// A historical result must not make the entire host skip live requests.
	p2, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p2.Via != "archive" || p2.Learned {
		t.Fatalf("second fetch: %+v %v", p2, err)
	}
	if live.Load() != 2 || archived.Load() != 2 {
		t.Fatalf("live=%d archive=%d; live must be retried", live.Load(), archived.Load())
	}
}

// When the archive has no snapshot either, the fetch returns the live page's own 403 — the caller must
// see the truth (site missing/blocked), not an invented error.
func TestArchiveMissReturnsTheLivePage(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // no snapshot for this page
	}))
	defer archive.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: archive.URL}

	p, err := f.Fetch(context.Background(), site.URL+"/gone", "auto", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Via != "http" || p.Status != http.StatusForbidden {
		t.Fatalf("expected the live 403, got via=%s status=%d", p.Via, p.Status)
	}
}

func TestFetchRefusesLocalTargetsInEveryMode(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "secret") }))
	defer site.Close()
	f := &Fetcher{Settings: settings.New(testutil.DB(t).Pool)}
	for _, mode := range []string{"http", "auto", "browser"} { // browser mode used to skip the guard entirely
		if _, err := f.Fetch(context.Background(), site.URL, mode, "", 0); err == nil || !strings.Contains(err.Error(), "private") {
			t.Fatalf("mode %s must refuse a loopback target: %v", mode, err)
		}
	}
	if _, err := f.Fetch(context.Background(), "http://169.254.169.254/latest/meta-data/", "http", "", 0); err == nil {
		t.Fatal("cloud metadata address must be refused")
	}
}

// web_search must check bookmarks first: a saved link answering the query is worth surfacing even when the
// live search fails outright, and must never be lost silently when it succeeds either.
func TestWebSearchChecksBookmarksFirst(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	s := &Service{Settings: st}
	reg := tools.NewRegistry(testutil.DB(t).Pool)
	s.RegisterTools(reg)
	tool, ok := reg.Get("web_search")
	if !ok {
		t.Fatal("web_search not registered")
	}
	args, _ := json.Marshal(map[string]any{"query": "price comparison tool"})

	// a context that is already done makes every provider's HTTP call fail immediately — no real network,
	// deterministic "live search failed" without needing to mock provider endpoints.
	dead, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("bookmark hit survives a failed live search", func(t *testing.T) {
		s.Bookmarks = func(ctx context.Context, query string, limit int) []BookmarkHit {
			return []BookmarkHit{{Title: "PriceComparo", URL: "https://pricecomparo.example", Description: "compares prices across shops"}}
		}
		out, err := tool.Run(dead, &tools.Env{Agent: "t"}, args)
		if err != nil {
			t.Fatalf("a bookmark hit must be returned even when the live search fails: %v", err)
		}
		if !strings.Contains(out, "From your bookmarks") || !strings.Contains(out, "PriceComparo") || !strings.Contains(out, "pricecomparo.example") {
			t.Fatalf("expected the bookmark surfaced: %q", out)
		}
	})

	t.Run("no bookmark match: a failed live search is still a real error", func(t *testing.T) {
		s.Bookmarks = func(ctx context.Context, query string, limit int) []BookmarkHit { return nil }
		_, err := tool.Run(dead, &tools.Env{Agent: "t"}, args)
		if err == nil {
			t.Fatal("expected an error: nothing to fall back to and the live search failed")
		}
	})

	t.Run("Bookmarks unwired (nil): no panic, live search error still surfaces", func(t *testing.T) {
		s.Bookmarks = nil
		_, err := tool.Run(dead, &tools.Env{Agent: "t"}, args)
		if err == nil {
			t.Fatal("expected an error from the failed live search")
		}
	})
}

// isHostNotFound must trip only on a genuine "this host does not exist" DNS answer — a slow/timing-out
// resolver could still succeed a moment later and must not be treated the same as a dead host.
func TestIsHostNotFound(t *testing.T) {
	if !isHostNotFound(&net.DNSError{IsNotFound: true}) {
		t.Fatal("expected a DNS not-found error to be detected")
	}
	if isHostNotFound(&net.DNSError{IsTimeout: true}) {
		t.Fatal("a DNS timeout is not the same as \"no such host\" and must not trip the breaker")
	}
	if isHostNotFound(errors.New("connection refused")) {
		t.Fatal("a non-DNS error must not be treated as host-not-found")
	}
}

// A host recorded as down must expire once the cooldown passes — this is a short-lived circuit breaker, not
// a permanent block, so a host that comes back is tried again normally.
func TestHostDownExpiresAfterCooldown(t *testing.T) {
	f := &Fetcher{}
	f.markHostDown("stale.example")
	if _, down := f.hostDownSince("stale.example"); !down {
		t.Fatal("a freshly marked host should read as down")
	}
	f.downMu.Lock()
	f.down["stale.example"] = time.Now().Add(-hostDownCooldown - time.Minute)
	f.downMu.Unlock()
	if _, down := f.hostDownSince("stale.example"); down {
		t.Fatal("an entry past the cooldown must expire, not stay down forever")
	}
}

// Fetch must short-circuit a host already known down without attempting the network call again — repeatedly
// hammering a host that just failed DNS resolution (or its resolver) helps nobody. Using a pre-marked host
// and asserting on the circuit-breaker's own error message (rather than triggering a real DNS failure, which
// would make this test depend on the test environment's network/DNS policy) keeps this deterministic.
func TestFetchShortCircuitsAKnownDownHost(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	f := &Fetcher{Settings: st, AllowPrivate: true}
	f.markHostDown("127.0.0.1")
	_, err := f.Fetch(context.Background(), "http://127.0.0.1:1/page", "http", "", 0)
	if err == nil || !strings.Contains(err.Error(), "not retrying yet") {
		t.Fatalf("expected the circuit breaker to short-circuit with its own message, got: %v", err)
	}
}

// A DNS "no such host" failure from a real fetch must mark that host down so the next call short-circuits.
func TestFetchMarksHostDownOnDNSFailure(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	f := &Fetcher{Settings: st, AllowPrivate: true}
	const host = "this-host-should-never-resolve.invalid" // RFC 2606 reserved TLD: guaranteed never to resolve
	if _, down := f.hostDownSince(host); down {
		t.Fatal("sanity: host must not start marked down")
	}
	_, err := f.Fetch(context.Background(), "http://"+host+"/page", "http", "", 0)
	if err == nil {
		t.Fatal("expected a DNS resolution failure")
	}
	if !isHostNotFound(err) {
		t.Skipf("this environment's resolver did not return a plain \"no such host\" for a .invalid domain (got: %v) — cannot exercise the marking path without real DNS behavior", err)
	}
	if _, down := f.hostDownSince(host); !down {
		t.Fatal("a DNS not-found failure must mark the host down")
	}
}

// A query that is only an address on the user's own network is refused before any provider is called (the context is dead, so a provider call
// would fail differently); one that merely contains an address is corrected (see TestSearchGuardCorrectsAndJudges).
func TestSearchRefusesQueriesThatAreOnlyThePrivateNetwork(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	s := &Service{Settings: st}
	reg := tools.NewRegistry(testutil.DB(t).Pool)
	s.RegisterTools(reg)
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	for _, name := range []string{"web_search", "image_search"} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		args, _ := json.Marshal(map[string]any{"query": `"192.168.88.2:8080"`})
		_, err := tool.Run(dead, &tools.Env{Agent: "t"}, args)
		if err == nil || !strings.Contains(err.Error(), "own setup") {
			t.Fatalf("%s must refuse a query that is only a private address: %v", name, err)
		}
	}
}

// The guard cleans a query by rule, refuses near-repeats and a runaway number of searches in one task, and asks the model a one-word question
// about each search: SEARCH, REWRITE (a second short call writes the corrected query) or PRIVATE. A failing model never blocks a search.
func TestSearchGuardCorrectsAndJudges(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	var calls atomic.Int32
	answer, rewritten := "SEARCH", "synology download station destination folder error"
	fake.Handler = func(req map[string]any, n int) testutil.Reply {
		calls.Add(1)
		ms := req["messages"].([]any)
		sys, _ := ms[0].(map[string]any)["content"].(string)
		if strings.HasPrefix(sys, "Rewrite this web search query") {
			return testutil.Reply{Content: rewritten}
		}
		return testutil.Reply{Content: answer}
	}
	s := &Service{Settings: st, LLM: r}
	ctx := context.Background()

	// rule-based cleaning: the private address goes, the question stays; an address-only query is refused before any model call
	if q, note, err := s.Guard(ctx, 0, `Jackett "192.168.88.2:8080" torrent indexing`); err != nil || q != "Jackett torrent indexing" || !strings.Contains(note, "network") {
		t.Fatalf("clean: %q %q %v", q, note, err)
	}
	before := calls.Load()
	if _, _, err := s.Guard(ctx, 0, "http://192.168.88.2:8080"); err == nil || calls.Load() != before {
		t.Fatalf("a query that is only a private address is refused without the model: %v", err)
	}
	if q, _, err := s.Guard(ctx, 0, "contact danil@example.com iphone 17 release date"); err != nil || strings.Contains(q, "@") {
		t.Fatalf("an email address must be cut out: %q %v", q, err)
	}

	// every search gets the one-word question; the answer decides
	before = calls.Load()
	if q, _, err := s.Guard(ctx, 0, "futurama season 11 release date"); err != nil || q != "futurama season 11 release date" || calls.Load() != before+1 {
		t.Fatalf("search: %q %v calls=%d", q, err, calls.Load()-before)
	}
	answer = "**Rewrite**."
	q, note, err := s.Guard(ctx, 0, "my nas share /volume1/video error destination folder")
	if err != nil || q != rewritten || !strings.Contains(note, "instead") {
		t.Fatalf("rewrite: %q %q %v", q, note, err)
	}
	answer = "Answer: SKIP" // the SKIP verdict is gone: a stale answer wording must not hold a search back
	if q, _, err := s.Guard(ctx, 0, "which movies do i already have on my nas"); err != nil || q == "" {
		t.Fatalf("a model answering SKIP must no longer refuse the search: %q %v", q, err)
	}
	answer = "PRIVATE"
	if _, _, err := s.Guard(ctx, 0, "what is my router password"); err == nil || !strings.Contains(err.Error(), "held back") {
		t.Fatalf("private: %v", err)
	}
	answer = "banana" // an answer that is none of the four is a SEARCH
	if _, _, err := s.Guard(ctx, 0, "rick and morty season 8"); err != nil {
		t.Fatalf("an unreadable answer must not block: %v", err)
	}
	// a failing model never blocks a search
	fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Status: 500} }
	if q, _, err := s.Guard(ctx, 0, "cat food for a sick kitten"); err != nil || q == "" {
		t.Fatalf("a failing model must not block: %q %v", q, err)
	}
	// the model step can be switched off
	_ = st.Set(ctx, settings.KeyWeb, settings.Web{GuardModelOff: true})
	fake.Handler = func(map[string]any, int) testutil.Reply { calls.Add(1); return testutil.Reply{Content: "SKIP"} }
	before = calls.Load()
	if _, _, err := s.Guard(ctx, 0, "which movies do i already have on my nas"); err != nil || calls.Load() != before {
		t.Fatalf("with the model step off nothing is asked: %v", err)
	}
	_ = st.Set(ctx, settings.KeyWeb, settings.Web{})
	fake.Handler = func(map[string]any, int) testutil.Reply { calls.Add(1); return testutil.Reply{Content: "SEARCH"} }

	// one task: near-repeats are refused without the model, and the number of searches is capped
	run := int64(77)
	for _, q := range []string{"jackett torrent indexer setup", "synology download station api", "futurama season 11 release date", "rick and morty season 8 episodes", "tvmaze api schedule endpoint"} {
		if _, _, err := s.Guard(ctx, run, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	before = calls.Load()
	if _, _, err := s.Guard(ctx, run, "tvmaze api schedule endpoint docs"); err == nil || !strings.Contains(err.Error(), "almost the same") || calls.Load() != before {
		t.Fatalf("a near-repeat must be refused without the model: %v", err)
	}
	for i := 0; i < 30; i++ {
		_, _, err := s.Guard(ctx, run, fmt.Sprintf("topic%dalpha beta%dgamma", i, i))
		if err != nil && strings.Contains(err.Error(), "enough") {
			return
		}
	}
	t.Fatal("a runaway search run must be stopped")
}

// A near-duplicate of an earlier search is refused only when that search found pages: a rephrasing
// of one that came back EMPTY runs (new words may find what the old ones missed, and the near-dup
// rule must not turn a dead end into a wall). Entries without a reported count keep refusing.
func TestSearchNearDuplicateOfAnEmptyResultMayRun(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: "SEARCH"} }
	s := &Service{Settings: st, LLM: r}
	ctx := context.Background()
	run := int64(42)
	q := "severance season 3 release date"
	if _, _, err := s.Guard(ctx, run, q); err != nil {
		t.Fatal(err)
	}
	// no count yet (the search tool failed or a tool that does not report): a near-repeat is refused
	if _, _, err := s.Guard(ctx, run, "severance season 3 release date update"); err == nil || !strings.Contains(err.Error(), "almost the same") {
		t.Fatalf("a near-duplicate of a search with no reported count must be refused: %v", err)
	}
	noteSearchFound(run, q, 0) // the search returned nothing
	rephrase := "severance season 3 release date announced"
	if use, _, err := s.Guard(ctx, run, rephrase); err != nil || use != rephrase {
		t.Fatalf("a near-duplicate of an empty search must run: %q %v", use, err)
	}
	noteSearchFound(run, rephrase, 5) // this one found pages
	if _, _, err := s.Guard(ctx, run, "severance season 3 release date announced today"); err == nil || !strings.Contains(err.Error(), "almost the same") {
		t.Fatalf("a near-duplicate of a search that found pages must be refused: %v", err)
	}
}

// A site that keeps blocking us is closed for the rest of the task after three blocks — unless the task itself names it, which makes it the
// only place the answer can come from: then it is flagged, never refused. A 429 or a server error is not a block.
func TestAHostThatKeepsBlockingIsLeftAloneUnlessTheTaskNamesIt(t *testing.T) {
	s := &Service{Settings: settings.New(testutil.DB(t).Pool), TaskText: func(_ context.Context, id int64) string {
		if id == 5 {
			return "Check the listings on avito.ru and report prices"
		}
		return "Find a price for the thing"
	}}
	ctx := context.Background()
	env := func(run, task int64) *tools.Env { return &tools.Env{RunID: run, TaskID: task} }
	for i := 0; i < 3; i++ {
		if _, err := s.fetchBefore(ctx, env(1, 1), "https://www.avito.ru/p"); err != nil {
			t.Fatalf("block %d: still open: %v", i, err)
		}
		s.fetchAfter(1, "https://www.avito.ru/p", 439, nil)
	}
	if _, err := s.fetchBefore(ctx, env(1, 1), "https://avito.ru/another"); err == nil || !strings.Contains(err.Error(), "blocking us") {
		t.Fatalf("a host the agent chose is closed after three blocks: %v", err)
	}
	for i := 0; i < 3; i++ {
		s.fetchAfter(2, "https://avito.ru/p", 403, nil)
	}
	if note, err := s.fetchBefore(ctx, env(2, 5), "https://avito.ru/q"); err != nil || !strings.Contains(note, "names this site") {
		t.Fatalf("a named site is flagged, not refused: %q %v", note, err)
	}
	for i := 0; i < 6; i++ {
		if n := s.fetchAfter(3, "https://shop.example/p", 429, nil); !strings.Contains(n, "rate-limiting") {
			t.Fatalf("429 asks for patience: %q", n)
		}
		s.fetchAfter(3, "https://shop.example/p", 503, nil)
	}
	if _, err := s.fetchBefore(ctx, env(3, 1), "https://shop.example/q"); err != nil {
		t.Fatalf("429 and 5xx must never close a host: %v", err)
	}
	s.fetchAfter(4, "https://x.example/a", 403, nil)
	s.fetchAfter(4, "https://x.example/b", 200, nil)
	s.fetchAfter(4, "https://x.example/c", 403, nil)
	s.fetchAfter(4, "https://x.example/d", 403, nil)
	if _, err := s.fetchBefore(ctx, env(4, 1), "https://x.example/e"); err != nil {
		t.Fatalf("a success resets: %v", err)
	}
	for i := 0; i < 8; i++ {
		s.fetchAfter(int64(100+i), "https://closed.example/p", 403, nil)
	}
	if _, err := s.fetchBefore(ctx, env(7777, 1), "https://closed.example/q"); err == nil || !strings.Contains(err.Error(), "left alone") {
		t.Fatalf("a host that blocked many times lately is left alone: %v", err)
	}
}

// A search-provider call must reach the internet the same way web_fetch does: through the
// environment proxy. Before apiClient existed the providers shared a bare http.Client, so on a
// proxied network every one of them failed at the socket while the archive tools (netguard's
// client, proxy-aware) kept working — the "search is broken, everything falls back to
// webarchive" symptom.
func TestAPIClientDialsThroughEnvironmentProxy(t *testing.T) {
	var seen atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.RequestURI) // an HTTP proxy receives the absolute target URI
		_, _ = w.Write([]byte(`ok`))
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://provider.example/search", nil)
	resp, err := apiClient(settings.Web{AllowPrivate: true}, 30*time.Second).Do(req)
	if err != nil {
		t.Fatalf("the provider call must go through the proxy: %v", err)
	}
	resp.Body.Close()
	if got, _ := seen.Load().(string); got != "http://provider.example/search" {
		t.Fatalf("the proxy saw %q, not the absolute target URI", got)
	}
}

// web_fetch condenses a page over budget through the fast model instead of cutting it — and says so
// honestly. Everything that stops the condenser (condense=false, offset paging, a failing model)
// degrades to the raw cut with the offset hint, never to a worse failure.
func TestFetchCondensesLongPages(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	fake.Handler = func(req map[string]any, n int) testutil.Reply {
		return testutil.Reply{Content: "Substance: the one fact that matters, 42."}
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><head><title>T</title></head><body><nav>MENU MENU MENU</nav><main><p>%s</p></main></body></html>",
			strings.Repeat("filler sentence that repeats. ", 400))
	}))
	defer site.Close()
	s := &Service{Settings: st, LLM: r, Fetcher: &Fetcher{Settings: st, AllowPrivate: true}}
	reg := tools.NewRegistry(d.Pool)
	s.RegisterTools(reg)
	tool, ok := reg.Get("web_fetch")
	if !ok {
		t.Fatal("web_fetch not registered")
	}
	run := func(args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		out, err := tool.Run(context.Background(), &tools.Env{Agent: "t"}, raw)
		if err != nil {
			t.Fatalf("web_fetch: %v", err)
		}
		return out
	}

	// default: a page over budget comes back condensed, with the note naming what happened
	out := run(map[string]any{"url": site.URL, "max_chars": 800, "render": "http"})
	if !strings.Contains(out, "Substance: the one fact that matters, 42.") {
		t.Fatalf("expected the condensed text, got: %.300s", out)
	}
	if !strings.Contains(out, "condensed to fit 800 by a fast model") || !strings.Contains(out, "condense=false") {
		t.Fatalf("expected the honest condense note, got: %.300s", out)
	}
	if strings.Contains(out, "more chars; continue with offset") {
		t.Fatalf("a condensed page must not carry the cut hint: %.300s", out)
	}

	// condense=false keeps the raw cut
	out = run(map[string]any{"url": site.URL, "max_chars": 800, "condense": false, "render": "http"})
	if strings.Contains(out, "Substance") || !strings.Contains(out, "more chars; continue with offset=800") {
		t.Fatalf("condense=false must cut the raw text: %.300s", out)
	}

	// offset paging never condenses: a page number is a position in the raw text
	out = run(map[string]any{"url": site.URL, "max_chars": 800, "offset": 10, "render": "http"})
	if strings.Contains(out, "Substance") || !strings.Contains(out, "continue with offset=810") {
		t.Fatalf("offset paging must cut the raw text: %.300s", out)
	}

	// a failing condenser degrades to the cut, never a worse failure
	fake2 := testutil.NewFakeLLM(t)
	fake2.Handler = func(req map[string]any, n int) testutil.Reply { return testutil.Reply{Status: 500} }
	r2, _ := testutil.Setup(t, testutil.DB(t), fake2) // own DB: Setup registers the same provider name
	s.LLM = r2
	out = run(map[string]any{"url": site.URL, "max_chars": 800, "render": "http"})
	if !strings.Contains(out, "more chars; continue with offset=800") {
		t.Fatalf("a failed condense must fall back to the cut: %.300s", out)
	}
}
