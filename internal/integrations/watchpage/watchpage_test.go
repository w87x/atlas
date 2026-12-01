package watchpage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/db"
	"atlas/internal/netguard"
	"atlas/internal/testutil"
)

// ── fixture ─────────────────────────────────────────────────────────────────

// fixture wires a service against a fresh database and a scripted page server.
// The fake runs on 127.0.0.1, so netguard is relaxed the same way the tvmaze
// fixture relaxes it; the service's clock is a movable fake.
type fixture struct {
	t   *testing.T
	d   *db.DB
	svc *Service

	srv *httptest.Server

	mu      sync.Mutex
	body    string // what the served page says
	status  int    // what it answers with
	at      time.Time
	hits    map[string]int // request count by path
	notify  []string       // "title | body" per Notify call
	briefed []string       // "subject | title | body" per Brief call
}

func (f *fixture) url(path string) string { return f.srv.URL + path }

// productPage is a realistic product page: stock label, price, and the noise
// (styles, a randomized script) the stripper must survive.
func productPage(stock, price string) string {
	return `<html><head><title>Shop</title><style>.price{color:#0a0;}</style>` +
		`<script>var fingerprint = "p049" + Math.random();</script></head>` +
		`<body><h1>Solid Guitar</h1>` +
		`<p>` + stock + ` for ` + price + `</p>` +
		`<p>Free shipping and a 30-day return window, plus enough body text that` +
		` the stripped page reads like a real product page instead of a stub.</p>` +
		`</body></html>`
}

// statusPage is a small whole-page watch target: under the diff clip length,
// so goldens can be written out by hand.
func statusPage(health string) string {
	return `<html><body><p>Status page: all systems are ` + health +
		` and healthy. Next maintenance: next quarter.</p>` +
		`<script>cache = "zz` + fmt.Sprint(time.Now().UnixNano()) + `";</script>` +
		`</body></html>`
}

func statusText(health string) string {
	return "Status page: all systems are " + health + " and healthy. Next maintenance: next quarter."
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t: t, body: productPage("In stock", "$649"), status: http.StatusOK,
		at:   time.Now().UTC().Add(2 * time.Hour).Truncate(time.Microsecond),
		hits: map[string]int{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		body, status := f.body, f.status
		f.mu.Unlock()
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(f.srv.Close)

	d := testutil.DB(t)
	svc := New(d.Pool)
	svc.allowPrivate = true
	svc.client = netguard.Client(true, fetchTimeout)
	svc.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.at
	}
	svc.Notify = func(title, body string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.notify = append(f.notify, title+" | "+body)
	}
	svc.Brief = func(subject, title, body string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.briefed = append(f.briefed, subject+" | "+title+" | "+body)
	}
	f.d = d
	f.svc = svc
	return f
}

func (f *fixture) setBody(body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body = body
}

func (f *fixture) setStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// advance moves the fixture clock and returns the new time.
func (f *fixture) advance(d time.Duration) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at = f.at.Add(d)
	return f.at
}

func (f *fixture) hitCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fixture) receiver(side string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.notify
	if side == "brief" {
		src = f.briefed
	}
	return append([]string(nil), src...)
}

// exec is a small SQL convenience for arranging rows directly.
func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

const priceExtract = `In stock for (\$[0-9,]+)`

// watchOf loads a watch row by URL for assertions.
func (f *fixture) watchOf(rawURL string) watch {
	f.t.Helper()
	w, err := f.svc.resolveWatch(context.Background(), rawURL)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

// ── baseline, then change: exactly one alert ────────────────────────────────

// TestBaselineThenChangeAlertsExactlyOnce: the first due check records the
// baseline without alerting (first-seen-settled), the row reschedules by its
// interval, and a later price change produces exactly one Notify and one
// Brief — with the one-line numeric diff — never a second one.
func TestBaselineThenChangeAlertsExactlyOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/guitar"
	w, created, err := f.svc.addWatch(ctx, f.url(pageURL), "Guitar price", priceExtract, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !created || w.IntervalMinutes != 5 || w.LastHash != "" {
		t.Fatalf("addWatch = %+v (created %v), want a fresh 5-min watch with no baseline", w, created)
	}

	base := f.advance(0) // the fixture clock is already at "now"
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.hitCount(pageURL); got != 1 {
		t.Fatalf("first sweep fetched the page %d times, want 1", got)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Fatalf("baseline check notified %d times, want 0", n)
	}
	row := f.watchOf(f.url(pageURL))
	if row.LastValue != "$649" || row.LastHash == "" || row.LastChecked == nil || !row.LastChecked.Equal(base) {
		t.Errorf("baseline row = %+v, want $649 hashed and checked at the sweep time", row)
	}

	// Not due again: the sweep before the interval must not fetch.
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.hitCount(pageURL); got != 1 {
		t.Fatalf("premature sweep fetched %d times, want the row to wait out its interval", got)
	}

	f.setBody(productPage("In stock", "$589"))
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.hitCount(pageURL); got != 2 {
		t.Fatalf("due sweep fetched %d times, want 2 total", got)
	}
	notes := f.receiver("notify")
	if len(notes) != 1 {
		t.Fatalf("change produced %d notifications, want exactly 1: %v", len(notes), notes)
	}
	want := "Page watch: Guitar price | $649 → $589 (-$60) at Guitar price"
	if notes[0] != want {
		t.Errorf("notification = %q, want %q", notes[0], want)
	}
	if briefed := f.receiver("brief"); len(briefed) != 1 || !strings.HasPrefix(briefed[0], "watch:") || !strings.HasSuffix(briefed[0], " | "+want) {
		t.Errorf("brief = %v, want the same one line with its watch subject", briefed)
	}

	// A later sweep of the same value never re-announces.
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 1 {
		t.Errorf("still-finished value notified %d times total, want 1", n)
	}
	if row := f.watchOf(f.url(pageURL)); row.LastValue != "$589" {
		t.Errorf("row value = %q, want the stored $589", row.LastValue)
	}
}

// TestUnlabeledWatchReportsByAddress: without a label, the one-line report
// names the page by host and path, as in the roadmap example.
func TestUnlabeledWatchReportsByAddress(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/no-label"
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "", priceExtract, 5); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.setBody(productPage("In stock", "$599"))
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(f.url(pageURL))
	want := fmt.Sprintf("Page watch: %s%s | $649 → $599 (-$50) at %s%s", u.Host, u.Path, u.Host, u.Path)
	if notes := f.receiver("notify"); len(notes) != 1 || notes[0] != want {
		t.Errorf("notifications = %v, want [%q]", notes, want)
	}
}

// ── whole-page watches ──────────────────────────────────────────────────────

// TestWholePageWatch: without a regex the whole stripped text is the value:
// changing only the script fingerprint stays silent (the stripper removed
// it), a real content change alerts with the clipped text diff.
func TestWholePageWatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/whole"
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "Status", "", 5); err != nil {
		t.Fatal(err)
	}
	f.setBody(statusPage("green"))
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.watchOf(f.url(pageURL))
	if row.LastValue != statusText("green") || row.LastHash == "" {
		t.Fatalf("baseline row = %+v, want the whole stripped text", row)
	}

	// Script-only churn: stripped identically, never an alert.
	f.setBody(statusPage("green"))
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Fatalf("script-only churn produced %d notifications, want 0", n)
	}

	f.setBody(statusPage("mostly green"))
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	notes := f.receiver("notify")
	if len(notes) != 1 {
		t.Fatalf("content change produced %d notifications, want 1", len(notes))
	}
	want := fmt.Sprintf("changed: '%s' → '%s' at Status", statusText("green"), statusText("mostly green"))
	if notes[0] != "Page watch: Status | "+want {
		t.Errorf("notification = %q, want the text diff", notes[0])
	}
}

// ── error states ───────────────────────────────────────────────────────────

// TestErrorStatesNeverAlert: failures record "error: …" and stay quiet —
// through repeats and through recovery. A watch out of an error re-baselines
// (only the change after a known-good value alerts), so a flapping page
// cannot spam, and a recovered page needs one more observation of a changed
// value before announcing.
func TestErrorStatesNeverAlert(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/flaky"
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "Flaky", priceExtract, 5); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.poll(ctx); err != nil { // baseline $649
		t.Fatal(err)
	}

	f.setStatus(http.StatusInternalServerError)
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if row := f.watchOf(f.url(pageURL)); row.LastValue != "error: HTTP 500" {
		t.Errorf("row value = %q, want the recorded error state", row.LastValue)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Fatalf("value→error produced %d notifications, want 0", n)
	}

	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil { // error again
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Fatalf("error→error produced %d notifications, want 0", n)
	}

	f.setStatus(http.StatusOK) // recovered, value changed to $589
	f.setBody(productPage("In stock", "$589"))
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Fatalf("error→value produced %d notifications, want 0 (re-baseline)", n)
	}
	if row := f.watchOf(f.url(pageURL)); row.LastValue != "$589" {
		t.Errorf("recovered row value = %q, want the re-baselined $589", row.LastValue)
	}

	f.setBody(productPage("In stock", "$549")) // a real change from a known-good value
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	notes := f.receiver("notify")
	if len(notes) != 1 {
		t.Fatalf("notifications = %v, want exactly the one post-recovery change", notes)
	}
	if want := "Page watch: Flaky | $589 → $549 (-$40) at Flaky"; notes[0] != want {
		t.Errorf("notification = %q, want %q", notes[0], want)
	}
}

// TestTinyPageIsError: a too-short body (SPA shell, redirect stub) is an
// error state, not a value — and never an alert.
func TestTinyPageIsError(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/spa"
	f.setBody(`<html><body>Loading…</body></html>`)
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "SPA", priceExtract, 5); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.watchOf(f.url(pageURL))
	if want := "error: page text is only 8 characters"; row.LastValue != want {
		t.Errorf("row value = %q, want %q", row.LastValue, want)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("tiny page produced %d notifications, want 0", n)
	}
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("tiny page, again, produced %d notifications, want 0", n)
	}
}

// TestRegexMissIsError: an extract that stops matching records an error
// state and stays quiet, both directions.
func TestRegexMissIsError(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/sold-out"
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "Stock", `(Sold out)`, 5); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.watchOf(f.url(pageURL))
	if want := "error: the page text has no match for the extract pattern"; row.LastValue != want {
		t.Errorf("row value = %q, want %q", row.LastValue, want)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("regex miss alerted %d times, want 0", n)
	}

	f.setBody(productPage("Sold out", "$649")) // matches now: error→value, re-baseline
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if row := f.watchOf(f.url(pageURL)); row.LastValue != "Sold out" {
		t.Errorf("row value = %q, want the recovered Sold out", row.LastValue)
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("error→value alerted %d times, want 0", n)
	}
}

// ── due-scan ───────────────────────────────────────────────────────────────

// TestDueScanSchedulesPerRow: the sweep fetches exactly the rows past their
// next-due time — not fresh-but-recent rows, not disabled rows — and picks
// them up once their time passes. Never-checked rows are due by created_at.
func TestDueScanSchedulesPerRow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mk := func(path string, interval int) watch {
		w, _, err := f.svc.addWatch(ctx, f.url(path), "", priceExtract, interval)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	a := mk("/a", 5)
	b := mk("/b", 5)
	mk("/c", 30)
	dis := mk("/d", 5)
	base := f.advance(0)
	f.exec(`UPDATE page_watch SET last_checked = $1 WHERE id = $2`, base, a.ID)                      // just checked: not due
	f.exec(`UPDATE page_watch SET last_checked = $1 WHERE id = $2`, base.Add(-10*time.Minute), b.ID) // overdue
	f.exec(`UPDATE page_watch SET enabled = false, last_checked = $1 WHERE id = $2`, base.Add(-10*time.Minute), dis.ID)

	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/a": 0, "/b": 1, "/c": 1, "/d": 0} {
		if got := f.hitCount(path); got != want {
			t.Errorf("after the first sweep, %s was fetched %d times, want %d", path, got, want)
		}
	}

	f.advance(31 * time.Minute) // /a's 5 minutes pass; /b and /c come around again; /d never
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/a": 1, "/b": 2, "/c": 2, "/d": 0} {
		if got := f.hitCount(path); got != want {
			t.Errorf("after the second sweep, %s was fetched %d times, want %d", path, got, want)
		}
	}
	if n := len(f.receiver("notify")); n != 0 {
		t.Errorf("unchanging pages notified %d times, want 0", n)
	}
}

// ── concurrency ────────────────────────────────────────────────────────────

// TestConcurrentChecksAlertOnce: overlapping checks of one watch (a poller
// tick racing watch_checks on the same changed page) resolve against the
// snapshot guard: exactly one of them reports the change.
func TestConcurrentChecksAlertOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/raced"
	if err := f.svc.pollSetup(ctx, f.url(pageURL)); err != nil {
		t.Fatal(err)
	}
	f.setBody(productPage("In stock", "$589"))

	var wg sync.WaitGroup
	changed := make(chan bool, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := f.svc.resolveWatch(ctx, f.url(pageURL))
			if err != nil {
				t.Error(err)
				return
			}
			out, err := f.svc.checkWatch(ctx, w)
			if err != nil {
				t.Error(err)
				return
			}
			changed <- out.changed
		}()
	}
	wg.Wait()
	close(changed)
	n := 0
	for c := range changed {
		if c {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d of 8 racing checks reported the change, want exactly 1", n)
	}
}

// pollSetup adds a fresh watch and baselines it in one step.
func (s *Service) pollSetup(ctx context.Context, rawURL string) error {
	_, _, err := s.addWatch(ctx, rawURL, "Raced", priceExtract, 5)
	if err != nil {
		return err
	}
	w, err := s.resolveWatch(ctx, rawURL)
	if err != nil {
		return err
	}
	_, err = s.checkWatch(ctx, w)
	return err
}

// ── store CRUD ─────────────────────────────────────────────────────────────

func TestStoreCRUD(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Create: defaults applied; a fresh watch has no baseline.
	w, created, err := f.svc.addWatch(ctx, "https://example.com/a", "A", `(price)`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !created || w.IntervalMinutes != 30 || w.Extract != "(price)" || w.Label != "A" {
		t.Fatalf("addWatch = %+v (created %v)", w, created)
	}

	// Interval bounds for explicit values.
	for in, want := range map[int]int{3: 5, 999999: 10080, -7: 30} {
		w2, _, err := f.svc.addWatch(ctx, fmt.Sprintf("https://example.com/i%d", in), "", "", in)
		if err != nil {
			t.Fatal(err)
		}
		if w2.IntervalMinutes != want {
			t.Errorf("interval %d stored as %d, want %d", in, w2.IntervalMinutes, want)
		}
	}

	// Update keeps fields left empty and the baseline when extract is unchanged.
	if err := f.svc.pollSetup(ctx, f.url("/keep")); err != nil {
		t.Fatal(err)
	}
	before := f.watchOf(f.url("/keep"))
	upd, created, err := f.svc.addWatch(ctx, f.url("/keep"), "Renamed", "", 45)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("re-adding a watched URL must update, not create")
	}
	if upd.Label != "Renamed" || upd.IntervalMinutes != 45 || upd.Extract != priceExtract {
		t.Errorf("update = %+v, want label/interval replaced, extract kept", upd)
	}
	if upd.LastHash == "" || upd.LastHash != before.LastHash || upd.LastChecked == nil {
		t.Errorf("update lost the baseline: %+v (before %+v)", upd, before)
	}

	// Changing the extract voids the baseline: the observation changed with it.
	upd2, _, err := f.svc.addWatch(ctx, f.url("/keep"), "", `(new thing)`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if upd2.LastHash != "" || upd2.LastValue != "" || upd2.LastChecked != nil {
		t.Errorf("extract change = %+v, want a voided baseline", upd2)
	}

	// Resolution by ID and by URL; guidance errors for the rest.
	byID, err := f.svc.resolveWatch(ctx, fmt.Sprint(w.ID))
	if err != nil || byID.ID != w.ID {
		t.Errorf("resolveWatch by ID = %+v, %v", byID, err)
	}
	byURL, err := f.svc.resolveWatch(ctx, "https://example.com/a")
	if err != nil || byURL.ID != w.ID {
		t.Errorf("resolveWatch by URL = %+v, %v", byURL, err)
	}
	if _, err := f.svc.resolveWatch(ctx, "424242"); err == nil || err.Error() != "watch id 424242 not found" {
		t.Errorf("unknown id err = %v", err)
	}
	if _, err := f.svc.resolveWatch(ctx, "https://nope.example/"); err == nil || err.Error() != `watch "https://nope.example/" not found` {
		t.Errorf("unknown URL err = %v", err)
	}
	if _, err := f.svc.resolveWatch(ctx, "  "); err == nil || err.Error() != "watch is required (numeric ID or URL)" {
		t.Errorf("blank err = %v", err)
	}

	// Removal by ID and by URL.
	if removed, err := f.svc.removeWatch(ctx, fmt.Sprint(w.ID)); err != nil || removed.ID != w.ID {
		t.Errorf("removeWatch by ID = %+v, %v", removed, err)
	}
	if removed, err := f.svc.removeWatch(ctx, f.url("/keep")); err != nil || removed.URL != f.url("/keep") {
		t.Errorf("removeWatch by URL = %+v, %v", removed, err)
	}
	ws, err := f.svc.listWatches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 3 {
		t.Errorf("after removals %d watches remain, want 3: %+v", len(ws), ws)
	}
}

// TestValueStorageIsClippedButHashIsFull: a 10 MB page stores a clipped
// snapshot, but the fingerprint still covers the full text, so a change
// deep past the clip is detected and reported.
func TestValueStorageIsClippedButHashIsFull(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const pageURL = "/big"
	long := "Big page. " + strings.Repeat("lorem ipsum dolor sit amet ", 400)
	f.setBody("<html><body><p>" + long + "</p></body></html>")
	if _, _, err := f.svc.addWatch(ctx, f.url(pageURL), "Big", "", 5); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	row := f.watchOf(f.url(pageURL))
	if got := len([]rune(row.LastValue)); got != valueMaxRunes+1 { // the clip marker is one rune
		t.Errorf("stored value is %d runes, want the %d-rune clip (plus marker)", got, valueMaxRunes)
	}
	if row.LastHash != hashOf(stripTags("<html><body><p>"+long+"</p></body></html>")) {
		t.Error("hash must fingerprint the full stripped page, not the clip")
	}

	late := "Big page. " + strings.Repeat("lorem ipsum dolor sit amet ", 399) + "A CHANGE AT THE DEEP END."
	f.setBody("<html><body><p>" + late + "</p></body></html>")
	f.advance(6 * time.Minute)
	if err := f.svc.poll(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.receiver("notify")); n != 1 {
		t.Fatalf("late change produced %d notifications, want 1 (the clip must not blind the hash)", n)
	}
}
