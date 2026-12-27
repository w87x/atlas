package flaresolverr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// All tests run against an httptest fake of the /v1 endpoint; nothing here
// reaches a real FlareSolverr, a network or a proxy.

// okReply is a well-formed reply: a cf_clearance cookie and the user agent it
// was solved under.
const okReply = `{"status":"ok","message":"","solution":{"url":"https://rutracker.org/","status":200,` +
	`"cookies":[{"name":"cf_clearance","value":"clear-123","domain":"rutracker.org","path":"/"}],` +
	`"userAgent":"Mozilla/5.0 (X11; Linux x86_64) FakeUA","response":""},"startTimestamp":1,"version":"3.0.0"}`

// fakeFlare records every /v1 request body and answers with a canned reply.
// It also answers GET /health — the endpoint the zero-config probe dials —
// and counts those hits, so a test can prove how often the probe ran.
type fakeFlare struct {
	mu     sync.Mutex
	bodies []map[string]any
	health int
	status int    // HTTP status to answer with (0 → 200)
	body   string // the JSON body to answer with
}

func (f *fakeFlare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		f.mu.Lock()
		f.health++
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/v1" {
		http.NotFound(w, r)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(b, &payload); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, payload)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	w.Write([]byte(f.body))
}

func (f *fakeFlare) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.bodies...)
}

func (f *fakeFlare) healthProbes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.health
}

// newFakeService wires a Service against the fake and stores the settings
// (TimeoutSeconds 5 keeps the request payload assertable: maxTimeout 5000).
// The flaresolverr key is set, so the resolution chain stops at step 1.
func newFakeService(t *testing.T, fake *fakeFlare) (*Service, *settings.Store) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	st := settings.New(testutil.DB(t).Pool)
	if err := st.Set(context.Background(), settings.KeyFlaresolverr, settings.FlareSolverr{
		URL: srv.URL, AllowPrivate: true, TimeoutSeconds: 5,
	}); err != nil {
		t.Fatal(err)
	}
	return &Service{Settings: st}, st
}

// newBareService builds a Service over a store with no flaresolverr key and
// points the zero-config probe at probeURL, so the probe is hermetic: a live
// fake stands in for the default bind, a closed server for a refused one.
func newBareService(t *testing.T, probeURL string) (*Service, *settings.Store) {
	t.Helper()
	st := settings.New(testutil.DB(t).Pool)
	return &Service{Settings: st, ProbeURL: probeURL}, st
}

// closedServer returns the URL of an httptest server that has just been
// shut down: nothing listens there anymore.
func closedServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

// The request must carry the documented request.get shape: the absolute URL,
// the deadline in milliseconds and returnOnlyCookies, so the solve is one
// small JSON round trip, not a browser dump.
func TestSolveSendsRequestGetShape(t *testing.T) {
	fake := &fakeFlare{body: okReply}
	svc, _ := newFakeService(t, fake)
	target := "https://rutracker.org/forum/tracker.php?nm=ubuntu"
	sol, err := svc.Solve(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("want exactly 1 request, got %d", n)
	}
	if len(sol.Cookies) != 1 || sol.Cookies[0].Name != "cf_clearance" || sol.Cookies[0].Value != "clear-123" {
		t.Fatalf("cookies not parsed: %+v", sol.Cookies)
	}
	if sol.UA != "Mozilla/5.0 (X11; Linux x86_64) FakeUA" {
		t.Fatalf("user agent not parsed: %q", sol.UA)
	}
}

// The payload fields are asserted here separately from the parse above, so a
// failure names the exact field that went wrong.
func TestSolvePayloadFields(t *testing.T) {
	fake := &fakeFlare{body: okReply}
	svc, _ := newFakeService(t, fake)
	target := "https://rutracker.org/forum/tracker.php?nm=ubuntu"
	if _, err := svc.Solve(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("want exactly 1 request, got %d", len(reqs))
	}
	req := reqs[0]
	if req["cmd"] != "request.get" {
		t.Fatalf("cmd must be request.get, got %v", req["cmd"])
	}
	if req["url"] != target {
		t.Fatalf("the absolute target URL must be sent, got %v", req["url"])
	}
	if req["maxTimeout"] != float64(5000) {
		t.Fatalf("maxTimeout must be the configured timeout in ms (5000), got %v", req["maxTimeout"])
	}
	if req["returnOnlyCookies"] != true {
		t.Fatalf("returnOnlyCookies must be true, got %v", req["returnOnlyCookies"])
	}
}

// An unset timeout must reach FlareSolverr as the default 60 s in ms.
func TestSolveDefaultMaxTimeout(t *testing.T) {
	fake := &fakeFlare{body: okReply}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	st := settings.New(testutil.DB(t).Pool)
	if err := st.Set(context.Background(), settings.KeyFlaresolverr, settings.FlareSolverr{
		URL: srv.URL, AllowPrivate: true, // TimeoutSeconds left at 0 → the default
	}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Settings: st}
	if _, err := svc.Solve(context.Background(), "https://rutracker.org/"); err != nil {
		t.Fatal(err)
	}
	if got := fake.requests()[0]["maxTimeout"]; got != float64(60000) {
		t.Fatalf("default maxTimeout must be 60000 ms, got %v", got)
	}
}

// status "error" with a message is a failed solve; the message must surface.
func TestSolveErrorStatusCarriesMessage(t *testing.T) {
	svc, _ := newFakeService(t, &fakeFlare{body: `{"status":"error","message":"Bad URL"}`})
	_, err := svc.Solve(context.Background(), "https://rutracker.org/")
	if err == nil || !strings.Contains(err.Error(), "Bad URL") {
		t.Fatalf("the FlareSolverr message must surface, got %v", err)
	}
}

// Nothing resolved — no explicit key, no web key, and a refused probe of
// the (injected) default bind — means the solver is off.
func TestSolveNotConfigured(t *testing.T) {
	svc, st := newBareService(t, closedServer(t))
	if err := st.Set(context.Background(), settings.KeyWeb, settings.Web{}); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Solve(context.Background(), "https://rutracker.org/")
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("want the not-configured error, got %v", err)
	}
	if svc.Configured(context.Background()) {
		t.Fatal("nothing resolved, so Configured must report false")
	}
}

// The resolution chain, step by step. Step 1: the explicit flaresolverr key
// wins over the web key and the probe.
func TestConfigChainExplicitKeyWins(t *testing.T) {
	explicit := &fakeFlare{body: okReply}
	svc, st := newBareService(t, closedServer(t))
	if err := st.Set(context.Background(), settings.KeyFlaresolverr, settings.FlareSolverr{
		URL: newFakeURL(t, explicit), AllowPrivate: true, TimeoutSeconds: 5,
	}); err != nil {
		t.Fatal(err)
	}
	other := &fakeFlare{body: okReply}
	if err := st.Set(context.Background(), settings.KeyWeb, settings.Web{
		FlareSolverrURL: newFakeURL(t, other), AllowPrivate: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Solve(context.Background(), "https://rutracker.org/"); err != nil {
		t.Fatal(err)
	}
	if n := len(explicit.requests()); n != 1 {
		t.Fatalf("the explicit key must be used, got %d solve requests", n)
	}
	if n := len(other.requests()); n != 0 {
		t.Fatalf("the web key must not be reached when the explicit key is set, got %d solve requests", n)
	}
}

// Step 2: with an empty flaresolverr key, the web key answers — the web
// fetcher panel is where the user may have already entered the URL.
func TestConfigChainFallsBackToWebKey(t *testing.T) {
	web := &fakeFlare{body: okReply}
	svc, st := newBareService(t, closedServer(t)) // a probe would find nothing
	if err := st.Set(context.Background(), settings.KeyWeb, settings.Web{
		FlareSolverrURL: newFakeURL(t, web), AllowPrivate: true,
	}); err != nil {
		t.Fatal(err)
	}
	sol, err := svc.Solve(context.Background(), "https://rutracker.org/")
	if err != nil {
		t.Fatal(err)
	}
	if len(sol.Cookies) != 1 {
		t.Fatalf("the solve must run against the web-key URL: %+v", sol)
	}
	if n := len(web.requests()); n != 1 {
		t.Fatalf("want exactly 1 solve request through the web key, got %d", n)
	}
	if !svc.Configured(context.Background()) {
		t.Fatal("the web key resolved, so Configured must report true")
	}
}

// Step 3: with both keys empty, the zero-config probe of the default bind
// runs once, and the solve goes to the bind it found. A user who just runs
// the FlareSolverr container gets a working solver without configuring
// anything — the same behavior the web fetcher has.
func TestConfigChainProbesDefaultBind(t *testing.T) {
	bind := &fakeFlare{body: okReply}
	svc, st := newBareService(t, newFakeURL(t, bind))
	if err := st.Set(context.Background(), settings.KeyWeb, settings.Web{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Solve(context.Background(), "https://rutracker.org/"); err != nil {
		t.Fatal(err)
	}
	if n := bind.healthProbes(); n != 1 {
		t.Fatalf("want exactly 1 health probe, got %d", n)
	}
	if n := len(bind.requests()); n != 1 {
		t.Fatalf("the solve must run against the probed bind, got %d solve requests", n)
	}
	if !svc.Configured(context.Background()) {
		t.Fatal("the probe found the bind, so Configured must report true")
	}
	// The found bind and the solved host are both remembered: no further
	// probe, no further browser.
	if _, err := svc.Solve(context.Background(), "https://rutracker.org/forum/tracker.php"); err != nil {
		t.Fatal(err)
	}
	if n := bind.healthProbes(); n != 1 {
		t.Fatalf("the probe result must be trusted, got %d probes", n)
	}
	if n := len(bind.requests()); n != 1 {
		t.Fatalf("a recent solution of the host must be reused, got %d solve requests", n)
	}
}

// newFakeURL stands up an httptest server for a fake and returns its URL.
func newFakeURL(t *testing.T, fake *fakeFlare) string {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return srv.URL
}

// Cookies without a user agent (and the reverse) break the README contract,
// so each is a failure, not a partial success.
func TestSolveWithoutCookiesOrUAFails(t *testing.T) {
	noCookies := `{"status":"ok","message":"","solution":{"url":"x","status":200,"cookies":[],` +
		`"userAgent":"Mozilla/5.0 FakeUA","response":""}}`
	noUA := `{"status":"ok","message":"","solution":{"url":"x","status":200,` +
		`"cookies":[{"name":"cf_clearance","value":"clear-123"}],"userAgent":"","response":""}}`
	for name, body := range map[string]string{"no cookies": noCookies, "no user agent": noUA} {
		svc, _ := newFakeService(t, &fakeFlare{body: body})
		_, err := svc.Solve(context.Background(), "https://rutracker.org/")
		if err == nil {
			t.Fatalf("%s: want a failure, got a solution", name)
		}
		if !strings.Contains(err.Error(), "FlareSolverr") {
			t.Fatalf("%s: the error must name the integration: %v", name, err)
		}
	}
}

// A dead endpoint is a transport error, and the error must say where it
// failed to connect.
func TestSolveTransportError(t *testing.T) {
	srv := httptest.NewServer(&fakeFlare{body: okReply})
	url := srv.URL
	srv.Close() // nothing listens anymore
	st := settings.New(testutil.DB(t).Pool)
	if err := st.Set(context.Background(), settings.KeyFlaresolverr, settings.FlareSolverr{
		URL: url, AllowPrivate: true, TimeoutSeconds: 2,
	}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Settings: st}
	_, err := svc.Solve(context.Background(), "https://rutracker.org/")
	if err == nil || !strings.Contains(err.Error(), "reaching FlareSolverr") {
		t.Fatalf("want a transport error, got %v", err)
	}
}

// A browser per solve is memory-heavy: concurrent solves of the same host
// must queue behind one another and reuse the finished solution, and a
// shortly-following solve of the same host hits the short-term cache.
// A different host solves separately.
func TestSolveSingleFlightAndCache(t *testing.T) {
	fake := &fakeFlare{body: okReply}
	svc, _ := newFakeService(t, fake)

	var wg sync.WaitGroup
	sols := make(chan Solution, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sol, err := svc.Solve(context.Background(), "https://rutracker.org/forum/tracker.php")
			if err != nil {
				errs <- err
				return
			}
			sols <- sol
		}()
	}
	wg.Wait()
	close(sols)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for sol := range sols {
		if len(sol.Cookies) != 1 || sol.UA == "" {
			t.Fatalf("every waiter must get the full solution, got %+v", sol)
		}
	}
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("concurrent solves must start exactly 1 browser, got %d requests", n)
	}

	// The cache serves a repeat solve of the same host without a browser.
	if _, err := svc.Solve(context.Background(), "https://rutracker.org/forum/dl.php?t=1"); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.requests()); n != 1 {
		t.Fatalf("a recent solution of the host must be reused, got %d requests", n)
	}

	// A different host is a different clearance: it must be solved on its own.
	if _, err := svc.Solve(context.Background(), "https://mirror.example.org/forum/"); err != nil {
		t.Fatal(err)
	}
	reqs := fake.requests()
	if len(reqs) != 2 {
		t.Fatalf("a second host must be solved separately, got %d requests", len(reqs))
	}
	if reqs[1]["url"] != "https://mirror.example.org/forum/" {
		t.Fatalf("the second host must be sent as its own URL, got %v", reqs[1]["url"])
	}
}
