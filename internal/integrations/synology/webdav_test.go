package synology

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// davFixture renders a PROPFIND multistatus body for the given members, in
// the namespace-prefixed shape a real server sends.
func davFixture(root string, members ...string) string {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
	fmt.Fprintf(&sb, `<D:response><D:href>%s/</D:href><D:propstat>`+
		`<D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>`+
		`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, root)
	for _, m := range members {
		// "path|size" for a file, "path|" for a collection.
		parts := strings.SplitN(m, "|", 2)
		href, size := parts[0], parts[1]
		if size == "" {
			fmt.Fprintf(&sb, `<D:response><D:href>%s/</D:href><D:propstat>`+
				`<D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>`+
				`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, href)
			continue
		}
		// Real servers also return a 404 propstat for properties an entry
		// lacks; the parser must read the 200 block, not the first one.
		fmt.Fprintf(&sb, `<D:response><D:href>%s</D:href>`+
			`<D:propstat><D:prop><D:getcontentlength>%s</D:getcontentlength>`+
			`<D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`+
			`<D:propstat><D:prop><D:getetag/></D:prop>`+
			`<D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`, href, size)
	}
	sb.WriteString(`</D:multistatus>`)
	return sb.String()
}

// newDavTest puts a WebDAV endpoint on its own base URL in front of a
// FileStation-backed client, so the PROPFIND path and its FileStation
// fallback are both observable.
func newDavTest(t *testing.T, fs *fakeFS, fsRequests *int32, h http.HandlerFunc) (*dsmClient, string) {
	t.Helper()
	dav := httptest.NewServer(h)
	t.Cleanup(dav.Close)
	return newFSModule(t, fs, fsRequests), dav.URL
}

// TestWebDAVSingleRequestTree: the whole point of the WebDAV path is that a
// subtree costs one request instead of one per folder.
func TestWebDAVSingleRequestTree(t *testing.T) {
	var davRequests, fsRequests int32
	c, davURL := newDavTest(t, newFakeFS(), &fsRequests, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&davRequests, 1)
		if r.Method != "PROPFIND" {
			t.Errorf("method = %s, want PROPFIND", r.Method)
		}
		if got := r.Header.Get("Depth"); got != "infinity" {
			t.Errorf("Depth = %q, want infinity", got)
		}
		if user, _, ok := r.BasicAuth(); !ok || user != "u" {
			t.Error("want HTTP Basic credentials on the PROPFIND")
		}
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(davFixture("/downloads",
			"/downloads/notes.txt|1024",
			"/downloads/empty|",
			"/downloads/movies|",
			"/downloads/movies/b.mkv|3000000000",
			"/downloads/movies/Action|",
			"/downloads/movies/Action/a.mkv|700000000",
		)))
	})

	got := treeText(t, c, davURL, "/downloads", 0, false)
	if n := atomic.LoadInt32(&davRequests); n != 1 {
		t.Errorf("made %d PROPFIND requests, want 1", n)
	}
	if n := atomic.LoadInt32(&fsRequests); n != 0 {
		t.Errorf("made %d FileStation requests, want 0 when WebDAV works", n)
	}

	// Identical rendering to the FileStation walk — same fixture, same tree,
	// including folders-first ordering.
	want := []string{
		"/downloads/", "/downloads/empty/", "/downloads/movies/", "/downloads/movies/Action/",
		"/downloads/movies/Action/a.mkv", "/downloads/movies/b.mkv", "/downloads/notes.txt",
	}
	if strings.Join(want, "\n") != got {
		t.Errorf("webdav tree =\n%s\n\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// TestWebDAVFallsBackWhenDepthRefused: refusing Depth: infinity is ordinary
// server policy, so it must route to the FileStation walk and still answer.
func TestWebDAVFallsBackWhenDepthRefused(t *testing.T) {
	var fsRequests int32
	c, davURL := newDavTest(t, newFakeFS(), &fsRequests, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "propfind-finite-depth", http.StatusForbidden)
	})

	got := treeText(t, c, davURL, "/downloads", 0, false)
	if n := atomic.LoadInt32(&fsRequests); n == 0 {
		t.Error("want the FileStation walk to take over when WebDAV refuses")
	}
	if !strings.Contains(got, "a.mkv") {
		t.Errorf("tree = %q, want the full fallback tree", got)
	}
}

// TestWebDAVFallsBackWhenBroken: a misconfigured WebDAV port must not turn a
// working fs_tree into a failing one.
func TestWebDAVFallsBackWhenBroken(t *testing.T) {
	var fsRequests int32
	c, davURL := newDavTest(t, newFakeFS(), &fsRequests, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	got := treeText(t, c, davURL, "/downloads", 0, false)
	if n := atomic.LoadInt32(&fsRequests); n == 0 {
		t.Error("want the FileStation walk to take over when WebDAV errors")
	}
	if !strings.Contains(got, "notes.txt") {
		t.Errorf("tree = %q, want the full fallback tree", got)
	}
}

// TestWebDAVDepthPruning: depth is applied client-side to the single
// infinite-depth response, and must match the FileStation walk's semantics —
// the folder is listed but not expanded, contributing nothing to the totals.
func TestWebDAVDepthPruning(t *testing.T) {
	c, davURL := newDavTest(t, newFakeFS(), nil, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(davFixture("/downloads",
			"/downloads/movies|",
			"/downloads/movies/b.mkv|3000000000",
			"/downloads/movies/Action|",
			"/downloads/movies/Action/a.mkv|700000000",
		)))
	})

	got := treeText(t, c, davURL, "/downloads", 1, false)
	if !strings.Contains(got, "/downloads/movies") {
		t.Errorf("tree = %q, want movies listed but not expanded", got)
	}
	if strings.Contains(got, "b.mkv") {
		t.Errorf("tree = %q, want nothing from below depth 1", got)
	}
}

// TestWebDAVEscapesPaths: names with spaces and non-ASCII characters have to
// survive the round trip through the URL in both directions.
func TestWebDAVEscapesPaths(t *testing.T) {
	var gotPath string
	c, davURL := newDavTest(t, newFakeFS(), nil, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(davFixture("/my%20share/%D0%BA%D0%B8%D0%BD%D0%BE",
			"/my%20share/%D0%BA%D0%B8%D0%BD%D0%BE/%D1%84%D0%B8%D0%BB%D1%8C%D0%BC%20one.mkv|500",
		)))
	})

	got := treeText(t, c, davURL, "/my share/кино", 0, false)
	if gotPath != "/my share/кино" {
		t.Errorf("requested path = %q, want it escaped on the wire and decoded here", gotPath)
	}
	if !strings.Contains(got, "фильм one.mkv") {
		t.Errorf("tree = %q, want the decoded filename", got)
	}
}
