package watchpage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// ── tool-level fixture ──────────────────────────────────────────────────────

// newToolFixture wires the registered watch_* tools around the service fixture.
func newToolFixture(t *testing.T) (*fixture, *tools.Registry) {
	t.Helper()
	f := newFixture(t)
	reg := tools.NewRegistry(f.d.Pool)
	RegisterTools(reg, f.svc)
	return f, reg
}

func call(t *testing.T, reg *tools.Registry, name string, args any) (string, error) {
	t.Helper()
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q was not registered", name)
	}
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tl.Run(context.Background(), &tools.Env{Agent: "t"}, b)
	if err != nil {
		return "", err
	}
	// The registered set must expose the risk conventions: reads read,
	// local writes write and are armed.
	switch name {
	case "watch_read_page", "watch_remove":
		if tl.Risk != tools.RiskWrite || !tl.Auto {
			t.Errorf("%s: risk = %v (auto %v), want an armed local write", name, tl.Risk, tl.Auto)
		}
	case "watch_list", "watch_check":
		if tl.Risk != tools.RiskRead {
			t.Errorf("%s: risk = %v, want read", name, tl.Risk)
		}
	}
	return out, nil
}

func mustCall(t *testing.T, reg *tools.Registry, name string, args any) string {
	t.Helper()
	out, err := call(t, reg, name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// hostPath is the address a watch's reports name it by, built by hand so
// goldens do not lean on watchRef.
func hostPath(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host + u.Path
}

// ── watch_read_page ──────────────────────────────────────────────────────────────

func TestWatchPageToolBaselinesImmediately(t *testing.T) {
	f, reg := newToolFixture(t)
	const pageURL = "/y"
	out := mustCall(t, reg, "watch_read_page", map[string]any{
		"url": f.url(pageURL), "extract": priceExtract, "label": "Guitar", "interval_minutes": 3,
	})
	want := fmt.Sprintf("Now watching %s (id 1, every 5 min). Baseline value: %q — changes from here will be reported.",
		f.url(pageURL), "$649")
	if out != want {
		t.Errorf("watch_read_page output:\n%s\nwant:\n%s", out, want)
	}
	row := f.watchOf(f.url(pageURL))
	if row.LastHash == "" || row.LastValue != "$649" || row.LastChecked == nil {
		t.Errorf("row = %+v, want the baseline recorded on add", row)
	}
}

func TestWatchPageToolBaselineFailureIsKept(t *testing.T) {
	f, reg := newToolFixture(t)
	f.setStatus(http.StatusForbidden)
	out := mustCall(t, reg, "watch_read_page", map[string]any{"url": f.url("/denied"), "extract": priceExtract})
	want := fmt.Sprintf("Now watching %s (id 1, every 30 min). First check failed: HTTP 403 — errors never alert, but value changes after it recovers do.",
		f.url("/denied"))
	if out != want {
		t.Errorf("watch_read_page output = %q, want %q", out, want)
	}
	if row := f.watchOf(f.url("/denied")); row.LastValue != "error: HTTP 403" {
		t.Errorf("row value = %q, want the recorded error state", row.LastValue)
	}
}

func TestWatchPageToolUpdatesByURL(t *testing.T) {
	f, reg := newToolFixture(t)
	const pageURL = "/edit"
	rawURL := f.url(pageURL)
	mustCall(t, reg, "watch_read_page", map[string]any{"url": rawURL, "extract": priceExtract, "label": "Guitar"})

	// Partial edit: label and interval change, extract keeps, baseline stays.
	out := mustCall(t, reg, "watch_read_page", map[string]any{"url": rawURL, "label": "SG price", "interval_minutes": 45})
	want := fmt.Sprintf("Updated %s (id 1, every 45 min). Baseline stays: %q.", rawURL, "$649")
	if out != want {
		t.Errorf("update output = %q, want %q", out, want)
	}

	// Extract change: the baseline is voided and re-recorded from the new
	// observation (a groupless pattern matches its whole span).
	out = mustCall(t, reg, "watch_read_page", map[string]any{"url": rawURL, "extract": `30-day return window`})
	want = fmt.Sprintf("Updated %s (id 1, every 45 min). Baseline value: %q — changes from here will be reported.",
		rawURL, "30-day return window")
	if out != want {
		t.Errorf("reset output:\n%s\nwant:\n%s", out, want)
	}
}

func TestWatchPageToolValidation(t *testing.T) {
	f, reg := newToolFixture(t)
	_, err := call(t, reg, "watch_read_page", map[string]any{"url": f.url("/x"), "extract": "([unclosed"})
	if err == nil || !strings.Contains(err.Error(), "extract pattern does not compile") {
		t.Errorf("bad regex err = %v", err)
	}
	_, err = call(t, reg, "watch_read_page", map[string]any{"url": "ftp://example.com/x"})
	if err == nil || err.Error() != "url must start with http:// or https://" {
		t.Errorf("scheme err = %v", err)
	}
}

// ── watch_list / watch_remove ───────────────────────────────────────────────

func TestWatchListToolGolden(t *testing.T) {
	f, reg := newToolFixture(t)
	if out := mustCall(t, reg, "watch_list", nil); out != "No pages are being watched yet. Add one with watch_read_page(url)." {
		t.Errorf("empty list = %q", out)
	}
	mustCall(t, reg, "watch_read_page", map[string]any{
		"url": f.url("/g"), "extract": priceExtract, "label": "Guitar", "interval_minutes": 5,
	})
	// A second, service-added watch that was never checked.
	if _, _, err := f.svc.addWatch(context.Background(), "https://example.com/manual", "Manual", "", 0); err != nil {
		t.Fatal(err)
	}

	checked := f.svc.clock().UTC().Format("2006-01-02T15:04:05Z07:00")
	want := fmt.Sprintf("Watched pages (2):\n\n"+
		"  1. Guitar (id 1, every 5 min)\n"+
		"     URL: %s\n"+
		"     Last value: %q\n"+
		"     Last checked: %s\n"+
		"  2. Manual (id 2, every 30 min)\n"+
		"     URL: https://example.com/manual\n"+
		"     Last value: not recorded yet\n"+
		"     Last checked: never",
		f.url("/g"), "$649", checked)
	if out := mustCall(t, reg, "watch_list", nil); out != want {
		t.Errorf("watch_list output:\n%s\nwant:\n%s", out, want)
	}

	if out := mustCall(t, reg, "watch_remove", map[string]any{"watch": "2"}); out != "Removed watch 2 (https://example.com/manual)." {
		t.Errorf("remove output = %q", out)
	}
	if out := mustCall(t, reg, "watch_list", nil); strings.Count(out, "URL:") != 1 {
		t.Errorf("one watch should remain:\n%s", out)
	}
	_, err := call(t, reg, "watch_remove", map[string]any{"watch": "99"})
	if err == nil || err.Error() != "watch id 99 not found" {
		t.Errorf("remove missing err = %v", err)
	}
}

// ── watch_check ─────────────────────────────────────────────────────────────

// TestWatchCheckToolReportsThePollerLine: the immediate check returns the
// same one-line diff the poller alerts with — but does not post it, so an
// on-demand check never duplicates itself into notification noise.
func TestWatchCheckToolReportsThePollerLine(t *testing.T) {
	f, reg := newToolFixture(t)
	const pageURL = "/on-demand"
	rawURL := f.url(pageURL)
	ref := hostPath(t, rawURL)
	mustCall(t, reg, "watch_read_page", map[string]any{"url": rawURL, "extract": priceExtract})

	// The watch was baselined by watch_read_page; a fresh value, checked now.
	f.setBody(productPage("In stock", "$579"))
	out := mustCall(t, reg, "watch_check", map[string]any{"watch": "1"})
	if want := fmt.Sprintf("$649 → $579 (-$70) at %s", ref); out != want {
		t.Errorf("immediate check = %q, want %q", out, want)
	}
	if n := len(f.receiver("notify")) + len(f.receiver("brief")); n != 0 {
		t.Errorf("watch_check fired %d callbacks, want 0 — the model is the messenger", n)
	}

	// Rushed twice: the second check sees an unchanged page.
	out = mustCall(t, reg, "watch_check", map[string]any{"watch": rawURL})
	if want := fmt.Sprintf("%s: unchanged (%q).", ref, "$579"); out != want {
		t.Errorf("unchanged output = %q, want %q", out, want)
	}
	// And the manual check rescheduled the row: the poller skips it.
	if err := f.svc.poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.hitCount(pageURL); got != 3 { // the watch_read_page baseline + a change check + an unchanged check
		t.Errorf("page fetched %d times, want 3", got)
	}
}

func TestWatchCheckToolBaselineLine(t *testing.T) {
	f, reg := newToolFixture(t)
	// Added through the store only — unchecked, so watch_check records
	// the baseline by ID and reports it.
	const pageURL = "/unchecked"
	if _, _, err := f.svc.addWatch(context.Background(), f.url(pageURL), "", priceExtract, 0); err != nil {
		t.Fatal(err)
	}
	out := mustCall(t, reg, "watch_check", map[string]any{"watch": "1"})
	if want := fmt.Sprintf("%s: baseline %q recorded — no alert on the first observation.",
		hostPath(t, f.url(pageURL)), "$649"); out != want {
		t.Errorf("baseline output = %q, want %q", out, want)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("baseline check notified %d times, want 0", n)
	}
}

// TestWatchCheckToolReportsErrorsQuietly: error states read as errors, in
// the tool's one-line voice.
func TestWatchCheckToolReportsErrorsQuietly(t *testing.T) {
	f, reg := newToolFixture(t)
	const pageURL = "/dead"
	mustCall(t, reg, "watch_read_page", map[string]any{"url": f.url(pageURL), "extract": priceExtract})
	f.setStatus(http.StatusNotFound)
	out := mustCall(t, reg, "watch_check", map[string]any{"watch": f.url(pageURL)})
	if want := hostPath(t, f.url(pageURL)) + ": could not be checked: HTTP 404."; out != want {
		t.Errorf("error output = %q, want %q", out, want)
	}
	if n := len(f.receiver("notify")) + len(f.receiver("brief")); n != 0 {
		t.Errorf("a failed check fired %d callbacks, want 0", n)
	}
}
