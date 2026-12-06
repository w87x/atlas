package tvmaze

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/db"
	"atlas/internal/netguard"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// ── canned TVMaze payloads ──────────────────────────────────────────────────

var (
	cannedSeverance = map[string]any{
		"id": 169, "name": "Severance", "status": "Running", "premiered": "2022-02-18",
		"webChannel": map[string]any{"name": "Apple TV+"},
		"summary":    "<p>Mark Scout leads a team at Lumon Industries, whose employees have surgically divided their memories.</p>",
	}
	cannedCeremony = map[string]any{
		"id": 3188002, "season": 2, "number": 7, "airdate": "2025-01-17", "name": "Ceremony",
		"summary": "<p>Innies plan their boldest move yet.</p>",
	}
	cannedSilo = map[string]any{
		"id": 43155, "name": "Silo", "status": "Between Seasons", "premiered": "2023-05-05",
		"webChannel": map[string]any{"name": "Apple TV+"},
		"summary":    "<p>The last ten thousand people on Earth live in a mile-deep silo.</p>",
	}
	cannedBear = map[string]any{
		"id": 46583, "name": "The Bear", "status": "Running", "premiered": "2022-06-23",
		"network": map[string]any{"name": "FX"},
		"summary": "<p>A young fine-dining chef comes home to run his family's sandwich shop.</p>",
	}
	cannedOld = map[string]any{"id": 512, "name": "Old Show", "status": "Ended"}
)

// cannedBroken is a show whose API endpoints the fixtures can make fail.
var cannedBroken = map[string]any{"id": 555, "name": "Broken", "status": "Running"}

// jsonOf renders a canned payload; a panic here means a malformed fixture.
func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// searchPayload wraps shows in TVMaze's search reply shape.
func searchPayload(shows ...map[string]any) string {
	arr := make([]map[string]any, len(shows))
	for i, s := range shows {
		arr[i] = map[string]any{"score": 0.9, "show": s}
	}
	return jsonOf(arr)
}

// showWithNext copies show and embeds ep as its nextepisode.
func showWithNext(show map[string]any, ep map[string]any) string {
	clone := map[string]any{}
	for k, v := range show {
		clone[k] = v
	}
	clone["_embedded"] = map[string]any{"nextepisode": ep}
	return jsonOf(clone)
}

// epList renders an episode array. Each spec is "season|number|airdate|name";
// an empty number means a special (episode number null).
func epList(specs ...string) string {
	var eps []map[string]any
	for i, spec := range specs {
		parts := strings.Split(spec, "|")
		ep := map[string]any{"id": 90000 + i, "season": atoi(parts[0]), "name": parts[3], "summary": "<p>Recap.</p>"}
		if parts[1] == "" {
			ep["number"] = nil
		} else {
			ep["number"] = atoi(parts[1])
		}
		ep["airdate"] = parts[2]
		eps = append(eps, ep)
	}
	return jsonOf(eps)
}

func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

// utcDate is the airdate n days from now, in the UTC day space the schedule
// window uses; utcDay renders it the way schedule headers do.
func utcDate(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format("2006-01-02") }

func utcDay(n int) string {
	t, _ := time.Parse("2006-01-02", utcDate(n))
	return t.Format("Mon Jan 02, 2006")
}

// ── fixture ─────────────────────────────────────────────────────────────────

// fixture is a registered tool set around a canned TVMaze and a fresh test
// database. The fake runs on 127.0.0.1, so the client allows private
// destinations exactly like the jackett fixture does.
type fixture struct {
	t   *testing.T
	d   *db.DB
	svc *Service
	reg *tools.Registry
}

// corpus is the canned show set most tests share. withNext serves Severance
// with an embedded nextepisode; missing IDs answer 404.
func corpus(withNext bool, failing map[int]bool) (map[string]string, map[int]string, map[int]string) {
	searches := map[string]string{
		"severance": searchPayload(cannedSeverance),
		"silo":      searchPayload(cannedSilo),
		"the bear":  searchPayload(cannedBear),
		"old show":  searchPayload(cannedOld),
	}
	severance := jsonOf(cannedSeverance)
	if withNext {
		severance = showWithNext(cannedSeverance, cannedCeremony)
	}
	episodes := map[int]string{
		169:   epList("4|1|"+utcDate(0)+"|Good Morning", "4|2|"+utcDate(3)+"|Goodbye", "3|9|"+utcDate(-30)+"|Past Episode", "3|9||No Date"),
		46583: epList("3|10|"+utcDate(1)+"|The Funeral", "0||"+utcDate(2)+"|Winter Special"),
		43155: epList("3|1|" + utcDate(40) + "|The Strike"),
		512:   epList("2|5|" + utcDate(-100) + "|Finale"),
	}
	return searches, map[int]string{
		169:   severance,
		43155: jsonOf(cannedSilo),
		46583: jsonOf(cannedBear),
		512:   jsonOf(cannedOld),
	}, episodes
}

// fakeAPI builds a canned TVMaze: search replies by query, show records and
// episode lists by ID. A missing ID answers 404, a query without an entry an
// empty result array. nextFails makes the ?embed=nextepisode lookup answer
// 500 (the plain /shows/{id} still serves, so the show can be added);
// epsFails does the same for a show's episode list.
func fakeAPI(searches map[string]string, shows map[int]string, episodes map[int]string, nextFails, epsFails map[int]bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/search/shows", func(w http.ResponseWriter, r *http.Request) {
		if body, ok := searches[r.URL.Query().Get("q")]; ok {
			fmt.Fprint(w, body)
			return
		}
		fmt.Fprint(w, "[]")
	})
	mux.HandleFunc("/shows/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if r.URL.Query().Get("embed") == "nextepisode" && nextFails[id] {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, ok := shows[id]
		if !ok {
			http.NotFound(w, nil)
			return
		}
		fmt.Fprint(w, body)
	})
	mux.HandleFunc("/shows/{id}/episodes", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if epsFails[id] {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, ok := episodes[id]
		if !ok {
			http.NotFound(w, nil)
			return
		}
		fmt.Fprint(w, body)
	})
	return mux
}

func newFixture(t *testing.T, h http.Handler) *fixture {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	d := testutil.DB(t)
	svc := New(d.Pool)
	svc.baseURL = srv.URL
	svc.client = netguard.Client(true, clientTimeout)
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)
	return &fixture{t: t, d: d, svc: svc, reg: reg}
}

func (f *fixture) call(tool string, args any) (string, error) {
	f.t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	tl, ok := f.reg.Get(tool)
	if !ok {
		f.t.Fatalf("tool %q was not registered", tool)
	}
	return tl.Run(context.Background(), &tools.Env{Agent: "t"}, b)
}

func (f *fixture) must(tool string, args any) string {
	f.t.Helper()
	out, err := f.call(tool, args)
	if err != nil {
		f.t.Fatalf("%s: %v", tool, err)
	}
	return out
}

// add tracks shows by TVMaze ID, in the given order.
func (f *fixture) add(ids ...int) {
	f.t.Helper()
	for _, id := range ids {
		f.must("tv_add_show", map[string]any{"show": strconv.Itoa(id)})
	}
}

// rows reads the raw watchlist, bypassing the store methods.
func (f *fixture) rows() []trackedShow {
	f.t.Helper()
	rows, err := f.d.Query(context.Background(), `SELECT tvmaze_id, name FROM tvmaze_watchlist ORDER BY added_at, tvmaze_id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []trackedShow
	for rows.Next() {
		var t trackedShow
		if err := rows.Scan(&t.ID, &t.Name); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// ── tests ───────────────────────────────────────────────────────────────────

func TestSearchRendersMatches(t *testing.T) {
	payload := searchPayload(cannedSeverance, cannedSilo)
	var mu sync.Mutex
	var gotQ string
	mux := http.NewServeMux()
	mux.HandleFunc("/search/shows", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQ = r.URL.Query().Get("q")
		mu.Unlock()
		fmt.Fprint(w, payload)
	})
	f := newFixture(t, mux)

	out := f.must("tv_search", map[string]any{"query": "Severance & Company"})
	mu.Lock()
	q := gotQ
	mu.Unlock()
	if q != "Severance & Company" {
		t.Errorf("search query sent as %q, want the raw query correctly escaped", q)
	}
	want := "TVMaze search results for \"Severance & Company\":\n\n" +
		"• Severance  (ID 169) — best match\n" +
		fmt.Sprintf("  Status: %-12s Network: %s\n", "Running", "Apple TV+") +
		"  Premiered: 2022-02-18\n" +
		"  Mark Scout leads a team at Lumon Industries, whose employees have surgically divided their memories.\n\n" +
		"• Silo  (ID 43155)\n" +
		fmt.Sprintf("  Status: %-12s Network: %s\n", "Between Seasons", "Apple TV+") +
		"  Premiered: 2023-05-05\n" +
		"  The last ten thousand people on Earth live in a mile-deep silo."
	if out != want {
		t.Errorf("search output:\n%s\nwant:\n%s", out, want)
	}
}

func TestSearchNoResultsAndRequiredQuery(t *testing.T) {
	f := newFixture(t, fakeAPI(nil, nil, nil, nil, nil))
	if out := f.must("tv_search", map[string]any{"query": "zzz"}); out != `No shows found for "zzz".` {
		t.Errorf("output = %q, want the no-results line", out)
	}
	if _, err := f.call("tv_search", map[string]any{"query": ""}); err == nil || !strings.Contains(err.Error(), "query is required") {
		t.Errorf("empty query err = %v, want the required-query error", err)
	}
}

func TestAddShowByNameResolvesTopMatch(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))

	if out := f.must("tv_add_show", map[string]any{"show": "severance"}); out != "Added Severance (ID 169) to tracked shows." {
		t.Errorf("output = %q, want the added line", out)
	}
	rows := f.rows()
	if len(rows) != 1 || rows[0].ID != 169 || rows[0].Name != "Severance" {
		t.Errorf("watchlist rows = %+v, want one row {169 Severance}", rows)
	}
}

func TestAddShowByIDResolveAndNotFound(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))

	f.add(169)
	if rows := f.rows(); len(rows) != 1 || rows[0].Name != "Severance" {
		t.Errorf("add by ID rows = %+v, want the resolved name stored", rows)
	}
	if _, err := f.call("tv_add_show", map[string]any{"show": "999999"}); err == nil || !strings.Contains(err.Error(), "show ID 999999: not found") {
		t.Errorf("bad ID err = %v, want the not-found guidance", err)
	}
	if _, err := f.call("tv_add_show", map[string]any{"show": "zzz"}); err == nil || !strings.Contains(err.Error(), `no show found for "zzz" — use tv_search to find the exact name`) {
		t.Errorf("bad name err = %v, want the tv_search guidance", err)
	}
	if _, err := f.call("tv_add_show", map[string]any{"show": " "}); err == nil || !strings.Contains(err.Error(), "show name or ID is required") {
		t.Errorf("blank err = %v, want the required error", err)
	}
	if n := len(f.rows()); n != 1 {
		t.Errorf("%d rows after the failed adds, want the single successful one", n)
	}
}

func TestAddDuplicateShow(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))

	f.add(169)
	out := f.must("tv_add_show", map[string]any{"show": "severance"})
	if out != "Severance (ID 169) is already in the tracked list." {
		t.Errorf("output = %q, want the already-tracked line", out)
	}
	if n := len(f.rows()); n != 1 {
		t.Errorf("%d rows after duplicate adds, want 1", n)
	}
}

func TestRemoveShowByIDAndName(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))

	f.add(169, 43155)
	if out := f.must("tv_remove_show", map[string]any{"show": "SEVERANCE"}); out != "Removed Severance (ID 169) from tracked shows." {
		t.Errorf("output = %q, want the removed-by-name line", out)
	}
	if out := f.must("tv_remove_show", map[string]any{"show": "43155"}); out != "Removed Silo (ID 43155) from tracked shows." {
		t.Errorf("output = %q, want the removed-by-ID line", out)
	}
	if n := len(f.rows()); n != 0 {
		t.Errorf("%d rows after removes, want 0", n)
	}
	if _, err := f.call("tv_remove_show", map[string]any{"show": "nope"}); err == nil ||
		!strings.Contains(err.Error(), `No tracked show matched "nope".`) || !strings.Contains(err.Error(), "tv_list_shows") {
		t.Errorf("err = %v, want the no-match guidance naming tv_list_shows", err)
	}
}

func TestListShowsGolden(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))

	if out := f.must("tv_list_shows", nil); out != "No shows are currently tracked." {
		t.Errorf("empty output = %q, want the empty line", out)
	}
	f.add(169, 43155, 46583)
	want := "Currently tracked shows:\n\n" +
		"  1. Severance  (ID 169)\n" +
		"  2. Silo  (ID 43155)\n" +
		"  3. The Bear  (ID 46583)"
	if out := f.must("tv_list_shows", nil); out != want {
		t.Errorf("output = %q, want:\n%s", out, want)
	}
}

func TestNextEpisodeFormatGolden(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	shows[555] = jsonOf(cannedBroken)
	f := newFixture(t, fakeAPI(searches, shows, episodes, map[int]bool{555: true}, nil))
	f.add(169, 43155, 555)

	// The exact block downstream search flows parse: "Show Name SxxEyy" plus
	// airdate strings; shows with nothing upcoming explain themselves, and a
	// show the API fails on becomes an inline note, not a hard failure.
	want := "• Severance\n" +
		"  S02E07 – Ceremony  airs 2025-01-17\n" +
		"  Innies plan their boldest move yet.\n\n" +
		"• Silo — no upcoming episodes (status: Between Seasons)\n\n" +
		"• Broken: could not fetch data (TVMaze API: HTTP 500)"
	if out := f.must("tv_get_next_episode", nil); out != want {
		t.Errorf("next episode output:\n%s\nwant:\n%s", out, want)
	}

	// A single show by ID resolves without touching the watchlist.
	f2 := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	if out := f2.must("tv_get_next_episode", map[string]any{"show": "169"}); out != "• Severance\n"+
		"  S02E07 – Ceremony  airs 2025-01-17\n"+
		"  Innies plan their boldest move yet." {
		t.Errorf("single-show output:\n%s", out)
	}
	if rows := f2.rows(); len(rows) != 0 {
		t.Errorf("single-show lookup rows = %+v, want it to leave the watchlist alone", rows)
	}
}

func TestNextEpisodeNoUpcomingAndUnresolvedShow(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	f.add(43155)

	if out := f.must("tv_get_next_episode", nil); out != "No upcoming episodes found for any of the tracked shows." {
		t.Errorf("output = %q, want the nothing-upcoming line", out)
	}
	_, err := f.call("tv_get_next_episode", map[string]any{"show": "zzz"})
	if err == nil || !strings.Contains(err.Error(), "use tv_search") {
		t.Errorf("bad show err = %v, want resolution guidance", err)
	}
}

func TestNextEpisodeEmptyWatchlist(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	_, err := f.call("tv_get_next_episode", nil)
	if err == nil || !strings.Contains(err.Error(), "no shows are tracked yet — add one with tv_add_show") {
		t.Errorf("err = %v, want the empty-watchlist guidance", err)
	}
}

func TestScheduleWindowAndFormat(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	f.add(169, 43155, 46583)

	// Default 30 days: today's and near-future episodes in, a month-old one
	// and Silo's +40 out; specials render as "S00 Special – name".
	want := "Upcoming episodes — next 30 days:\n" +
		"\n" + utcDay(0) + "\n" +
		fmt.Sprintf("  • %-28s %s\n", "Severance", "S04E01 – Good Morning") +
		"\n" + utcDay(1) + "\n" +
		fmt.Sprintf("  • %-28s %s\n", "The Bear", "S03E10 – The Funeral") +
		"\n" + utcDay(2) + "\n" +
		fmt.Sprintf("  • %-28s %s\n", "The Bear", "S00 Special – Winter Special") +
		"\n" + utcDay(3) + "\n" +
		fmt.Sprintf("  • %-28s %s", "Severance", "S04E02 – Goodbye")
	if out := f.must("tv_get_schedule", nil); out != want {
		t.Errorf("schedule output:\n%s\nwant:\n%s", out, want)
	}

	// days=2 cuts the window at today+2 (inclusive); days=400 caps at 365,
	// which brings Silo's +40 episode back in.
	want2 := "Upcoming episodes — next 2 days:\n" +
		"\n" + utcDay(0) + "\n" +
		fmt.Sprintf("  • %-28s %s\n", "Severance", "S04E01 – Good Morning") +
		"\n" + utcDay(1) + "\n" +
		fmt.Sprintf("  • %-28s %s\n", "The Bear", "S03E10 – The Funeral") +
		"\n" + utcDay(2) + "\n" +
		fmt.Sprintf("  • %-28s %s", "The Bear", "S00 Special – Winter Special")
	if out := f.must("tv_get_schedule", map[string]any{"days": 2}); out != want2 {
		t.Errorf("2-day schedule:\n%s\nwant:\n%s", out, want2)
	}
	out := f.must("tv_get_schedule", map[string]any{"days": 400})
	if !strings.Contains(out, "next 365 days:") || !strings.Contains(out, "S03E01 – The Strike") {
		t.Errorf("365-cap schedule = %q, want the 365 header and Silo's episode", out)
	}
}

func TestScheduleNoneInWindowAndSkippedShow(t *testing.T) {
	searches, shows, episodes := corpus(false, nil)
	shows[555] = jsonOf(cannedBroken)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, map[int]bool{555: true}))
	f.add(512)

	if out := f.must("tv_get_schedule", nil); out != "No episodes scheduled in the next 30 days for tracked shows." {
		t.Errorf("output = %q, want the nothing-scheduled line", out)
	}
	f.add(555)
	out := f.must("tv_get_schedule", nil)
	want := "No episodes scheduled in the next 30 days for tracked shows.\n\n" +
		"Warnings:\n- Broken: TVMaze API: HTTP 500"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
}

func TestScheduleEmptyWatchlist(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	_, err := f.call("tv_get_schedule", nil)
	if err == nil || !strings.Contains(err.Error(), "no shows are tracked yet — add one with tv_add_show") {
		t.Errorf("err = %v, want the empty-watchlist guidance", err)
	}
}

func TestConcurrentToolCalls(t *testing.T) {
	searches, shows, episodes := corpus(true, nil)
	f := newFixture(t, fakeAPI(searches, shows, episodes, nil, nil))
	f.add(169) // the reads need at least one tracked show

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				if _, err := f.call("tv_add_show", map[string]any{"show": "severance"}); err != nil {
					t.Errorf("concurrent add: %v", err)
				}
			case 1:
				if _, err := f.call("tv_list_shows", nil); err != nil {
					t.Errorf("concurrent list: %v", err)
				}
			case 2:
				if _, err := f.call("tv_get_next_episode", nil); err != nil {
					t.Error(err)
				}
			case 3:
				if _, err := f.call("tv_get_schedule", nil); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
	if rows := f.rows(); len(rows) != 1 || rows[0].ID != 169 {
		t.Errorf("rows = %+v after concurrent duplicate adds, want the single show", rows)
	}
}
