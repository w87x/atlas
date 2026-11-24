package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

func archiveFixture(t *testing.T) (*Fetcher, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cdx/search/cdx":
			if r.URL.Query().Get("url") != "https://example.com/article" {
				t.Errorf("URL query: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `[["timestamp","original","statuscode"],["20200102030405","https://example.com/article","200"],["20220102030405","https://example.com/article","200"]]`)
		case "/textsearch":
			fmt.Fprint(w, `{"response_items":[{"title":"An old article","originalURL":"https://example.com/article","tstamp":"20200102030405","snippet":"old news","statusCode":200}]}`)
		default:
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html><title>Historic</title><body>old page</body></html>")
		}
	}))
	t.Cleanup(srv.Close)
	st := settings.New(testutil.DB(t).Pool)
	return &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: srv.URL, ArquivoBase: srv.URL}, srv
}

func TestArchiveSearchAndFetch(t *testing.T) {
	f, _ := archiveFixture(t)
	ctx := context.Background()
	caps, err := f.SearchArchive(ctx, ArchiveQuery{URL: "https://example.com/article", Source: "wayback", From: "2019", To: "2022-12-31", Limit: 5})
	if err != nil || len(caps) != 2 || caps[0].Timestamp != "20200102030405" || caps[0].Source != "wayback" {
		t.Fatalf("wayback: %+v %v", caps, err)
	}
	caps, err = f.SearchArchive(ctx, ArchiveQuery{Query: "old news", Source: "arquivo"})
	if err != nil || len(caps) != 1 || caps[0].Snippet != "old news" || !strings.Contains(caps[0].ArchiveURL, "/noFrame/replay/") {
		t.Fatalf("arquivo: %+v %v", caps, err)
	}
	page, err := f.FetchArchive(ctx, "https://example.com/article", "wayback", "2020-01-01", "")
	if err != nil || page.ArchiveTimestamp != "20200102030405" || page.URL != "https://example.com/article" || page.ArchiveSource != "wayback" || !strings.Contains(page.Body, "old page") {
		t.Fatalf("fetch: %+v %v", page, err)
	}
	page, err = f.FetchArchive(ctx, "https://example.com/article", "arquivo", "", "20200102030405")
	if err != nil || page.ArchiveSource != "arquivo" || !strings.Contains(archiveProvenance(page), "20200102030405") {
		t.Fatalf("explicit: %+v %v", page, err)
	}
}

func TestArchiveValidation(t *testing.T) {
	f, _ := archiveFixture(t)
	ctx := context.Background()
	for _, q := range []ArchiveQuery{{}, {URL: "https://example.com", Query: "x"}, {Query: "x", Source: "wayback"}, {URL: "https://example.com", From: "2023-02-29"}, {URL: "https://example.com", Source: "bad"}} {
		if _, err := f.SearchArchive(ctx, q); err == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	if _, err := f.FetchArchive(ctx, "https://example.com", "bad", "", "20200102030405"); err == nil {
		t.Fatal("accepted unknown source")
	}
	if _, err := f.FetchArchive(ctx, "https://example.com", "wayback", "2020", "20200102030405"); err == nil {
		t.Fatal("accepted date and timestamp")
	}
	secure := &Fetcher{}
	for _, raw := range []string{"http://127.0.0.1/secret", "http://[::1]/secret", "http://home.local/path", "https://user:pass@example.com"} {
		if _, err := secure.publicArchiveTarget(ctx, raw); err == nil {
			t.Errorf("sent private URL %s", raw)
		}
	}
}

func TestArchiveRejectsRedirectOutsideArchive(t *testing.T) {
	var reached atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1) }))
	defer dst.Close()
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, dst.URL, http.StatusFound) }))
	defer arc.Close()
	f := &Fetcher{AllowPrivate: true, ArchiveBase: arc.URL, Settings: settings.New(testutil.DB(t).Pool)}
	_, err := f.FetchArchive(context.Background(), "https://example.com", "wayback", "", "20200102030405")
	if err == nil || reached.Load() != 0 {
		t.Fatalf("redirect: %v, reached=%d", err, reached.Load())
	}
}

func TestArchiveFallbackForGonePage(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "gone", http.StatusGone) }))
	defer live.Close()
	arc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "old page") }))
	defer arc.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: arc.URL}
	p, err := f.Fetch(context.Background(), live.URL, "auto", "", 0)
	if err != nil || p.Via != "archive" || p.ArchiveSource != "wayback" {
		t.Fatalf("page %+v, %v", p, err)
	}
}

func TestAutoArchiveFallsBackToArquivo(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	wayback := httptest.NewServer(http.NotFoundHandler())
	defer wayback.Close()
	arquivo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/textsearch" {
			fmt.Fprint(w, `{"response_items":[{"originalURL":"https://example.com/article","tstamp":"20200102030405","statusCode":200}]}`)
			return
		}
		fmt.Fprint(w, "arquivo page")
	}))
	defer arquivo.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: wayback.URL, ArquivoBase: arquivo.URL}
	u, _ := checkURL("https://example.com/article")
	p, err := f.autoArchive(context.Background(), settings.Web{}, u)
	if err != nil || p.ArchiveSource != "arquivo" || p.ArchiveTimestamp != "20200102030405" {
		t.Fatalf("page %+v %v", p, err)
	}
}

func TestArchiveToolsShowProvenance(t *testing.T) {
	f, _ := archiveFixture(t)
	s := &Service{Settings: f.Settings, Fetcher: f}
	reg := tools.NewRegistry(nil)
	s.RegisterTools(reg)
	search, ok := reg.Get("web_archive_search")
	if !ok {
		t.Fatal("archive search not registered")
	}
	out, err := search.Run(context.Background(), &tools.Env{}, json.RawMessage(`{"url":"https://example.com/article","source":"wayback"}`))
	if err != nil || !strings.Contains(out, "20200102030405") || !strings.Contains(out, "original_url") {
		t.Fatalf("search %q %v", out, err)
	}
	fetch, _ := reg.Get("web_fetch")
	out, err = fetch.Run(context.Background(), &tools.Env{}, json.RawMessage(`{"url":"https://example.com/article","archive_source":"wayback","archive_timestamp":"20200102030405"}`))
	if err != nil || !strings.Contains(out, "Capture timestamp: 20200102030405") || !strings.Contains(out, "historical snapshot") || !strings.Contains(out, "old page") {
		t.Fatalf("fetch %q %v", out, err)
	}
}
