package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// flareStub stands in for a real FlareSolverr: /health answers OK, /v1 answers the solution wire
// shape. healthy=false makes it answer 500 — a solver that is down.
type flareStub struct {
	health  atomic.Int32
	solved  atomic.Int32
	body    string
	healthy bool
	url     string
}

func newFlareStub(t *testing.T, body string) *flareStub {
	t.Helper()
	fs := &flareStub{body: body, healthy: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			fs.health.Add(1)
			if !fs.healthy {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, "OK")
		case "/v1":
			fs.solved.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"status":"ok","message":"","solution":{"url":"%s","status":200,"response":%q}}`, r.Host, fs.body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	fs.url = srv.URL
	return fs
}

// A walled site (the bare 403 shape) with no setting, no browser and a dead archive is solved by
// an auto-detected FlareSolverr on its default bind: the container runs, Atlas finds it, the wall
// falls. The host then learns flare and skips the doomed plain fetch.
func TestAutoDetectedFlareSolvesTheWall(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	var live atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		live.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html><body>Access Denied</body></html>")
	}))
	defer site.Close()
	deadArchive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer deadArchive.Close()
	fs := newFlareStub(t, "<html><body>the real page through the wall</body></html>")
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: deadArchive.URL, FlareProbeURL: fs.url}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "flare" || !strings.Contains(p.Body, "through the wall") {
		t.Fatalf("the wall must be solved by the auto-detected solver, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if fs.health.Load() != 1 || fs.solved.Load() != 1 {
		t.Fatalf("one probe and one solve expected, got health=%d solved=%d", fs.health.Load(), fs.solved.Load())
	}

	// the second fetch is learned: straight to flare, no more plain fetches of the walled host
	p2, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p2.Via != "flare" || !p2.Learned {
		t.Fatalf("flare must be learned for this host, got %+v %v", p2, err)
	}
	if live.Load() != 1 {
		t.Fatalf("the walled host must not be curled again, live=%d", live.Load())
	}
	if fs.health.Load() != 1 {
		t.Fatalf("the probe must be cached, health=%d", fs.health.Load())
	}
}

// render=flare is the explicit lane: the caller names the solver and gets its page; a solver that
// is neither configured nor running is a straight honest error naming the setting and the default.
func TestFlareModeForcesTheSolver(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	fs := newFlareStub(t, "<html><body>served by the solver</body></html>")
	f := &Fetcher{Settings: st, AllowPrivate: true, FlareProbeURL: fs.url}

	p, err := f.Fetch(context.Background(), "https://walled.example/page", "flare", "", 0)
	if err != nil || p.Via != "flare" || !strings.Contains(p.Body, "served by the solver") {
		t.Fatalf("render=flare must go through the solver, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
}

func TestFlareModeWithoutASolverErrorsHonestly(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	fs := newFlareStub(t, "")
	fs.healthy = false // probes answer 500: nothing healthy on the default bind
	f := &Fetcher{Settings: st, AllowPrivate: true, FlareProbeURL: fs.url}

	_, err := f.Fetch(context.Background(), "https://walled.example/page", "flare", "", 0)
	if err == nil || !strings.Contains(err.Error(), "Settings") {
		t.Fatalf("flare without a solver must name the setting, got: %v", err)
	}
}

// When nothing helps — no solver, no browser, no snapshot — the wall page comes back with its
// dead end named, so the caller knows this is a wall and not bad luck to be retried.
func TestTheWallIsNamedWhenNothingHelps(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html><body>Access Denied</body></html>")
	}))
	defer site.Close()
	deadArchive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer deadArchive.Close()
	fs := newFlareStub(t, "")
	fs.healthy = false
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: deadArchive.URL, FlareProbeURL: fs.url}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.WallNote == "" {
		t.Fatalf("the standing wall must be named, got err=%v note=%q", err, p.WallNote)
	}
	for _, want := range []string{"anti-bot wall", "FlareSolverr not configured", "no browser", "no archived snapshot", "Do not retry"} {
		if !strings.Contains(p.WallNote, want) {
			t.Errorf("the wall note must say %q, got: %s", want, p.WallNote)
		}
	}
	if !strings.Contains(p.Body, "Access Denied") {
		t.Error("the live wall page itself must still come back")
	}
}

// A solver that answers with another challenge shell has not solved anything: the ladder treats it
// as one more failed attempt and falls to the browser.
func TestFlareShellDoesNotCountAsSolved(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html><body>Access Denied</body></html>")
	}))
	defer site.Close()
	fs := newFlareStub(t, "<html><title>Just a moment...</title><body>Checking your browser before you continue.</body></html>")
	fr := &fakeRenderer{body: "<html><body>the page the browser passed</body></html>"}
	deadArchive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer deadArchive.Close()
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: deadArchive.URL, FlareProbeURL: fs.url, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "browser" || !strings.Contains(p.Body, "browser passed") {
		t.Fatalf("a shell from the solver must fall to the browser, got via=%s err=%v", p.Via, err)
	}
	if fs.solved.Load() != 1 || fr.calls.Load() != 1 {
		t.Fatalf("one solve then one browser attempt expected, got solved=%d browser=%d", fs.solved.Load(), fr.calls.Load())
	}
}
