package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// stubSolver stands in for internal/integrations/acf the way fakeRenderer
// stands in for the browser: it counts calls and answers from a script, so a
// test can see exactly when the escalation ladder reached acf and what it came
// back with.
type stubSolver struct {
	calls  atomic.Int32
	body   string
	ctype  string
	status int // 0 → 200: the status the solver's final page answered with
	err    error
	avail  *bool // nil → available
	engine string
}

func (s *stubSolver) Solve(ctx context.Context, rawURL string) (*Solved, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	ct := s.ctype
	if ct == "" {
		ct = "text/html"
	}
	eng := s.engine
	if eng == "" {
		eng = "goja"
	}
	st := s.status
	if st == 0 {
		st = 200
	}
	return &Solved{FinalURL: rawURL, Status: st, ContentType: ct, Body: []byte(s.body), Cleared: true, Engine: eng}, nil
}

func (s *stubSolver) Available(ctx context.Context) bool {
	if s.avail == nil {
		return true
	}
	return *s.avail
}

// A Cloudflare interstitial in front of a page: the ladder hands it to acf
// before the browser, the host learns the method, and the next visit goes
// straight through the solver.
func TestChallengeGoesThroughACF(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	var live atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		live.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body>Checking your browser</body></html>`)
	}))
	defer site.Close()
	sv := &stubSolver{body: "<html><body>the real page behind the wall</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "acf" || p.Engine != "goja" || !strings.Contains(p.Body, "real page") {
		t.Fatalf("a challenge shell must escalate to acf, got via=%s engine=%s body=%q err=%v", p.Via, p.Engine, p.Body, err)
	}
	if !p.Cleared {
		t.Fatal("a solved page must carry the solver's clearance flag")
	}
	if live.Load() != 1 || sv.calls.Load() != 1 {
		t.Fatalf("first fetch: live=%d solver=%d, want 1/1", live.Load(), sv.calls.Load())
	}

	// the method that worked is remembered: the second fetch goes straight to
	// the solver, and the live site is never touched again
	p2, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p2.Via != "acf" || !p2.Learned {
		t.Fatalf("second fetch must reuse acf, got via=%s learned=%v err=%v", p2.Via, p2.Learned, err)
	}
	if sv.calls.Load() != 2 || live.Load() != 1 {
		t.Fatalf("second fetch: solver=%d live=%d, want 2/1", sv.calls.Load(), live.Load())
	}
}

// The DataDome shape: a bare 403 with no challenge text at all. acf is the
// first solver the ladder tries — the browser stays behind it.
func TestBare403TriesACFBeforeBrowser(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	sv := &stubSolver{body: "<html><body>cleared by acf</body></html>"}
	fr := &fakeRenderer{body: "<html><body>browser page</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "acf" || !strings.Contains(p.Body, "cleared by acf") {
		t.Fatalf("a bare 403 must reach acf before the browser, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if sv.calls.Load() != 1 || fr.calls.Load() != 0 {
		t.Fatalf("solver=%d browser=%d, want 1/0", sv.calls.Load(), fr.calls.Load())
	}
}

// acf fails (its engines found no clearance): the ladder must not die with it —
// the browser still gets its chance.
func TestACFFailureFallsThroughToBrowser(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	sv := &stubSolver{err: errors.New("goja: no clearance")}
	fr := &fakeRenderer{body: "<html><body>browser got it</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "browser" || !strings.Contains(p.Body, "browser got it") {
		t.Fatalf("a failed solver must fall through to the browser, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if sv.calls.Load() != 1 || fr.calls.Load() != 1 {
		t.Fatalf("solver=%d browser=%d, want 1/1", sv.calls.Load(), fr.calls.Load())
	}
}

// acf came back with another shell: it did not pass, and the wall note must
// name it among the doors already knocked on.
func TestACFShellNamesItselfInTheWallNote(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.NotFound(w, nil) // a snapshot must not answer what acf or the browser can
	}))
	defer archive.Close()
	sv := &stubSolver{body: `<html><head><title>Just a moment...</title></head></html>`}
	fr := &fakeRenderer{body: `<html><head><title>Just a moment...</title></head></html>`}
	// every archive leg answers 404 from the same stub: the wall note is reached
	// without the real arquivo.pt or Common Crawl joining the walk
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv, Browser: fr,
		ArchiveBase: archive.URL, ArquivoBase: archive.URL,
		CommonCrawlIndexBase: archive.URL, CommonCrawlDataBase: archive.URL}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil {
		t.Fatalf("the wall page itself comes back: %v", err)
	}
	if p.WallNote == "" || !strings.Contains(p.WallNote, "acf came back with another challenge shell") {
		t.Fatalf("the wall note must name acf's dead end, got %q", p.WallNote)
	}
	if !strings.Contains(p.WallNote, "the browser could not pass the wall either") || !strings.Contains(p.WallNote, "no archived snapshot found") {
		t.Fatalf("the wall note must name the rest of the ladder, got %q", p.WallNote)
	}
}

// A rung result with a non-2xx status is still blocked, markers or not: the
// solver came back with the wall's own 429 (no challenge text at all), and the
// ladder must keep climbing instead of returning it as the answer.
func TestACFNon2xxRungIsStillBlocked(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	sv := &stubSolver{body: "<html>Too Many Requests</html>", status: 429}
	fr := &fakeRenderer{body: "<html><body>browser got it</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "browser" || !strings.Contains(p.Body, "browser got it") {
		t.Fatalf("a non-2xx solver answer must fall through to the browser, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if sv.calls.Load() != 1 || fr.calls.Load() != 1 {
		t.Fatalf("solver=%d browser=%d, want 1/1", sv.calls.Load(), fr.calls.Load())
	}
}

// render=acf is the explicit lane: the solver answers, and a solver that is
// not wired (or disabled) is a straight honest error — not a silent fallthrough.
func TestExplicitACFMode(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	sv := &stubSolver{body: "<html><body>solved by acf</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv}

	p, err := f.Fetch(context.Background(), "https://example.com/item", "acf", "", 0)
	if err != nil || p.Via != "acf" || !strings.Contains(p.Body, "solved by acf") {
		t.Fatalf("render=acf must go through the solver, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}

	// not wired
	bare := &Fetcher{Settings: st, AllowPrivate: true}
	if _, err := bare.Fetch(context.Background(), "https://example.com/item", "acf", "", 0); err == nil || !strings.Contains(err.Error(), "acf") {
		t.Fatalf("an unwired solver must be an honest error, got %v", err)
	}

	// wired but disabled
	off := false
	sv.avail = &off
	if _, err := f.Fetch(context.Background(), "https://example.com/item", "acf", "", 0); err == nil || !strings.Contains(err.Error(), "acf") {
		t.Fatalf("a disabled solver must be an honest error, got %v", err)
	}

	// and the auto ladder skips it entirely
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	fr := &fakeRenderer{body: "<html><body>browser page</body></html>"}
	f2 := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv, Browser: fr}
	p, err = f2.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "browser" {
		t.Fatalf("a disabled solver must step aside for the browser, got via=%s err=%v", p.Via, err)
	}
	if sv.calls.Load() != 1 { // the one call is the explicit lane above
		t.Fatalf("a disabled solver must not be called, got %d", sv.calls.Load())
	}
}

// What the solver brings back is decoded like any other body: a windows-1251
// page through acf must arrive readable, not as replacement characters.
func TestACFBodyDecoded(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	// "<html><body>Привет</body></html>" in windows-1251 (П = 0xcf, р…т = 0xf0…0xf2)
	raw := []byte("<html><body>\xcf\xf0\xe8\xe2\xe5\xf2</body></html>")
	sv := &stubSolver{ctype: "text/html; charset=windows-1251", body: string(raw)}
	f := &Fetcher{Settings: st, AllowPrivate: true, Solver: sv}

	p, err := f.Fetch(context.Background(), "https://example.com/item", "acf", "", 0)
	if err != nil {
		t.Fatalf("solve: %v", err)
	}
	if !strings.Contains(p.Body, "Привет") {
		t.Fatalf("the body must be charset-decoded, got %q", p.Body)
	}
}
