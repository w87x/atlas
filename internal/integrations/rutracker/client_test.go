package rutracker

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"atlas/internal/integrations/flaresolverr"
	"atlas/internal/linkstore"
	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The real rutracker.org is unreachable from the development sandbox, so this
// file mimics its three endpoints with one httptest fake: forum/login.php,
// forum/tracker.php and forum/dl.php. Everything below runs against it.

// bstr and bint build the .torrent fixture byte by byte, so the exact input —
// and the sha1 of the info span it implies — stays visible in the test.
func bstr(s string) string { return strconv.Itoa(len(s)) + ":" + s }
func bint(n int64) string  { return "i" + strconv.FormatInt(n, 10) + "e" }

// torrentFixture returns a full .torrent file and the exact raw bytes of its
// info dictionary (what the info hash is computed over). The announce-list
// repeats the announce URL on purpose, to prove the magnet dedupes.
func torrentFixture() (torrent, infoSpan string) {
	info := "d" + bstr("name") + bstr("abc") + bstr("length") + bint(123) + bstr("pieces") + bstr("XX") + "e"
	torrent = "d" +
		bstr("announce") + bstr("http://tracker.example/announce") +
		bstr("announce-list") + "ll" + bstr("http://t1.example/announce") + bstr("http://tracker.example/announce") + "ee" +
		bstr("info") + info +
		"e"
	return torrent, info
}

// trackerHTML is the search reply the fake serves, encoded to windows-1251
// like the real site. Three parseable rows, one spacer row, one broken row
// and a Cyrillic title that only survives a correct charset decode.
const trackerHTML = `<!DOCTYPE html>
<html><head><meta charset="windows-1251"><title>Поиск</title></head><body>
<p class="med">Результатов поиска: 42</p>
<table id="tor-tbl"><tbody>
<tr class="spacer"><td colspan="9"></td></tr>
<tr>
<td title="проверено"></td>
<td><a href="forum.php?f=1">Ubuntu</a></td>
<td><a href="viewtopic.php?t=1001" data-topic_id="1001">Ubuntu 24.04 Desktop amd64</a></td>
<td></td>
<td data-ts_text="1500000000">1.4&nbsp;GB</td>
<td><b>12</b></td>
<td>3</td>
<td>500</td>
<td data-ts_text="1609459200">1 янв 2021</td>
</tr>
<tr class="hl_approval">
<td title="проверено"></td>
<td><a href="forum.php?f=2">Кино</a></td>
<td><a href="viewtopic.php?t=2002" data-topic_id="2002">Название раздачи</a></td>
<td></td>
<td data-ts_text="700000000">700&nbsp;MB</td>
<td><b>5</b></td>
<td>2</td>
<td>100</td>
<td data-ts_text="1614556800"></td>
</tr>
<tr><td>broken</td><td>row</td><td>no topic id here</td></tr>
<tr>
<td title="не проверено"></td>
<td><a href="forum.php?f=2">Кино</a></td>
<td><a href="viewtopic.php?t=3003">Старая раздача</a></td>
<td></td>
<td data-ts_text="1">1&nbsp;B</td>
<td><b>3</b></td>
<td>0</td>
<td>7</td>
<td data-ts_text="0"></td>
</tr>
</tbody></table>
</body></html>`

// fakeReq records what one request carried: the path, the user agent and the
// cookie header. Challenge tests read it to prove the retried request travels
// under the solved pair (clearance cookies + their user agent).
type fakeReq struct {
	Path   string
	UA     string
	Cookie string
}

// fakeRutracker answers the three endpoints. A cookie with the sess- prefix
// is a live session; anything else (a stale cookie) is bounced to login.
type fakeRutracker struct {
	mu   sync.Mutex
	user string
	pass string

	logins         int
	trackerQueries []url.Values
	dlTopics       []int64
	reqs           []fakeReq

	body         []byte // the windows-1251 encoded tracker page
	torrent      []byte
	refuseLogin  bool // answer the login form with no session cookie
	login307     bool // answer 307 instead of the success redirect
	dlAlwaysHTML bool // answer dl.php with HTML even for a live session

	// Challenge mode, per endpoint ("login" | "tracker" | "dl"): until a
	// request carries the valid clearance pair (the cfValue cookie AND the
	// cfUA user agent), the endpoint answers 403 with the Cloudflare
	// interstitial. The pair enforcement mirrors the real Cloudflare
	// contract: a clearance under another user agent re-triggers the
	// challenge, so a client that sends the cookies but forgets the UA
	// cannot pass the fake either.
	challenge map[string]bool
	cfValue   string
	cfUA      string
}

// enableChallenge turns challenge mode on for the given endpoints and wires
// the clearance pair the fake will accept. It is a method on the fake so the
// two sides of the contract (what it demands and what it accepts) cannot
// drift apart in a test.
func (f *fakeRutracker) enableChallenge(endpoints ...string) {
	if f.challenge == nil {
		f.challenge = map[string]bool{}
	}
	for _, e := range endpoints {
		f.challenge[e] = true
	}
	f.cfValue = "clear-stub"
	f.cfUA = "Mozilla/5.0 (stub solver)"
}

// challenged reports whether the request lacks the clearance pair the fake
// demands for this endpoint.
func (f *fakeRutracker) challenged(endpoint string, r *http.Request) bool {
	if !f.challenge[endpoint] {
		return false
	}
	c, err := r.Cookie("cf_clearance")
	return err != nil || c.Value != f.cfValue || r.Header.Get("User-Agent") != f.cfUA
}

// challengeReply is the interstitial: the header marker, 403 and a small
// Cloudflare-looking body.
func (f *fakeRutracker) challengeReply(w http.ResponseWriter) {
	w.Header().Set("Cf-Mitigated", "challenge")
	w.WriteHeader(http.StatusForbidden)
	w.Write([]byte(`<html><title>Just a moment...</title><script src="/challenge-platform/">__cf_chl</script></html>`))
}

// note records a request while the caller holds the fake mutex.
func (f *fakeRutracker) note(r *http.Request) {
	f.reqs = append(f.reqs, fakeReq{Path: r.URL.Path, UA: r.Header.Get("User-Agent"), Cookie: r.Header.Get("Cookie")})
}

func (f *fakeRutracker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/forum/login.php"):
		f.login(w, r)
	case strings.HasSuffix(r.URL.Path, "/forum/tracker.php"):
		f.tracker(w, r)
	case strings.HasSuffix(r.URL.Path, "/forum/dl.php"):
		f.download(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRutracker) login(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(r)
	if f.challenged("login", r) {
		f.challengeReply(w)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	bad := r.Form.Get("login_username") != f.user ||
		r.Form.Get("login_password") != f.pass ||
		r.Form.Get("login") != "Вход"
	if bad || f.refuseLogin || f.login307 {
		// The site renders a page (or bounces with 307) instead of the
		// cookie-carrying redirect when the credentials are wrong or it
		// demands a captcha.
		if f.login307 {
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.Write([]byte(`<html><form><input name="login_username"><input name="login_password"></form></html>`))
		return
	}
	f.logins++
	http.SetCookie(w, &http.Cookie{Name: "bb_data", Value: fmt.Sprintf("sess-%d", f.logins)})
	w.Header().Set("Location", "/forum/index.php")
	w.WriteHeader(http.StatusFound)
}

func (f *fakeRutracker) tracker(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(r)
	// The query is recorded before the cookie check so a test can see the
	// bounced (stale-cookie) attempt too — the real site received it as well.
	f.trackerQueries = append(f.trackerQueries, r.URL.Query())
	if f.challenged("tracker", r) {
		f.challengeReply(w)
		return
	}
	if !f.liveCookie(r) {
		w.Header().Set("Location", "/forum/login.php")
		w.WriteHeader(http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=windows-1251")
	w.Write(f.body)
}

func (f *fakeRutracker) download(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.note(r)
	if f.challenged("dl", r) {
		f.challengeReply(w)
		return
	}
	if !f.liveCookie(r) || f.dlAlwaysHTML {
		w.Header().Set("Content-Type", "text/html; charset=windows-1251")
		w.Write([]byte(`<html><form><input name="login_username"><input name="login_password"></form></html>`))
		return
	}
	id, _ := strconv.ParseInt(r.URL.Query().Get("t"), 10, 64)
	f.dlTopics = append(f.dlTopics, id)
	if id != 1001 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	w.Write(f.torrent)
}

func (f *fakeRutracker) liveCookie(r *http.Request) bool {
	c, err := r.Cookie("bb_data")
	return err == nil && strings.HasPrefix(c.Value, "sess-")
}

// fixture wires a Service against the fake and a fresh test database.
type fixture struct {
	t        *testing.T
	fake     *fakeRutracker
	srv      *httptest.Server
	st       *settings.Store
	ls       *linkstore.Store
	svc      *Service
	search   *tools.Tool
	fetch    *tools.Tool
	infoSpan string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	torrent, infoSpan := torrentFixture()
	body, err := charmap.Windows1251.NewEncoder().Bytes([]byte(trackerHTML))
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeRutracker{user: "user", pass: "pass", torrent: []byte(torrent), body: body}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	d := testutil.DB(t)
	st := settings.New(d.Pool)
	if err := st.Set(context.Background(), settings.KeyRutracker, settings.Rutracker{
		BaseURL: srv.URL, Username: "user", Password: "pass", AllowPrivate: true, TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(d.Pool)
	ls := linkstore.New(time.Hour, 32)
	svc := &Service{Settings: st, Links: ls}
	RegisterTools(reg, svc)
	search, ok := reg.Get("rutracker_search")
	if !ok {
		t.Fatal("rutracker_search was not registered")
	}
	fetch, ok := reg.Get("rutracker_fetch")
	if !ok {
		t.Fatal("rutracker_fetch was not registered")
	}
	return &fixture{t: t, fake: fake, srv: srv, st: st, ls: ls, svc: svc, search: search, fetch: fetch, infoSpan: infoSpan}
}

func (f *fixture) runSearch(args any) (string, error) {
	f.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.search.Run(context.Background(), &tools.Env{Agent: "t"}, b)
}

func (f *fixture) runFetch(args any) (string, error) {
	f.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.fetch.Run(context.Background(), &tools.Env{Agent: "t"}, b)
}

func (f *fixture) lastTrackerQuery() url.Values {
	f.t.Helper()
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	if len(f.fake.trackerQueries) == 0 {
		f.t.Fatal("no tracker.php request was made")
	}
	return f.fake.trackerQueries[len(f.fake.trackerQueries)-1]
}

// reqsOf returns the recorded requests whose path ends in suffix, in order.
func (f *fixture) reqsOf(suffix string) []fakeReq {
	f.t.Helper()
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	var out []fakeReq
	for _, r := range f.fake.reqs {
		if strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

// stubSolver stands in for *flaresolverr.Service: it counts what it was asked
// to solve and hands back the fixed clearance pair the fake tracker accepts
// (fakeRutracker.enableChallenge sets the same pair on its side).
type stubSolver struct {
	mu     sync.Mutex
	solved []string
	err    error // when set, returned instead of a solution
}

func (s *stubSolver) Solve(ctx context.Context, rawURL string) (flaresolverr.Solution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.solved = append(s.solved, rawURL)
	if s.err != nil {
		return flaresolverr.Solution{}, s.err
	}
	return flaresolverr.Solution{
		Cookies: []flaresolverr.Cookie{{Name: "cf_clearance", Value: "clear-stub"}},
		UA:      "Mozilla/5.0 (stub solver)",
	}, nil
}

func (s *stubSolver) solveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.solved)
}

func (s *stubSolver) solvedURLs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.solved...)
}

// withChallenge turns challenge mode on for the endpoints of the fake and
// wires the stub solver into the service. It returns the stub so a test can
// count solves.
func (f *fixture) withChallenge(endpoints ...string) *stubSolver {
	f.t.Helper()
	f.fake.enableChallenge(endpoints...)
	stub := &stubSolver{}
	f.svc.Solver = stub
	return stub
}

// ── search ───────────────────────────────────────────────────────────────────

// The search must decode the windows-1251 page (the Cyrillic title is the
// proof), read every field of a row, skip the spacer and broken rows, and
// apply the min_seeders filter client-side.
func TestSearchDecodesWindows1251AndFilters(t *testing.T) {
	f := newFixture(t)
	res, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu", MinSeeders: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 {
		t.Fatalf("want 2 results above 5 seeders, got %d", len(res))
	}
	first := res[0]
	if first.TopicID != 1001 || first.Title != "Ubuntu 24.04 Desktop amd64" || first.Category != "Ubuntu" ||
		first.State != "проверено" || first.Size != 1500000000 || first.Seeders != 12 ||
		first.Leechers != 3 || first.Downloads != 500 || first.Registered != 1609459200 {
		t.Fatalf("row fields not extracted: %+v", first)
	}
	second := res[1]
	if second.TopicID != 2002 || second.Title != "Название раздачи" || second.Category != "Кино" || second.Seeders != 5 {
		t.Fatalf("Cyrillic row not decoded: %+v", second)
	}
}

func TestSearchTotalAndLimit(t *testing.T) {
	f := newFixture(t)
	page, err := f.svc.searchPage(context.Background(), SearchQuery{Query: "ubuntu", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Results) != 1 {
		t.Fatalf("limit not applied: %d results", len(page.Results))
	}
	if !page.HasTotal || page.Total != 42 {
		t.Fatalf("site total not read: %+v", page)
	}
}

// Every friendly sort name must reach the site as its s/o pair; unknown and
// empty sorts fall back to seeds.
func TestSearchSortParamsPlumbed(t *testing.T) {
	f := newFixture(t)
	cases := []struct{ sort, s, o string }{
		{"seeds", "10", "2"},
		{"date", "1", "2"},
		{"size", "7", "2"},
		{"downloads", "4", "2"},
		{"title", "2", "1"},
		{"", "10", "2"},
		{"bogus", "10", "2"},
	}
	for _, c := range cases {
		if _, err := f.svc.search(context.Background(), SearchQuery{Query: "q", Sort: c.sort}); err != nil {
			t.Fatal(err)
		}
		q := f.lastTrackerQuery()
		if q.Get("s") != c.s || q.Get("o") != c.o {
			t.Fatalf("sort %q: want s=%s o=%s, got s=%s o=%s", c.sort, c.s, c.o, q.Get("s"), q.Get("o"))
		}
		if q.Get("nm") != "q" {
			t.Fatalf("query not sent as nm: %q", q.Get("nm"))
		}
	}
}

// A stale cookie makes tracker.php bounce to the login page; the client must
// log in once, retry and succeed — exactly one login, two page requests.
func TestSearchReloginOnStaleCookie(t *testing.T) {
	f := newFixture(t)
	f.svc.sess.cookie = "stale"
	res, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("want the 3 parseable rows after re-login, got %d", len(res))
	}
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	if f.fake.logins != 1 {
		t.Fatalf("want exactly 1 login, got %d", f.fake.logins)
	}
	if len(f.fake.trackerQueries) != 2 {
		t.Fatalf("want 2 tracker requests (stale + retry), got %d", len(f.fake.trackerQueries))
	}
}

// Concurrent searches share one Service; the first one logs in and the rest
// must reuse that session rather than each POSTing the login form.
func TestConcurrentSearchLogsInOnce(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if f.fake.logins != 1 {
		t.Fatalf("want exactly 1 login under concurrency, got %d", f.fake.logins)
	}
}

// ── login failures ──────────────────────────────────────────────────────────

func TestSearchWrongPasswordMentionsCaptcha(t *testing.T) {
	f := newFixture(t)
	if err := f.st.Set(context.Background(), settings.KeyRutracker, settings.Rutracker{
		BaseURL: f.srv.URL, Username: "user", Password: "wrong", AllowPrivate: true, TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.search(context.Background(), SearchQuery{Query: "x"})
	if err == nil {
		t.Fatal("want an error for a wrong password")
	}
	if !strings.Contains(err.Error(), "captcha") {
		t.Fatalf("the error must say honestly that a captcha may be demanded: %v", err)
	}
}

func TestLogin307MentionsCaptcha(t *testing.T) {
	f := newFixture(t)
	f.fake.login307 = true
	if err := f.svc.login(context.Background(), mustConfig(t, f)); err == nil {
		t.Fatal("want an error when the site answers 307")
	} else if !strings.Contains(err.Error(), "captcha") {
		t.Fatalf("the error must mention the captcha dead end: %v", err)
	}
}

func TestLoginRefusedMentionsCaptcha(t *testing.T) {
	f := newFixture(t)
	f.fake.refuseLogin = true
	err := f.svc.login(context.Background(), mustConfig(t, f))
	if err == nil {
		t.Fatal("want an error when the login form carries no cookie reply")
	}
	if !strings.Contains(err.Error(), "captcha") {
		t.Fatalf("the error must mention the captcha dead end: %v", err)
	}
}

func mustConfig(t *testing.T, f *fixture) settings.Rutracker {
	t.Helper()
	cfg, err := f.svc.config(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// ── not configured ──────────────────────────────────────────────────────────

func TestNotConfigured(t *testing.T) {
	f := newFixture(t)
	if err := f.st.Set(context.Background(), settings.KeyRutracker, settings.Rutracker{
		BaseURL: f.srv.URL, AllowPrivate: true,
	}); err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func() error{
		"search": func() error { _, err := f.svc.search(context.Background(), SearchQuery{Query: "x"}); return err },
		"fetch":  func() error { _, err := f.svc.fetch(context.Background(), 1001); return err },
	} {
		if err := fn(); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("%s without credentials: want the not-configured error, got %v", name, err)
		}
	}
}

// ── the search tool output ──────────────────────────────────────────────────

func TestSearchToolRendersRowsAndNote(t *testing.T) {
	f := newFixture(t)
	out, err := f.runSearch(map[string]any{"query": "ubuntu", "min_seeders": 5, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"12 seeders", "Название раздачи", "[topic 1001]", "[topic 2002]", "42 results", "rutracker_fetch"} {
		if !strings.Contains(out, want) {
			t.Fatalf("search output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "http://") {
		t.Fatalf("no raw links may appear in the search output:\n%s", out)
	}
}

// ── the fetch tool, end to end ───────────────────────────────────────────────

// The staged token must resolve back to exactly the magnet the info hash and
// trackers of the fixture imply — the whole point of the link store.
func TestFetchStagesMagnet(t *testing.T) {
	f := newFixture(t)
	out, err := f.runFetch(map[string]any{"topic_id": 1001})
	if err != nil {
		t.Fatal(err)
	}
	tok := regexp.MustCompile(`t:[0-9a-z]+`).FindString(out)
	if tok == "" {
		t.Fatalf("no t: token in the output: %s", out)
	}
	magnet, name, ok := f.ls.Resolve(tok)
	if !ok {
		t.Fatalf("the token %s did not resolve", tok)
	}
	if name != "abc" {
		t.Fatalf("want the torrent name abc, got %q", name)
	}
	sum := sha1.Sum([]byte(f.infoSpan))
	wantHash := hex.EncodeToString(sum[:])
	if !strings.HasPrefix(magnet, "magnet:?xt=urn:btih:"+wantHash+"&") {
		t.Fatalf("magnet does not carry the expected info hash %s: %s", wantHash, magnet)
	}
	if !strings.Contains(magnet, "&tr=") {
		t.Fatalf("magnet carries no trackers: %s", magnet)
	}
	// announce first, then the announce-list, duplicates dropped
	want := BuildMagnet(sum, "abc", []string{
		"http://tracker.example/announce",
		"http://t1.example/announce",
		"http://tracker.example/announce",
	})
	if magnet != want {
		t.Fatalf("magnet mismatch:\n got %s\nwant %s", magnet, want)
	}
}

// The optional name argument is the fallback for a .torrent without one.
func TestFetchNameFallback(t *testing.T) {
	f := newFixture(t)
	info := "d" + bstr("length") + bint(1) + bstr("pieces") + bstr("XX") + "e"
	f.fake.torrent = []byte("d" + bstr("info") + info + bstr("announce") + bstr("http://t.example/announce") + "e")
	out, err := f.runFetch(map[string]any{"topic_id": 1001, "name": "fallback name"})
	if err != nil {
		t.Fatal(err)
	}
	tok := regexp.MustCompile(`t:[0-9a-z]+`).FindString(out)
	_, name, ok := f.ls.Resolve(tok)
	if !ok || name != "fallback name" {
		t.Fatalf("want the fallback display name, got %q (ok=%v)", name, ok)
	}
}

func TestFetchStaleCookieRelogins(t *testing.T) {
	f := newFixture(t)
	f.svc.sess.cookie = "stale"
	if _, err := f.runFetch(map[string]any{"topic_id": 1001}); err != nil {
		t.Fatal(err)
	}
	if f.fake.logins != 1 {
		t.Fatalf("want exactly 1 re-login, got %d", f.fake.logins)
	}
}

func TestFetchTopicNotFound(t *testing.T) {
	f := newFixture(t)
	_, err := f.runFetch(map[string]any{"topic_id": 42})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want the not-found error, got %v", err)
	}
}

// HTML where the .torrent file should be, even after a fresh login, is an
// honest failure — not a magnet built out of a login page.
func TestFetchHTMLAfterFreshLogin(t *testing.T) {
	f := newFixture(t)
	f.fake.dlAlwaysHTML = true
	_, err := f.runFetch(map[string]any{"topic_id": 1001})
	if err == nil || !strings.Contains(err.Error(), "even after a fresh login") {
		t.Fatalf("want the HTML-instead-of-torrent error, got %v", err)
	}
}

// A Service without a link store cannot stage anything; that is a wiring bug
// and the tool must say so instead of panicking.
func TestFetchWithoutLinkStore(t *testing.T) {
	f := newFixture(t)
	svc := &Service{Settings: f.st}
	_, err := svc.runFetch(context.Background(), fetchArgs{TopicID: 1001})
	if err == nil || !strings.Contains(err.Error(), "internal wiring error") {
		t.Fatalf("want the wiring error, got %v", err)
	}
}

// ── Cloudflare challenges ────────────────────────────────────────────────────

// A search that lands on the challenge page must be solved exactly once and
// retried with the solved pair: the clearance cookies AND the user agent they
// were solved under (the fake enforces the pairing like real Cloudflare does,
// so a client that sends the cookies but forgets the UA cannot pass either).
func TestSearchSolvesChallengeOnce(t *testing.T) {
	f := newFixture(t)
	stub := f.withChallenge("tracker")
	res, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("want the 3 parseable rows after the solve, got %d", len(res))
	}
	if n := stub.solveCount(); n != 1 {
		t.Fatalf("want exactly 1 solve, got %d", n)
	}
	urls := stub.solvedURLs()
	if len(urls) != 1 || urls[0] != f.srv.URL {
		t.Fatalf("the solve must target the site root (the clearance is domain-bound), got %v", urls)
	}
	reqs := f.reqsOf("/forum/tracker.php")
	if len(reqs) != 2 {
		t.Fatalf("want 2 tracker requests (challenged + retry), got %d", len(reqs))
	}
	if reqs[0].UA != userAgent || strings.Contains(reqs[0].Cookie, "cf_clearance") {
		t.Fatalf("the first request must carry the default UA and no clearance: %+v", reqs[0])
	}
	if reqs[1].UA != "Mozilla/5.0 (stub solver)" {
		t.Fatalf("the retried request must carry the solved UA: %+v", reqs[1])
	}
	if !strings.Contains(reqs[1].Cookie, "cf_clearance=clear-stub") || !strings.Contains(reqs[1].Cookie, "bb_data=") {
		t.Fatalf("the retried request must merge bb_data with the clearance: %+v", reqs[1])
	}
}

// A challenged login POST solves once too, and the bb_data that comes back
// rides in the solved session: the search that follows carries both, and needs
// no solve of its own.
func TestLoginChallengeSolvesOnceAndSearchRidesAlong(t *testing.T) {
	f := newFixture(t)
	stub := f.withChallenge("login")
	res, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("want the 3 parseable rows, got %d", len(res))
	}
	if n := stub.solveCount(); n != 1 {
		t.Fatalf("want exactly 1 solve, got %d", n)
	}
	loginReqs := f.reqsOf("/forum/login.php")
	if len(loginReqs) != 2 {
		t.Fatalf("want 2 login requests (challenged + retry), got %d", len(loginReqs))
	}
	if loginReqs[1].UA != "Mozilla/5.0 (stub solver)" || !strings.Contains(loginReqs[1].Cookie, "cf_clearance=clear-stub") {
		t.Fatalf("the retried login must carry the solved pair: %+v", loginReqs[1])
	}
	trackerReqs := f.reqsOf("/forum/tracker.php")
	if len(trackerReqs) != 1 {
		t.Fatalf("the clearance from the login solve must cover the search, got %d tracker requests", len(trackerReqs))
	}
	if !strings.Contains(trackerReqs[0].Cookie, "cf_clearance=clear-stub") || !strings.Contains(trackerReqs[0].Cookie, "bb_data=") {
		t.Fatalf("the search must carry the session and the clearance together: %+v", trackerReqs[0])
	}
}

// A challenged .torrent download solves once, and the retry stages the magnet.
func TestFetchSolvesChallengeOnce(t *testing.T) {
	f := newFixture(t)
	stub := f.withChallenge("dl")
	if _, err := f.runFetch(map[string]any{"topic_id": 1001}); err != nil {
		t.Fatal(err)
	}
	if n := stub.solveCount(); n != 1 {
		t.Fatalf("want exactly 1 solve, got %d", n)
	}
	reqs := f.reqsOf("/forum/dl.php")
	if len(reqs) != 2 {
		t.Fatalf("want 2 dl requests (challenged + retry), got %d", len(reqs))
	}
	if reqs[1].UA != "Mozilla/5.0 (stub solver)" || !strings.Contains(reqs[1].Cookie, "cf_clearance=clear-stub") {
		t.Fatalf("the retried download must carry the solved pair: %+v", reqs[1])
	}
}

// A challenge with no solver wired is an honest dead end that names both
// facts: the site demanded a Cloudflare challenge, and FlareSolverr is not
// configured.
func TestChallengeWithoutSolverNamesBothFacts(t *testing.T) {
	f := newFixture(t)
	f.fake.enableChallenge("tracker") // challenge mode on, no Solver wired
	_, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err == nil {
		t.Fatal("want an error when a challenge cannot be solved")
	}
	for _, want := range []string{"Cloudflare", "not configured"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the error must mention %q: %v", want, err)
		}
	}
}

// A solver that fails (here: one that reports itself not configured) must
// surface its own reason, again naming both facts.
func TestChallengeWithFailingSolverSurfacesItsError(t *testing.T) {
	f := newFixture(t)
	stub := f.withChallenge("tracker")
	stub.err = errors.New("FlareSolverr is not configured — Settings → Integrations.")
	_, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err == nil {
		t.Fatal("want an error when the solver fails")
	}
	for _, want := range []string{"Cloudflare", "not configured"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the error must mention %q: %v", want, err)
		}
	}
}

// A challenge that survives its solve is an honest failure, not a loop.
func TestChallengeSurvivingSolveIsHonest(t *testing.T) {
	f := newFixture(t)
	f.withChallenge("tracker")
	f.fake.cfValue = "never-matches" // the clearance can never validate
	_, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"})
	if err == nil || !strings.Contains(err.Error(), "even after one FlareSolverr solve") {
		t.Fatalf("want the honest one-solve-tried error, got %v", err)
	}
}

// Concurrent searches challenged together must solve exactly once: callers
// that queue behind the running solve reuse its clearance instead of starting
// a second browser.
func TestConcurrentChallengedSearchSolvesOnce(t *testing.T) {
	f := newFixture(t)
	stub := f.withChallenge("tracker")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.svc.search(context.Background(), SearchQuery{Query: "ubuntu"}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := stub.solveCount(); n != 1 {
		t.Fatalf("concurrent challenges must collapse into exactly 1 solve, got %d", n)
	}
}

// isChallenge, the pure detector: header-driven, body-driven and the negative
// cases — a plain 403 is an ordinary failure, and a 200 with challenge
// markers is a served page, not an interstitial.
func TestIsChallenge(t *testing.T) {
	hdr := func(pairs ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(pairs); i += 2 {
			h.Set(pairs[i], pairs[i+1])
		}
		return h
	}
	cases := []struct {
		name   string
		status int
		header http.Header
		body   string
		want   bool
	}{
		{"header-driven 403", http.StatusForbidden, hdr("Cf-Mitigated", "challenge"), "", true},
		{"header marker case-insensitive", http.StatusServiceUnavailable, hdr("cf-mitigated", "Challenge"), "", true},
		{"header marker must say challenge", http.StatusForbidden, hdr("Cf-Mitigated", "none"), "", false},
		{"body-driven 503", http.StatusServiceUnavailable, hdr(), `<html>Just a moment...</html>`, true},
		{"ddos-guard body marker", http.StatusForbidden, hdr(), `<html>ddos-guard</html>`, true},
		{"cf script marker", http.StatusForbidden, hdr(), `<script>__cf_chl_opt</script>`, true},
		{"challenge-platform marker", http.StatusForbidden, hdr(), `<script src="/cdn-cgi/challenge-platform/h/b/ord/"></script>`, true},
		{"cf-browser-verification marker", http.StatusForbidden, hdr(), `<script>cf-browser-verification</script>`, true},
		{"403 without markers is not a challenge", http.StatusForbidden, hdr(), `<html>access denied</html>`, false},
		{"200 with markers is not a challenge", http.StatusOK, hdr("Cf-Mitigated", "challenge"), "", false},
		{"429 is rate limiting, not a challenge", http.StatusTooManyRequests, hdr(), "Just a moment", false},
		{"marker past the sniff bound is not seen", http.StatusServiceUnavailable, hdr(),
			strings.Repeat("x", 64<<10) + "Just a moment", false},
	}
	for _, c := range cases {
		if got := isChallenge(c.status, c.header, []byte(c.body)); got != c.want {
			t.Fatalf("%s: isChallenge = %v, want %v", c.name, got, c.want)
		}
	}
}
