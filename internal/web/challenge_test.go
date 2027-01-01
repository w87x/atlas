package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// fakeRenderer stands in for the real browser: it counts calls and answers from a script, so a
// test can see exactly when the escalation ladder reached the browser and what it came back with.
type fakeRenderer struct {
	calls atomic.Int32
	body  string
	err   error
}

func (f *fakeRenderer) Render(ctx context.Context, rawURL, waitSelector string, wait time.Duration) (string, error) {
	f.calls.Add(1)
	return f.body, f.err
}

func (f *fakeRenderer) Available() bool { return true }

// The Akamai shape: a bare 403 with no challenge text at all. The browser is the one client that
// looks like a person — it must get its chance before the archive answers for the live site, and
// the host must learn the method that worked.
func TestBare403TriesTheBrowserBeforeArchive(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	var live, archived atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		live.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		archived.Add(1)
		http.NotFound(w, nil) // a snapshot must not answer what the browser can
	}))
	defer archive.Close()
	fr := &fakeRenderer{body: "<html><body>the real page, fetched like a person</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: archive.URL, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "browser" || !strings.Contains(p.Body, "fetched like a person") {
		t.Fatalf("a bare 403 must escalate to the browser, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if fr.calls.Load() != 1 || live.Load() != 1 || archived.Load() != 0 {
		t.Fatalf("first fetch: browser=%d live=%d archive=%d, want 1/1/0", fr.calls.Load(), live.Load(), archived.Load())
	}

	// the method that worked is remembered: the second fetch goes straight to the browser
	p2, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p2.Via != "browser" || !p2.Learned {
		t.Fatalf("the browser method must be learned, got %+v %v", p2, err)
	}
	if live.Load() != 1 {
		t.Fatalf("a learned browser host must not be curled again, live=%d", live.Load())
	}
}

// The 200 shell: a robot-check page answering 2xx is a block, not a page — the browser is tried.
func TestChallengeAt200EscalatesToTheBrowser(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><title>Just a moment...</title></head><body>Checking your browser before you continue.</body></html>")
	}))
	defer site.Close()
	fr := &fakeRenderer{body: "<html><body>the content behind the shell</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/page", "auto", "", 0)
	if err != nil || p.Via != "browser" || !strings.Contains(p.Body, "behind the shell") {
		t.Fatalf("a 2xx shell must escalate to the browser, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if fr.calls.Load() != 1 {
		t.Fatalf("the browser must have been tried exactly once, got %d", fr.calls.Load())
	}
}

// When the browser also comes back with a shell, the archive answers — the ladder ends where it
// always did, just one honest browser attempt later.
func TestBrowserStillBlockedFallsToArchive(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html>Access Denied</html>")
	}))
	defer site.Close()
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/web/latest/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>the page as the archive remembers it</body></html>")
	}))
	defer archive.Close()
	fr := &fakeRenderer{body: "<html><body>Please verify you are human by completing the check below.</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, ArchiveBase: archive.URL, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/item", "auto", "", 0)
	if err != nil || p.Via != "archive" || !strings.Contains(p.Body, "archive remembers it") {
		t.Fatalf("an unpassable wall must still reach the archive, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if fr.calls.Load() != 1 {
		t.Fatalf("the browser must have been tried once before the archive, got %d", fr.calls.Load())
	}
}

// The other edge of the strictness knife: a real page served behind Cloudflare, with a captcha in
// its contact form, is CONTENT. The loose words ("cloudflare", "captcha") must not send it up the
// ladder — that judged a good browser render as still blocked and threw it away.
func TestCloudflareServedContentIsNotAChallenge(t *testing.T) {
	st := settings.New(testutil.DB(t).Pool)
	page := `<html><head><script src="/cdn-cgi/scripts/5c5776/cloudflare-static/rocket-loader.js"></script>
<title>Widgets</title></head><body><h1>Widgets for sale</h1><p>Copper widget, 3 units in stock, 12.50 each.</p>
<form action="/contact">Leave a message and solve the captcha: <input name="captcha"></form>
</body></html>`
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	}))
	defer site.Close()
	fr := &fakeRenderer{body: "<html><body>should never be reached</body></html>"}
	f := &Fetcher{Settings: st, AllowPrivate: true, Browser: fr}

	p, err := f.Fetch(context.Background(), site.URL+"/catalog", "auto", "", 0)
	if err != nil || p.Via != "http" || !strings.Contains(p.Body, "Copper widget") {
		t.Fatalf("a Cloudflare-served page is content, got via=%s body=%q err=%v", p.Via, p.Body, err)
	}
	if fr.calls.Load() != 0 {
		t.Fatalf("the browser must not be woken for a page that served fine, got %d calls", fr.calls.Load())
	}
}

// The vendor walls the acf solver knows: Qrator's captcha form (Avito and
// friends) and DDoS-Guard's challenge paths must read as challenges at the
// marker level, so a 200 shell of either kind still climbs the ladder.
func TestVendorWallMarkersCountAsChallenges(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"qrator form", `<html><body><form class="js-firewall-form" action="/web/5/firewallCaptcha/verify"></form></body></html>`},
		{"qrator block page", `<html><head><title>Доступ ограничен: проблема с IP</title></head><body>captcha_solved=1</body></html>`},
		{"ddos-guard", `<html><head><script src="/.well-known/ddos-guard/id/4f3a"></script><script src="https://check.ddos-guard.net/check.js"></script></head><body>checking</body></html>`},
	} {
		if !LooksLikeChallenge(tc.body) {
			t.Errorf("%s must count as a challenge: %q", tc.name, tc.body)
		}
	}
	// and the negative edge: prose naming the vendors is not the wall — the
	// markers are the beacons every real shell must carry, not the brand names
	if LooksLikeChallenge(`<html><body><p>Our site stays up behind ddos-guard protection and a Qrator-style firewall.</p></body></html>`) {
		t.Error("prose mentioning the vendors must not count as a challenge")
	}
}
