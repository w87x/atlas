package acf

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// A plain page behind no challenge: acf fetches it, Detect says clean, and the
// solver hands the body straight back — the pass-through shape of Solve, which
// is what most wall-free fetches through the ladder look like.
func TestServiceSolvePassthrough(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><body>hello from the other side</body></html>")
	}))
	defer srv.Close()

	s := &Service{Pool: d.Pool, Settings: st}
	if !s.Available(context.Background()) {
		t.Fatal("a wired service must be available")
	}
	sol, err := s.Solve(context.Background(), srv.URL+"/page")
	if err != nil {
		t.Fatalf("solve: %v", err)
	}
	if sol.Status != 200 || !strings.Contains(string(sol.Body), "hello from the other side") {
		t.Fatalf("solve returned %+v", sol)
	}
	if !strings.Contains(sol.ContentType, "text/html") {
		t.Fatalf("content type must travel: %q", sol.ContentType)
	}
	if sol.Engine != "" || sol.Cleared {
		t.Fatalf("a clean page must not claim a solve: engine=%q cleared=%v", sol.Engine, sol.Cleared)
	}

	// the disabled switch takes it out of the ladder without unwiring it
	if err := st.Set(context.Background(), settings.KeyACF, settings.ACF{Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if s.Available(context.Background()) {
		t.Fatal("a disabled service must report unavailable")
	}
}

// The settings fingerprint rebuilds the client when anything that reaches the
// config changes — and keeps the one built client otherwise.
func TestServiceClientFingerprint(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	s := &Service{Pool: d.Pool, Settings: st}
	ctx := context.Background()

	first, err := s.clientFor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.clientFor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first != again {
		t.Fatal("unchanged settings must keep the built client")
	}
	if err := st.Set(ctx, settings.KeyACF, settings.ACF{UserAgent: "UA/2"}); err != nil {
		t.Fatal(err)
	}
	third, err := s.clientFor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("a changed user agent must rebuild the client (the clearance is UA-bound)")
	}

	// the browser panel's DevTools URL reaches the cdp engine the same way
	if err := st.Set(ctx, settings.KeyBrowser, settings.Browser{RemoteURL: "http://127.0.0.1:9222"}); err != nil {
		t.Fatal(err)
	}
	fourth, err := s.clientFor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fourth == third {
		t.Fatal("a changed DevTools endpoint must rebuild the client")
	}
}

// Solve writes its state into the atlas database: a host the solver touched
// shows up in the store, which is the whole point of the PostgresStore.
func TestServiceSolvePersistsToDatabase(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__cf_bm", Value: "bm-token", Path: "/"})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>clean page</body></html>")
	}))
	defer srv.Close()

	s := &Service{Pool: d.Pool, Settings: st}
	if _, err := s.Solve(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	// the fetcher persisted the cookie jar under the httptest host
	cks, err := s.Cookies(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cks {
		if c.Name == "__cf_bm" && c.Value == "bm-token" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the solver's cookies must land in the atlas database, got %+v", cks)
	}
	sites, err := s.Sites(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = sites // no clearance was set (no challenge), but the query must work over the same pool
}
