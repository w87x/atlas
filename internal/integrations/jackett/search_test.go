package jackett

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"assistant/internal/linkstore"
	"assistant/internal/settings"
	"assistant/internal/testutil"
	"assistant/internal/tools"
)

// fixture is a registered tool around an httptest fake Jackett and a fresh test
// database. The fake runs on 127.0.0.1, so the configured AllowPrivate stays
// on exactly as the donor's settings did.
type fixture struct {
	t    *testing.T
	tool *tools.Tool
	st   *settings.Store
	ls   *linkstore.Store
	url  string
}

func newFixture(t *testing.T, h http.Handler) *fixture {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	if err := st.Set(context.Background(), settings.KeyJackett, settings.Jackett{
		URL: srv.URL, APIKey: "k", AllowPrivate: true,
		TimeoutSeconds: 10, IndexerTimeoutSeconds: 2,
	}); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(d.Pool)
	ls := linkstore.New(time.Hour, 32)
	RegisterTools(reg, &Service{Settings: st, Links: ls})
	tool, ok := reg.Get("torrent_search")
	if !ok {
		t.Fatal("torrent_search was not registered")
	}
	return &fixture{t: t, tool: tool, st: st, ls: ls, url: srv.URL}
}

func (f *fixture) call(args any) (string, error) {
	f.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.tool.Run(context.Background(), &tools.Env{Agent: "t"}, b)
}

func (f *fixture) must(args any) string {
	f.t.Helper()
	out, err := f.call(args)
	if err != nil {
		f.t.Fatalf("torrent_search: %v", err)
	}
	return out
}

// ── fake Jackett payloads ───────────────────────────────────────────────────

// indexerList renders the Indexers metadata a combined search reply carries;
// it is where discovery reads the configured tracker list from.
func indexerList(ids ...string) string {
	var indexers []map[string]any
	for _, id := range ids {
		indexers = append(indexers, map[string]any{"ID": id, "Name": id + " name"})
	}
	b, err := json.Marshal(map[string]any{"Results": []any{}, "Indexers": indexers})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// feed renders the JSON Jackett's results API returns. items are
// "title|seeders|magnet-or-link".
func feed(items ...string) string {
	var results []map[string]any
	for _, it := range items {
		parts := strings.SplitN(it, "|", 3)
		seeders := 0
		fmt.Sscan(parts[1], &seeders)
		r := map[string]any{
			"Title": parts[0], "Tracker": "idx", "Size": 5 << 20, "Seeders": seeders,
			"CategoryDesc": "Movies", "PublishDate": "2026-11-02T10:00:00Z",
		}
		if strings.HasPrefix(parts[2], "magnet:") {
			r["MagnetUri"] = parts[2]
		} else {
			r["Link"] = parts[2]
		}
		results = append(results, r)
	}
	b, err := json.Marshal(map[string]any{"Results": results})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// tokenList extracts the per-result tokens, in output order.
func tokenList(out string) []string {
	var tokens []string
	for _, m := range regexp.MustCompile(`\[t:[a-z2-7]+\]`).FindAllString(out, -1) {
		tokens = append(tokens, strings.Trim(m, "[]"))
	}
	return tokens
}

// ── tests ───────────────────────────────────────────────────────────────────

// TestFanOutDropsSlowIndexer: the default all-search fans out per tracker, so
// a slow one must cost its own warning line and nothing else.
func TestFanOutDropsSlowIndexer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/all/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, indexerList("fast", "slow"))
	})
	mux.HandleFunc("/api/v2.0/indexers/fast/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, feed("Fast Movie|90|magnet:?xt=urn:btih:fast&dn=Fast+Movie"))
	})
	mux.HandleFunc("/api/v2.0/indexers/slow/results", func(w http.ResponseWriter, r *http.Request) {
		select { // outlasts the fixture's 2s per-indexer deadline
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
		fmt.Fprint(w, feed("Late Movie|999|magnet:?xt=urn:btih:late"))
	})
	f := newFixture(t, mux)

	out := f.must(map[string]any{"query": "movie"})
	if !strings.Contains(out, "Fast Movie") {
		t.Errorf("output = %q, want the fast indexer's result", out)
	}
	if strings.Contains(out, "Late Movie") {
		t.Errorf("output = %q, want the slow indexer dropped", out)
	}
	if !strings.Contains(out, "Warnings:") || !strings.Contains(out, "slow:") {
		t.Errorf("output = %q, want a warning naming the slow indexer", out)
	}
	if n := strings.Count(out, "[t:"); n != 1 {
		t.Errorf("output = %q, got %d tokens, want exactly one staged result", out, n)
	}
}

// TestStagesMagnetAndLink: every result comes back as a token that resolves to
// the raw magnet or Jackett link — never as the URI itself.
func TestStagesMagnetAndLink(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:mmm&dn=Magnet+Movie"
	link := "http://jackett.example/dl/idx?apikey=k&path=verylong"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, feed("Magnet Movie|40|"+magnet, "Link Movie|90|"+link))
	})
	f := newFixture(t, mux)

	out := f.must(map[string]any{"query": "movie", "indexer": "idx"})
	if !strings.HasPrefix(out, "1. Link Movie") || !strings.Contains(out, "2. Magnet Movie") {
		t.Fatalf("output = %q, want both results ranked by seeders", out)
	}
	if !strings.Contains(out, "5.0 MiB") || !strings.Contains(out, "90 seeders, idx, 2026-11-02") {
		t.Errorf("output = %q, want the full meta segment per line", out)
	}
	if !strings.Contains(out, trailer) {
		t.Errorf("output = %q, want the ds_add trailer", out)
	}
	if strings.Contains(out, "magnet:") || strings.Contains(out, "apikey") {
		t.Errorf("output = %q, want staged tokens only — no raw magnet or link", out)
	}
	tokens := tokenList(out)
	if len(tokens) != 2 {
		t.Fatalf("output = %q, want one token per result", out)
	}
	v, name, ok := f.ls.Resolve(tokens[0])
	if !ok || v != link || name != "Link Movie" {
		t.Errorf("Resolve(%q) = %q, %q, %v; want the Jackett link staged under its title", tokens[0], v, name, ok)
	}
	v, name, ok = f.ls.Resolve(tokens[1])
	if !ok || v != magnet || name != "Magnet Movie" {
		t.Errorf("Resolve(%q) = %q, %q, %v; want the magnet staged under its title", tokens[1], v, name, ok)
	}
}

func TestMinSeedersFilter(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, feed(
			"Popular|500|magnet:?xt=urn:btih:pop",
			"Unseeded|2|magnet:?xt=urn:btih:unseed",
		))
	})
	f := newFixture(t, mux)

	out := f.must(map[string]any{"query": "x", "indexer": "idx", "min_seeders": 10})
	if !strings.Contains(out, "Popular") || strings.Contains(out, "Unseeded") {
		t.Errorf("output = %q, want min_seeders applied", out)
	}
	out = f.must(map[string]any{"query": "x", "indexer": "idx"})
	if !strings.Contains(out, "Popular") || !strings.Contains(out, "Unseeded") {
		t.Errorf("output = %q, want both results without the filter", out)
	}
}

func TestCategoryAliasMapping(t *testing.T) {
	var mu sync.Mutex
	var cats []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cats = append(cats, r.URL.Query().Get("Category[]"))
		mu.Unlock()
		fmt.Fprint(w, feed("Movie Cat|10|magnet:?xt=urn:btih:mc"))
	})
	f := newFixture(t, mux)

	f.must(map[string]any{"query": "x", "indexer": "idx", "category": "movies"})
	f.must(map[string]any{"query": "x", "indexer": "idx", "category": "tv"})
	f.must(map[string]any{"query": "x", "indexer": "idx", "category": "3000"})
	f.must(map[string]any{"query": "x", "indexer": "idx"})

	mu.Lock()
	defer mu.Unlock()
	want := []string{"2000", "5000", "3000", ""}
	if !slices.Equal(cats, want) {
		t.Errorf("Category[] = %v, want %v", cats, want)
	}
}

func TestLimitCap(t *testing.T) {
	items := make([]string, 55)
	for i := range items {
		items[i] = fmt.Sprintf("Torrent %02d|%d|magnet:?xt=urn:btih:%02d", i, i, i)
	}
	body := feed(items...)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	})
	f := newFixture(t, mux)

	out := f.must(map[string]any{"query": "x", "indexer": "idx", "limit": 100})
	if n := strings.Count(out, "[t:"); n != maxLimit {
		t.Errorf("limit 100 staged %d results, want the %d cap", n, maxLimit)
	}
	out = f.must(map[string]any{"query": "x", "indexer": "idx"})
	if n := strings.Count(out, "[t:"); n != defaultLimit {
		t.Errorf("no limit staged %d results, want the default of %d", n, defaultLimit)
	}
	out = f.must(map[string]any{"query": "x", "indexer": "idx", "limit": 2})
	if n := strings.Count(out, "[t:"); n != 2 {
		t.Errorf("limit 2 staged %d results, want 2", n)
	}
}

func TestDiscoveryCachedUntilSettingsChange(t *testing.T) {
	var discovery atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/all/results", func(w http.ResponseWriter, r *http.Request) {
		discovery.Add(1)
		fmt.Fprint(w, indexerList("idx"))
	})
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, feed("Cached Hit|10|magnet:?xt=urn:btih:hit"))
	})
	f := newFixture(t, mux)

	if out := f.must(map[string]any{"query": "a"}); !strings.Contains(out, "Cached Hit") {
		t.Fatalf("first search: %q", out)
	}
	if n := discovery.Load(); n != 1 {
		t.Fatalf("discovery ran %d times, want 1", n)
	}
	// the second search reuses the cached indexer list
	if out := f.must(map[string]any{"query": "b"}); !strings.Contains(out, "Cached Hit") {
		t.Fatalf("second search: %q", out)
	}
	if n := discovery.Load(); n != 1 {
		t.Fatalf("discovery ran %d times after a second search, want 1 (cached)", n)
	}
	// a settings change invalidates the cache
	if err := f.st.Set(context.Background(), settings.KeyJackett, settings.Jackett{
		URL: f.url, APIKey: "k2", AllowPrivate: true, TimeoutSeconds: 10, IndexerTimeoutSeconds: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if out := f.must(map[string]any{"query": "c"}); !strings.Contains(out, "Cached Hit") {
		t.Fatalf("third search: %q", out)
	}
	if n := discovery.Load(); n != 2 {
		t.Fatalf("discovery ran %d times after the API key changed, want 2", n)
	}
}

func TestURIAndNameStaging(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Error("staging a bare uri must not touch Jackett")
	})
	f := newFixture(t, mux)

	uri := "magnet:?xt=urn:btih:eee&dn=Pasted+Torrent"
	out := f.must(map[string]any{"uri": uri, "name": "Kept Name"})
	if !strings.Contains(out, "Kept Name") || !strings.Contains(out, "[t:") {
		t.Fatalf("output = %q, want the staged name and a token", out)
	}
	if !strings.Contains(out, trailer) {
		t.Errorf("output = %q, want the ds_add trailer", out)
	}
	v, name, ok := f.ls.Resolve(tokenList(out)[0])
	if !ok || v != uri || name != "Kept Name" {
		t.Errorf("Resolve = %q, %q, %v; want %q staged as %q", v, name, ok, uri, "Kept Name")
	}

	// without a name, the magnet's dn parameter supplies one
	out = f.must(map[string]any{"uri": uri})
	v, name, ok = f.ls.Resolve(tokenList(out)[0])
	if !ok || v != uri || name != "Pasted Torrent" {
		t.Errorf("Resolve = %q, %q, %v; want the dn parameter as the name", v, name, ok)
	}
}

func TestUnconfigured(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, &Service{Settings: st, Links: linkstore.New(time.Hour, 8)})
	tool, ok := reg.Get("torrent_search")
	if !ok {
		t.Fatal("torrent_search was not registered")
	}
	b, _ := json.Marshal(map[string]any{"query": "movie"})
	_, err := tool.Run(context.Background(), &tools.Env{Agent: "t"}, b)
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v, want the not-configured error", err)
	}
	// a URL without an API key is still unconfigured
	if err := st.Set(context.Background(), settings.KeyJackett, settings.Jackett{URL: "http://x"}); err != nil {
		t.Fatal(err)
	}
	if _, err = tool.Run(context.Background(), &tools.Env{Agent: "t"}, b); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v, want the not-configured error again (no API key)", err)
	}
}

func TestNoResults(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/idx/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"Results":[]}`)
	})
	f := newFixture(t, mux)
	if out := f.must(map[string]any{"query": "x", "indexer": "idx"}); out != "No results." {
		t.Errorf("output = %q, want a plain no-results line", out)
	}
}

// TestConcurrentSearches guards the shared indexer cache under -race.
func TestConcurrentSearches(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2.0/indexers/all/results", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, indexerList("a", "b", "c"))
	})
	mux.HandleFunc("/api/v2.0/indexers/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, feed("Concurrent|50|magnet:?xt=urn:btih:cc"))
	})
	f := newFixture(t, mux)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := f.call(map[string]any{"query": "x"})
			if err != nil {
				t.Errorf("concurrent search: %v", err)
				return
			}
			if !strings.Contains(out, "[t:") {
				t.Errorf("concurrent search output = %q", out)
			}
		}()
	}
	wg.Wait()
}
