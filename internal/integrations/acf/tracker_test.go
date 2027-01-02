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

// The tracker adapter's contract: a solve leaves the host's cookies and the
// UA-bound clearance behind, and SolveTracker hands both back — the cookies
// the tracker session sends on every request, the agent the clearance was
// solved under.
func TestTrackerSolverCarriesCookiesAndBoundUA(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	var seenUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = r.Header.Get("User-Agent")
		http.SetCookie(w, &http.Cookie{Name: "__ddg1", Value: "guard-id", Path: "/"})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>clean page</body></html>")
	}))
	defer srv.Close()

	if err := st.Set(context.Background(), settings.KeyACF, settings.ACF{UserAgent: "UA/2"}); err != nil {
		t.Fatal(err)
	}
	s := &Service{Pool: d.Pool, Settings: st}
	sol, err := NewTrackerSolver(s).Solve(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("solve: %v", err)
	}
	if sol.UA != "UA/2" {
		t.Fatalf("the solution must carry the agent the clearance is bound to, got %q (the solver fetched with %q)", sol.UA, seenUA)
	}
	if seenUA != "UA/2" {
		t.Fatalf("the client must fetch with the configured agent, got %q", seenUA)
	}
	found := false
	for _, c := range sol.Cookies {
		if c.Name == "__ddg1" && c.Value == "guard-id" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the host's stored cookies must ride in the solution, got %+v", sol.Cookies)
	}
}

// A challenge that stands against the whole engine chain must not hand the
// tracker an empty solution: the adapter names it, the way the tracker's own
// error would only say the site demanded a challenge. The attempts log —
// the read side of acf_attempts — records the engines that took a run at it.
func TestTrackerSolverNamesAStandingChallenge(t *testing.T) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// a Cloudflare interstitial the way Detect reads one: the server
		// header, the "just a moment" title and the challenge-platform script
		// path — without the cloudflare signal Detect calls a 403 an error page
		// and the engine chain never runs
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body><h1>Just a moment...</h1><script src="/cdn-cgi/challenge-platform/h/b/scripts/x/"></script></body></html>`)
	}))
	defer srv.Close()

	s := &Service{Pool: d.Pool, Settings: st}
	_, err := NewTrackerSolver(s).Solve(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("a standing challenge with nothing stored must not pass as a solution")
	}
	if !strings.Contains(err.Error(), "still standing") {
		t.Fatalf("the error must name the standing challenge, got: %v", err)
	}
	atts, err := s.Attempts(context.Background(), srv.URL, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(atts) == 0 {
		t.Fatal("the engine chain must have logged its attempts")
	}
}
