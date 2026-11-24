package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

func TestCommonCrawlFindsAndReadsWARC(t *testing.T) {
	raw := "WARC/1.0\r\nWARC-Type: response\r\nWARC-Target-URI: https://example.com/\r\n\r\nHTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 33\r\n\r\n<html><body>old copy</body></html>"
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = zw.Write([]byte(raw))
	_ = zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/collinfo.json":
			fmt.Fprint(w, `[{"id":"CC-MAIN-2020-01","from":"2020-01-01T00:00:00","to":"2020-01-31T00:00:00"}]`)
		case "/CC-MAIN-2020-01-index":
			fmt.Fprintf(w, `{"url":"https://example.com/","timestamp":"20200102030405","status":"200","filename":"crawl-data/a.warc.gz","offset":"0","length":"%d"}`+"\n", compressed.Len())
		case "/crawl-data/a.warc.gz":
			if got := r.Header.Get("Range"); got != fmt.Sprintf("bytes=0-%d", compressed.Len()-1) {
				t.Errorf("range %q", got)
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", compressed.Len()-1, compressed.Len()))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(compressed.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f := &Fetcher{Settings: settings.New(testutil.DB(t).Pool), AllowPrivate: true, ArchiveBase: srv.URL, CommonCrawlIndexBase: srv.URL, CommonCrawlDataBase: srv.URL}
	caps, err := f.SearchArchive(context.Background(), ArchiveQuery{Source: "commoncrawl", URL: "https://example.com/"})
	if err != nil || len(caps) != 1 || caps[0].Collection != "CC-MAIN-2020-01" {
		t.Fatalf("captures %+v %v", caps, err)
	}
	page, err := f.FetchArchiveCollection(context.Background(), "https://example.com/", "commoncrawl", "", "20200102030405", "CC-MAIN-2020-01")
	if err != nil || page.ArchiveSource != "commoncrawl" || page.ArchiveCollection != "CC-MAIN-2020-01" || !strings.Contains(page.Body, "old copy") {
		t.Fatalf("page %+v %v", page, err)
	}
}
