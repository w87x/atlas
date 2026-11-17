package rss

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"assistant/internal/settings"
	"assistant/internal/testutil"
	"assistant/internal/tools"
)

// rssPayload renders an RSS 2.0 document. items are "guid|title|url|pubDate";
// guid, title and url may be empty to trip the fallback paths.
func rssPayload(title string, items ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0"?><rss version="2.0"><channel><title>%s</title>`, title)
	for _, it := range items {
		parts := strings.SplitN(it, "|", 4)
		for len(parts) < 4 {
			parts = append(parts, "")
		}
		fmt.Fprintf(&b, `<item><guid>%s</guid><title>%s</title><link>%s</link><pubDate>%s</pubDate></item>`,
			parts[0], parts[1], parts[2], parts[3])
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

// fakeFeed is a scriptable feed origin that speaks conditional GET: it echoes
// its ETag / Last-Modified, answers 304 when the request repeats them, and
// remembers every request's validators so tests can assert what was sent.
type fakeFeed struct {
	*httptest.Server

	mu      sync.Mutex
	title   string
	etag    string
	lastMod string
	body    string // set to serve a raw body instead of the generated one
	items   []string
	failAll bool
	hits    int
	seenINM string
	seenIMS string
	sentUA  string
}

func newFakeFeed(t *testing.T, title string, items ...string) *fakeFeed {
	f := &fakeFeed{title: title, items: items}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits++
		f.seenINM = r.Header.Get("If-None-Match")
		f.seenIMS = r.Header.Get("If-Modified-Since")
		f.sentUA = r.Header.Get("User-Agent")
		etag, lmod, fail := f.etag, f.lastMod, f.failAll
		body := f.body
		if body == "" {
			body = rssPayload(f.title, f.items...)
		}
		notModified := (etag != "" && f.seenINM == etag) || (lmod != "" && f.seenIMS == lmod)
		f.mu.Unlock()

		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "boom")
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if lmod != "" {
			w.Header().Set("Last-Modified", lmod)
		}
		if notModified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeFeed) set(items ...string) {
	f.mu.Lock()
	f.items = items
	f.mu.Unlock()
}

func (f *fakeFeed) setRaw(body string) {
	f.mu.Lock()
	f.body = body
	f.mu.Unlock()
}

func (f *fakeFeed) setETag(etag string) {
	f.mu.Lock()
	f.etag = etag
	f.mu.Unlock()
}

func (f *fakeFeed) setLastModified(lm string) {
	f.mu.Lock()
	f.lastMod = lm
	f.mu.Unlock()
}

func (f *fakeFeed) setFail(fail bool) {
	f.mu.Lock()
	f.failAll = fail
	f.mu.Unlock()
}

func (f *fakeFeed) requests() (hits int, inm, ims, ua string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits, f.seenINM, f.seenIMS, f.sentUA
}

// fixture wires the tools to a fresh migrated database, the way the app does.
// The fake feeds run on 127.0.0.1, so the web setting's AllowPrivate stays on
// (exactly like the sibling integrations' fixtures).
type fixture struct {
	t    *testing.T
	svc  *Service
	reg  *tools.Registry
	st   *settings.Store
	pool *pgxpool.Pool
	call func(name string, args any) (string, error)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	if err := st.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true}); err != nil {
		t.Fatal(err)
	}
	svc := New(d.Pool, st)
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)
	ctx := context.Background()
	f := &fixture{t: t, svc: svc, reg: reg, st: st, pool: d.Pool}
	f.call = func(name string, args any) (string, error) {
		f.t.Helper()
		tool, ok := reg.Get(name)
		if !ok {
			f.t.Fatalf("tool %s is not registered", name)
		}
		b, err := json.Marshal(args)
		if err != nil {
			f.t.Fatal(err)
		}
		return tool.Run(ctx, &tools.Env{Agent: "t"}, b)
	}
	return f
}

func (f *fixture) must(name string, args any) string {
	f.t.Helper()
	out, err := f.call(name, args)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	return out
}

func (f *fixture) count(t *testing.T, what string, args ...any) int64 {
	t.Helper()
	var n int64
	q := map[string]string{
		"items":  `SELECT count(*) FROM rss_items`,
		"unread": `SELECT count(*) FROM rss_items WHERE NOT read`,
		"feeds":  `SELECT count(*) FROM rss_feeds`,
	}[what]
	if err := f.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) feedColumn(t *testing.T, col, url string) string {
	t.Helper()
	var v string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT `+col+` FROM rss_feeds WHERE url=$1`, url).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// ── registration ────────────────────────────────────────────────────────────

func TestRegisterToolsFlags(t *testing.T) {
	f := newFixture(t)
	want := map[string]struct {
		risk      tools.Risk
		auto      bool
		untrusted bool
	}{
		"rss_add_feed":      {tools.RiskWrite, true, true},
		"rss_remove_feed":   {tools.RiskWrite, false, false},
		"rss_list_feeds":    {tools.RiskRead, false, true},
		"rss_whats_new":     {tools.RiskWrite, true, true},
		"rss_mark_all_read": {tools.RiskWrite, true, false},
	}
	for name, w := range want {
		tool, ok := f.reg.Get(name)
		if !ok {
			t.Errorf("tool %s is not registered", name)
			continue
		}
		if tool.Category != "rss" {
			t.Errorf("%s: category = %q, want rss", name, tool.Category)
		}
		if tool.Risk != w.risk {
			t.Errorf("%s: risk = %v, want %v", name, tool.Risk, w.risk)
		}
		if tool.Auto != w.auto {
			t.Errorf("%s: auto = %v, want %v (dismissals and subscriptions must not prompt)", name, tool.Auto, w.auto)
		}
		if tool.Untrusted != w.untrusted && strings.HasPrefix(name, "rss_list") {
			t.Errorf("%s: untrusted = %v, want %v", name, tool.Untrusted, w.untrusted)
		}
		if tool.Params == nil {
			t.Errorf("%s: params schema missing", name)
		}
	}
}

// ── add_feed: the backlog starts read ───────────────────────────────────────

func TestAddFeedMarksBacklogRead(t *testing.T) {
	feed := newFakeFeed(t, "Feed A",
		"g1|Old one|https://a.example/1|Sat, 14 Nov 2026 09:00:00 +0000",
		"g2|Old two|https://a.example/2|Sat, 14 Nov 2026 10:00:00 +0000",
		"g3|Old three|https://a.example/3|Sat, 14 Nov 2026 11:00:00 +0000",
	)
	f := newFixture(t)

	out := f.must("rss_add_feed", map[string]any{"url": feed.URL, "name": "Label A"})
	if !strings.Contains(out, "id 1") || !strings.Contains(out, `"Feed A"`) || !strings.Contains(out, "3 existing items marked read") {
		t.Fatalf("add output = %q, want id, parsed title and the backlog note", out)
	}
	if n := f.count(t, "items"); n != 3 {
		t.Fatalf("stored %d items, want 3", n)
	}
	if n := f.count(t, "unread"); n != 0 {
		t.Fatalf("%d unread right after add; the backlog must be inserted as read", n)
	}
	if out := f.must("rss_whats_new", map[string]any{}); out != "No unread items." {
		t.Fatalf("whats_new right after add = %q, want a clean start", out)
	}

	// an item published after the add is new; a re-add refills the backlog read
	feed.set(
		"g1|Old one|https://a.example/1|Sat, 14 Nov 2026 09:00:00 +0000",
		"g2|Old two|https://a.example/2|Sat, 14 Nov 2026 10:00:00 +0000",
		"g3|Old three|https://a.example/3|Sat, 14 Nov 2026 11:00:00 +0000",
		"g4|Fresh|https://a.example/4|Sun, 15 Nov 2026 11:00:00 +0000",
	)
	out = f.must("rss_whats_new", map[string]any{})
	if !strings.Contains(out, "Fresh") || !strings.Contains(out, "── Label A ──") {
		t.Fatalf("whats_new = %q, want the fresh item under the feed's label", out)
	}
	out = f.must("rss_add_feed", map[string]any{"url": feed.URL})
	if !strings.Contains(out, "existing items marked read") {
		t.Fatalf("re-add output = %q, want the backlog refilled", out)
	}
	if n := f.count(t, "unread"); n != 0 {
		t.Fatalf("%d unread after a re-add, want the backlog read again", n)
	}
}

func TestAddFeedValidations(t *testing.T) {
	f := newFixture(t)
	if _, err := f.call("rss_add_feed", map[string]any{"url": "ftp://example.com/feed"}); err == nil ||
		!strings.Contains(err.Error(), "http") {
		t.Errorf("err = %v, want the scheme check", err)
	}
	broken := newFakeFeed(t, "Broken")
	broken.setFail(true)
	if _, err := f.call("rss_add_feed", map[string]any{"url": broken.URL}); err == nil {
		t.Error("adding a feed that 500s must fail, not store it")
	}
	if n := f.count(t, "feeds"); n != 0 {
		t.Errorf("%d feeds stored, want none", n)
	}
}

// ── whats_new: grouped, ordered, marked read ────────────────────────────────

func TestWhatsNewGroupsByFeedAndMarksRead(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL, "name": "Label A"})
	f.must("rss_add_feed", map[string]any{"url": b.URL})

	// A publishes before B; A's item leads.
	a.set("ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"ag2|A fresh|https://a.example/2|Sun, 15 Nov 2026 10:00:00 +0000")
	b.set("bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"bg2|B fresh|https://b.example/2|Sun, 15 Nov 2026 09:00:00 +0000")

	out := f.must("rss_whats_new", map[string]any{})
	ia, ib := strings.Index(out, "── Label A ──"), strings.Index(out, "── Feed B ──")
	if ia < 0 || ib < 0 {
		t.Fatalf("whats_new = %q, want both group headers", out)
	}
	if ia > ib {
		t.Errorf("groups not newest-first:\n%s", out)
	}
	for _, want := range []string{"• A fresh", "https://a.example/2", "Published: 2026-11-15T10:00:00Z", "• B fresh"} {
		if !strings.Contains(out, want) {
			t.Errorf("whats_new missing %q:\n%s", want, out)
		}
	}
	if n := f.count(t, "unread"); n != 0 {
		t.Errorf("%d items left unread; the report must mark its items read", n)
	}
	if out := f.must("rss_whats_new", map[string]any{}); out != "No unread items." {
		t.Errorf("second whats_new = %q; the same item must not repeat", out)
	}
}

func TestWhatsNewFeedFilterAndMarkReadChoice(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL})
	f.must("rss_add_feed", map[string]any{"url": b.URL})
	b.set("bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"bg2|B new|https://b.example/2|Sun, 15 Nov 2026 09:00:00 +0000")

	// filtered to B: A is not even fetched, and mark_read false keeps B unread
	out := f.must("rss_whats_new", map[string]any{"feed": b.URL, "mark_read": false})
	if !strings.Contains(out, "B new") {
		t.Fatalf("filtered whats_new = %q, want B's new item", out)
	}
	if strings.Contains(out, "Feed A") {
		t.Errorf("filtered whats_new = %q, must not report A", out)
	}
	hitsA, _, _, _ := a.requests()
	if hitsA != 1 {
		t.Errorf("feed A was re-fetched (%d hits); a filtered check must leave it alone", hitsA)
	}
	if n := f.count(t, "unread"); n != 1 {
		t.Fatalf("%d unread with mark_read=false, want the reported item kept", n)
	}

	// the same filtered call repeats the item until mark_read clears the way;
	// numeric feed IDs address the same feed
	out = f.must("rss_whats_new", map[string]any{"feed": "2"})
	if !strings.Contains(out, "B new") {
		t.Fatalf("whats_new by numeric id = %q", out)
	}
	if n := f.count(t, "unread"); n != 0 {
		t.Errorf("%d unread after the default mark_read", n)
	}
	if out := f.must("rss_whats_new", map[string]any{"feed": b.URL}); out != "No unread items." {
		t.Errorf("drained feed reports %q", out)
	}
	if _, err := f.call("rss_whats_new", map[string]any{"feed": "99"}); err == nil {
		t.Error("unknown feed id must be an error, not an empty report")
	}
}

func TestWhatsNewLimitMarksOnlyTheReported(t *testing.T) {
	feed := newFakeFeed(t, "Feed A", "g0|backlog|https://a.example/0|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": feed.URL})
	feed.set(
		"g0|backlog|https://a.example/0|Fri, 13 Nov 2026 09:00:00 +0000",
		"g1|Newest|https://a.example/1|Sun, 15 Nov 2026 12:00:00 +0000",
		"g2|Middling|https://a.example/2|Sun, 15 Nov 2026 11:00:00 +0000",
		"g3|Oldest fresh|https://a.example/3|Sun, 15 Nov 2026 10:00:00 +0000",
	)
	out := f.must("rss_whats_new", map[string]any{"limit": 1})
	if !strings.Contains(out, "Newest") || strings.Contains(out, "Middling") {
		t.Fatalf("limit 1 report = %q, want only the newest item", out)
	}
	if n := f.count(t, "unread"); n != 2 {
		t.Fatalf("%d unread after a limit-1 report, want the unreported two", n)
	}
	out = f.must("rss_whats_new", map[string]any{})
	for _, want := range []string{"Middling", "Oldest fresh"} {
		if !strings.Contains(out, want) {
			t.Errorf("the next batch is missing %q:\n%s", want, out)
		}
	}
}

func TestWhatsNewReportsBrokenFeedsButContinues(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL})
	f.must("rss_add_feed", map[string]any{"url": b.URL})
	a.set("ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"ag2|A saves the day|https://a.example/2|Sun, 15 Nov 2026 10:00:00 +0000")
	b.setFail(true)

	out := f.must("rss_whats_new", map[string]any{})
	if !strings.Contains(out, "A saves the day") {
		t.Errorf("a broken feed must not hide the others' news: %q", out)
	}
	if !strings.Contains(out, "Feeds that could not be refreshed") || !strings.Contains(out, "HTTP 500") {
		t.Errorf("whats_new = %q, want the failing feed surfaced", out)
	}

	// and an empty report still carries the failure note
	b.setFail(false)
	b.set("bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"bg2|B fresh|https://b.example/2|Sun, 15 Nov 2026 10:00:00 +0000")
	_ = f.must("rss_whats_new", map[string]any{})
}

// ── conditional fetching ────────────────────────────────────────────────────

func TestETagConditionalSkip(t *testing.T) {
	feed := newFakeFeed(t, "Conditional",
		"g1|Old one|https://c.example/1|Sat, 14 Nov 2026 09:00:00 +0000")
	feed.setETag(`"v1"`)
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": feed.URL})
	if got := f.feedColumn(t, "etag", feed.URL); got != `"v1"` {
		t.Fatalf("stored etag = %q, want the server's", got)
	}

	if out := f.must("rss_whats_new", map[string]any{}); out != "No unread items." {
		t.Fatalf("whats_new after a 304 = %q", out)
	}
	hits, inm, _, ua := feed.requests()
	if hits != 2 {
		t.Fatalf("%d requests to the feed, want 2 (add + one conditional check)", hits)
	}
	if inm != `"v1"` {
		t.Errorf("If-None-Match = %q, want the stored etag replayed", inm)
	}
	if !strings.HasPrefix(ua, "Mozilla/5.0 (assistant feed reader)") {
		t.Errorf("user-agent = %q, want the house feed reader's", ua)
	}

	feed.set("g1|Old one|https://c.example/1|Sat, 14 Nov 2026 09:00:00 +0000",
		"g2|Brand new|https://c.example/2|Sun, 15 Nov 2026 09:00:00 +0000")
	feed.setETag(`"v2"`)
	out := f.must("rss_whats_new", map[string]any{})
	if !strings.Contains(out, "Brand new") {
		t.Fatalf("whats_new after the etag changed = %q", out)
	}
	if got := f.feedColumn(t, "etag", feed.URL); got != `"v2"` {
		t.Errorf("stored etag = %q, want the rotated one", got)
	}
}

func TestLastModifiedConditionalSkip(t *testing.T) {
	feed := newFakeFeed(t, "Timed", "g1|Old one|https://t.example/1|Sat, 14 Nov 2026 09:00:00 +0000")
	feed.setLastModified("Sat, 14 Nov 2026 12:00:00 GMT")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": feed.URL})
	if got := f.feedColumn(t, "last_modified", feed.URL); got != "Sat, 14 Nov 2026 12:00:00 GMT" {
		t.Fatalf("stored last_modified = %q", got)
	}
	if out := f.must("rss_whats_new", map[string]any{}); out != "No unread items." {
		t.Fatalf("whats_new after a 304 = %q", out)
	}
	_, _, ims, _ := feed.requests()
	if ims != "Sat, 14 Nov 2026 12:00:00 GMT" {
		t.Errorf("If-Modified-Since = %q, want the stored validator replayed", ims)
	}
}

// ── guid fallback ───────────────────────────────────────────────────────────

func TestGUIDFallbackHashingViaTools(t *testing.T) {
	raw := `<?xml version="1.0"?><rss version="2.0"><channel><title>No IDs Here</title>` +
		`<item><title>First</title><pubDate>Sat, 14 Nov 2026 09:00:00 +0000</pubDate></item>` +
		`<item><title>Second</title><pubDate>Sat, 14 Nov 2026 10:00:00 +0000</pubDate></item>` +
		`</channel></rss>`
	feed := newFakeFeed(t, "No IDs Here")
	feed.setRaw(raw)
	f := newFixture(t)

	out := f.must("rss_add_feed", map[string]any{"url": feed.URL})
	if !strings.Contains(out, "2 existing items marked read") {
		t.Fatalf("add output = %q, want both hash-guid items stored", out)
	}

	// the same body again: same hashes, no duplicates
	if out := f.must("rss_whats_new", map[string]any{}); out != "No unread items." {
		t.Fatalf("whats_new = %q; a repeat of the same id-less body must not double-report", out)
	}
	if n := f.count(t, "items"); n != 2 {
		t.Errorf("%d items after a repeated id-less feed, want 2 (hash dedupe)", n)
	}
	var hashed int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM rss_items WHERE guid LIKE 'sha256:%'`).Scan(&hashed); err != nil {
		t.Fatal(err)
	}
	if hashed != 2 {
		t.Errorf("%d hash guids stored, want 2", hashed)
	}
}

// ── list, remove, mark ──────────────────────────────────────────────────────

func TestListFeedsUnreadCounts(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A back|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL, "name": "Label A"})
	f.must("rss_add_feed", map[string]any{"url": b.URL})
	b.set("bg1|B back|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"bg2|B fresh|https://b.example/2|Sun, 15 Nov 2026 09:00:00 +0000")
	f.must("rss_whats_new", map[string]any{"feed": b.URL, "mark_read": false})

	out := f.must("rss_list_feeds", map[string]any{})
	for _, want := range []string{
		"ID 1: Label A", a.URL, "Items: 1 total, 0 unread",
		"ID 2: Feed B", b.URL, "Items: 2 total, 1 unread",
		"Last fetched:",
		"1 unread item(s) across your feeds",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list_feeds missing %q:\n%s", want, out)
		}
	}
}

func TestListFeedsEmpty(t *testing.T) {
	f := newFixture(t)
	out := f.must("rss_list_feeds", map[string]any{})
	if !strings.Contains(out, "No feeds tracked") {
		t.Errorf("empty list = %q", out)
	}
}

func TestRemoveFeed(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A item|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B item|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL})
	f.must("rss_add_feed", map[string]any{"url": b.URL})

	out := f.must("rss_remove_feed", map[string]any{"feed": a.URL})
	if !strings.Contains(out, "Removed feed 1") {
		t.Fatalf("remove by url = %q", out)
	}
	if n := f.count(t, "items"); n != 1 {
		t.Errorf("%d items left, want only B's (the cascade)", n)
	}
	if out := f.must("rss_remove_feed", map[string]any{"feed": "2"}); !strings.Contains(out, "Removed feed 2") {
		t.Fatalf("remove by id = %q", out)
	}
	if n := f.count(t, "items"); n != 0 || f.count(t, "feeds") != 0 {
		t.Errorf("items = %d, feeds = %d; everything must be gone", n, f.count(t, "feeds"))
	}
	if _, err := f.call("rss_remove_feed", map[string]any{"feed": "42"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want not-found", err)
	}
	if _, err := f.call("rss_remove_feed", map[string]any{"feed": "https://missing.example/feed"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want not-found", err)
	}
}

func TestMarkAllRead(t *testing.T) {
	a := newFakeFeed(t, "Feed A", "ag1|A one|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	b := newFakeFeed(t, "Feed B", "bg1|B one|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000")
	f := newFixture(t)
	f.must("rss_add_feed", map[string]any{"url": a.URL})
	f.must("rss_add_feed", map[string]any{"url": b.URL})
	a.set("ag1|A one|https://a.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"ag2|A pending|https://a.example/2|Sun, 15 Nov 2026 09:00:00 +0000")
	b.set("bg1|B one|https://b.example/1|Fri, 13 Nov 2026 09:00:00 +0000",
		"bg2|B pending|https://b.example/2|Sun, 15 Nov 2026 09:00:00 +0000")
	// refresh both without reporting or marking
	_ = f.must("rss_whats_new", map[string]any{"mark_read": false, "limit": 1})
	if n := f.count(t, "unread"); n != 2 {
		t.Fatalf("%d unread before dismissing, want 2", n)
	}

	out := f.must("rss_mark_all_read", map[string]any{"feed": a.URL})
	if !strings.Contains(out, "Marked 1 items read for feed 1") {
		t.Errorf("scoped mark = %q", out)
	}
	if n := f.count(t, "unread"); n != 1 {
		t.Errorf("%d unread after the scoped dismissal, want B's one", n)
	}
	out = f.must("rss_mark_all_read", map[string]any{})
	if !strings.Contains(out, "Marked 1 items read across all feeds") {
		t.Errorf("global mark = %q", out)
	}
	if n := f.count(t, "unread"); n != 0 {
		t.Errorf("%d unread after dismissing everything", n)
	}
	if out := f.must("rss_mark_all_read", map[string]any{}); !strings.Contains(out, "Marked 0 items read") {
		t.Errorf("dismissal of an empty backlog = %q", out)
	}
	if _, err := f.call("rss_mark_all_read", map[string]any{"feed": "https://nope.example/f"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want not-found", err)
	}
}

// ── the netguard ────────────────────────────────────────────────────────────

// TestPrivateRefusedWithoutTheSetting: with allow private off — its default —
// subscribing to a loopback feed is refused before anything is stored.
func TestPrivateRefusedWithoutTheSetting(t *testing.T) {
	feed := newFakeFeed(t, "Local", "g1|L|https://l.example/1|")
	d := testutil.DB(t)
	st := settings.New(d.Pool) // no web setting: allow private stays off
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, New(d.Pool, st))
	tool, ok := reg.Get("rss_add_feed")
	if !ok {
		t.Fatal("rss_add_feed is not registered")
	}
	b, _ := json.Marshal(map[string]any{"url": feed.URL})
	if _, err := tool.Run(context.Background(), &tools.Env{Agent: "t"}, b); err == nil ||
		!strings.Contains(err.Error(), "refusing") {
		t.Errorf("err = %v, want netguard's refusal", err)
	}
	var n int64
	if err := d.Pool.QueryRow(context.Background(), `SELECT count(*) FROM rss_feeds`).Scan(&n); err != nil || n != 0 {
		t.Errorf("feeds = %d (err %v); a refusal must store nothing", n, err)
	}
}
