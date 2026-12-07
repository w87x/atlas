package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// crawlSite serves a three-page listing: every page links to the next with
// rel=next, the last page links nowhere. Same shape as a real paginated
// archive, small enough to assert on.
func crawlSite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		n := 1
		fmt.Sscanf(r.URL.Query().Get("p"), "%d", &n)
		if n < 1 || n > 3 {
			n = 1
		}
		next := ""
		if n < 3 {
			next = fmt.Sprintf(`<a rel="next" href="/list?p=%d">next</a>`, n+1)
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><head><title>page %d</title></head><body><main><h1>Listing %d</h1><p>widget number %d</p>%s</main></body></html>`, n, n, n, next)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestWebCrawlMergesPages(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	srv := crawlSite(t)
	s := &Service{Settings: st, Fetcher: &Fetcher{Settings: st, AllowPrivate: true}}
	reg := tools.NewRegistry(testutil.DB(t).Pool)
	s.RegisterTools(reg)
	tt, ok := reg.Get("web_crawl")
	if !ok {
		t.Fatal("web_crawl not registered")
	}
	args, _ := json.Marshal(map[string]any{"url": srv.URL + "/list", "max_pages": 5})
	out, err := tt.Run(context.Background(), &tools.Env{Agent: "t"}, args)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Pages walked: 3", "widget number 1", "widget number 2", "widget number 3", "Stopped because no further page link was found"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestWebCrawlExtractsEntitiesMidWalk(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	// one extraction call per page, made while the walk is still running: the
	// fake answers from the page text it was given, so the entities prove which
	// page each call saw
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		ms := req["messages"].([]any)
		user := ms[len(ms)-1].(map[string]any)["content"].(string)
		for n := 1; n <= 3; n++ {
			if strings.Contains(user, fmt.Sprintf("widget number %d", n)) {
				return testutil.Reply{Content: fmt.Sprintf(`{"data":[{"page":%d,"widget":"w%d"}]}`, n, n)}
			}
		}
		return testutil.Reply{Content: `{"data": []}`}
	}
	srv := crawlSite(t)
	s := &Service{Settings: st, Fetcher: &Fetcher{Settings: st, AllowPrivate: true}, Extract: &Extractor{LLM: r}, LLM: r}
	reg := tools.NewRegistry(d.Pool)
	s.RegisterTools(reg)
	tt, ok := reg.Get("web_crawl")
	if !ok {
		t.Fatal("web_crawl not registered")
	}
	args, _ := json.Marshal(map[string]any{"url": srv.URL + "/list", "what": "every widget with its page number", "max_pages": 5})
	out, err := tt.Run(context.Background(), &tools.Env{Agent: "t"}, args)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Pages walked: 3", "Entities (3)", `"w1"`, `"w3"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
