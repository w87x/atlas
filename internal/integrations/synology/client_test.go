package synology

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"assistant/internal/settings"
)

// newTestClient points a DSM client at h with both Task APIs discovered, so
// dsAPI() picks DS2 exactly as it does against a real DSM 7. Tests that need
// the DS1 dialect delete the DS2 entry from the returned client's apiMap.
func newTestClient(t *testing.T, h http.HandlerFunc, ds2 bool) (*dsmClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newDSMClient(settings.Synology{
		URL: srv.URL, Account: "u", Password: "p",
		Volume: "volume1", InsecureTLS: true, AllowPrivate: true, TimeoutSeconds: 5,
	}, srv.URL, srv.Client())
	c.sid = "test-sid"
	if ds2 {
		c.apiMap["SYNO.DownloadStation2.Task"] = apiInfo{Path: "DownloadStation/entry.cgi", MaxVersion: 2}
		c.apiMap["SYNO.DownloadStation2.Task.Complete"] = apiInfo{Path: "DownloadStation/task_complete.cgi", MaxVersion: 1}
	}
	return c, srv
}

// svcFor wraps a client in a Service without a link store; staged-token
// behavior is covered by the registry-level tests.
func svcFor(c *dsmClient) *Service {
	s := &Service{}
	s.cl, s.key = c, "test"
	return s
}

// TestReLoginDeduplicatesConcurrentCallers: a session expiring is usually
// noticed by several concurrent tool calls at once, each of which would
// otherwise call login() independently — a burst of near-simultaneous logins
// from one IP looks like credential stuffing to DSM's Auto Block security
// feature, which can block the source IP outright (error 407) until an
// admin clears it. reLogin must collapse concurrent callers into one attempt.
func TestReLoginDeduplicatesConcurrentCallers(t *testing.T) {
	var loginCalls int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "login" {
			atomic.AddInt32(&loginCalls, 1)
			fmt.Fprint(w, `{"success":true,"data":{"sid":"fresh-sid"}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"data":{}}`)
	}, true)
	c.sid = "stale-sid"

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.reLogin(context.Background(), "stale-sid")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("reLogin[%d] = %v, want nil", i, err)
		}
	}
	if got := atomic.LoadInt32(&loginCalls); got != 1 {
		t.Errorf("login endpoint hit %d times, want exactly 1", got)
	}
	if got := c.sessionID(); got != "fresh-sid" {
		t.Errorf("sid = %q, want the refreshed value", got)
	}
}

// TestReLoginSkipsIfAlreadyRefreshed: if the sid no longer matches the stale
// value a caller observed, someone else already re-authenticated — reLogin
// must not log in again on top of that.
func TestReLoginSkipsIfAlreadyRefreshed(t *testing.T) {
	var loginCalls int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "login" {
			atomic.AddInt32(&loginCalls, 1)
			fmt.Fprint(w, `{"success":true,"data":{"sid":"newer-sid"}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"data":{}}`)
	}, true)
	c.sid = "already-current-sid"

	if err := c.reLogin(context.Background(), "stale-sid"); err != nil {
		t.Fatalf("reLogin: %v", err)
	}
	if got := atomic.LoadInt32(&loginCalls); got != 0 {
		t.Errorf("login endpoint hit %d times, want 0 (sid was already refreshed)", got)
	}
	if got := c.sessionID(); got != "already-current-sid" {
		t.Errorf("sid = %q, want it left alone", got)
	}
}

func TestTaskIDParamsEncoding(t *testing.T) {
	// DS2 takes a JSON array; DS1 takes the same ids comma-joined.
	ds2, alt := taskIDParams("SYNO.DownloadStation2.Task", 2, "pause", []string{"dbid_1", "dbid_2"})
	if got, want := ds2.Get("id"), `["dbid_1","dbid_2"]`; got != want {
		t.Errorf("DS2 id = %s, want %s", got, want)
	}
	if got, want := alt.Get("id"), "dbid_1,dbid_2"; got != want {
		t.Errorf("DS2 fallback id = %s, want %s", got, want)
	}

	ds1, alt1 := taskIDParams("SYNO.DownloadStation.Task", 3, "pause", []string{"dbid_1", "dbid_2"})
	if got, want := ds1.Get("id"), "dbid_1,dbid_2"; got != want {
		t.Errorf("DS1 id = %s, want %s", got, want)
	}
	if alt1 != nil {
		t.Errorf("DS1 should have no fallback form, got %v", alt1)
	}
}

func TestDSTaskStatusUnmarshal(t *testing.T) {
	// DS1 reports status as a string, DS2 as a numeric code; both must land
	// on the same canonical vocabulary.
	var tasks []dsTask
	body := `[{"id":"a","status":"downloading"},{"id":"b","status":5},{"id":"c","status":103}]`
	if err := json.Unmarshal([]byte(body), &tasks); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := []dsTaskStatus{"downloading", "finished", "error"}
	for i, w := range want {
		if tasks[i].Status != w {
			t.Errorf("task %d status = %q, want %q", i, tasks[i].Status, w)
		}
	}
}

func TestTaskBucketKeepsUnknownStates(t *testing.T) {
	cases := map[dsTaskStatus]string{
		"downloading":   "downloading",
		"extracting":    "downloading",
		"waiting":       "waiting",
		"paused":        "paused",
		"finished":      "finished",
		"downloaded":    "finished",
		"seeding":       "seeding",
		"error":         "error",
		"unknown(42)":   "other",
		"captcha_neded": "other",
	}
	for status, want := range cases {
		if got := taskBucket(status); got != want {
			t.Errorf("taskBucket(%q) = %q, want %q", status, got, want)
		}
	}
}

// TestCallDSFallback: when DSM rejects the documented DS2 encoding as an
// invalid parameter, the DS1-style form is retried and its result used.
func TestCallDSFallback(t *testing.T) {
	var seen []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		seen = append(seen, id)
		if strings.HasPrefix(id, "[") {
			w.Write([]byte(`{"success":false,"error":{"code":101}}`))
			return
		}
		w.Write([]byte(`{"success":true}`))
	}, true)

	p, alt := taskIDParams("SYNO.DownloadStation2.Task", 2, "pause", []string{"dbid_1"})
	if _, err := c.callDS(context.Background(), "DownloadStation/entry.cgi", p, alt); err != nil {
		t.Fatalf("callDS: %v", err)
	}
	if len(seen) != 2 || seen[0] != `["dbid_1"]` || seen[1] != "dbid_1" {
		t.Errorf("requests = %v, want the JSON form then the plain one", seen)
	}
}

// TestCallDSKeepsFirstError: a parameter DSM rejects in both dialects reports
// the original error, not the fallback's.
func TestCallDSKeepsFirstError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"success":false,"error":{"code":101}}`))
	}, true)
	p, alt := taskIDParams("SYNO.DownloadStation2.Task", 2, "pause", []string{"dbid_1"})
	_, err := c.callDS(context.Background(), "DownloadStation/entry.cgi", p, alt)
	if err == nil {
		t.Fatal("expected an error when both forms are rejected")
	}
	if !strings.Contains(err.Error(), "invalid parameter (101)") {
		t.Errorf("error = %v, want the DSM 101 message", err)
	}
}

// TestJSONParamDoesNotHTMLEscape is the regression guard for a corruption bug
// with no visible symptom on this side of the wire: encoding/json escapes &,
// < and > by default, and DSM does not decode those escapes. A magnet reached
// Download Station with a literal & wherever an & belonged, truncating or
// mangling the task. The bytes must arrive as themselves.
func TestJSONParamDoesNotHTMLEscape(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:abc&dn=Some+Movie&tr=udp://tracker:80"
	got := jsonParam([]string{magnet})

	if strings.Contains(got, "u0026") {
		t.Errorf("jsonParam = %s, want a literal ampersand, not its \\u0026 escape", got)
	}
	if !strings.Contains(got, "&dn=") || !strings.Contains(got, "&tr=") {
		t.Errorf("jsonParam = %s, want every & preserved", got)
	}
	if got != `["`+magnet+`"]` {
		t.Errorf("jsonParam = %s, want %s", got, `["`+magnet+`"]`)
	}
	if strings.HasSuffix(got, "\n") {
		t.Error("jsonParam ends with a newline, which can't go in a query parameter")
	}

	// Angle brackets get the same treatment, and it still has to be valid JSON.
	if got := jsonParam("a<b>c&d"); got != `"a<b>c&d"` {
		t.Errorf("jsonParam = %s, want unescaped punctuation", got)
	}
	var round []string
	if err := json.Unmarshal([]byte(jsonParam([]string{magnet})), &round); err != nil || round[0] != magnet {
		t.Errorf("round trip failed: %v, %v", round, err)
	}
}

// TestDSAddSendsMagnetUnescaped checks the same property at the tool boundary,
// on the exact shape of URI that triggered it: a real magnet with &-separated
// trackers, inspected as it goes onto the wire rather than after decoding.
func TestDSAddSendsMagnetUnescaped(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:deadbeef&dn=Ubuntu+24.04&tr=udp%3A%2F%2Ftracker%3A1337"
	var rawQuery string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		w.Write([]byte(`{"success":true,"data":{"task_id":["dbid_1"]}}`))
	}, true)

	if _, err := dsAdd(context.Background(), svcFor(c), c, magnet, ""); err != nil {
		t.Fatalf("ds_add: %v", err)
	}
	if strings.Contains(rawQuery, "u0026") {
		t.Errorf("request query carries an escaped ampersand: %s", rawQuery)
	}
	parsed, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse query: %v", err)
	}
	if got := decodeURLParam(t, parsed.Get("url")); got != magnet {
		t.Errorf("DSM would receive %q, want %q", got, magnet)
	}
}

func TestDSAddQuotesDS2Params(t *testing.T) {
	var got url.Values
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "getconfig" {
			fmt.Fprint(w, `{"success":true,"data":{"default_destination":"/volume1/downloads/movies"}}`)
			return
		}
		got = r.URL.Query()
		w.Write([]byte(`{"success":true,"data":{"task_id":["dbid_9"]}}`))
	}, true)

	if _, err := dsAdd(context.Background(), svcFor(c), c, "magnet:?xt=urn:btih:abc", "/downloads/movies"); err != nil {
		t.Fatalf("ds_add: %v", err)
	}
	for param, want := range map[string]string{
		"type":        `"url"`,
		"destination": `"downloads/movies"`,
		"url":         `["magnet:?xt=urn:btih:abc"]`,
		"create_list": "false",
	} {
		if got.Get(param) != want {
			t.Errorf("%s = %s, want %s", param, got.Get(param), want)
		}
	}
}

// TestDownloadDestinationForms: both dialects, every accepted destination
// spelling, and the API-resolved default (which must be canonicalized like a
// user-supplied one before it goes on the wire).
func TestDownloadDestinationForms(t *testing.T) {
	for _, ds2 := range []bool{false, true} {
		for _, dest := range []string{"downloads/movies", "/downloads/movies", "/volume1/downloads/movies", "/downloads/movies/", ""} {
			t.Run(fmt.Sprint(ds2, dest), func(t *testing.T) {
				c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
					q := r.URL.Query()
					if q.Get("method") == "getconfig" {
						fmt.Fprint(w, `{"success":true,"data":{"default_destination":"/volume1/downloads/movies"}}`)
						return
					}
					want := "downloads/movies"
					if dest == "" && !ds2 {
						want = ""
					}
					if ds2 {
						want = `"` + want + `"`
					}
					if got := q.Get("destination"); got != want {
						t.Errorf("ds2=%t input=%q: got %q want %q", ds2, dest, got, want)
					}
					fmt.Fprint(w, `{"success":true,"data":{}}`)
				}, ds2)
				out, err := dsAdd(context.Background(), svcFor(c), c, "magnet:?xt=urn:btih:abc", func() string {
					if dest == "" {
						return ""
					}
					canonical, err := sharePath("volume1", dest)
					if err != nil {
						t.Fatal(err)
					}
					return canonical
				}())
				if err != nil {
					t.Fatalf("ds_add: %v", err)
				}
				_ = out
			})
		}
	}
}

// decodeURLParam unwraps DS2's JSON-array url parameter back to the single
// URI it carries, so assertions compare the URI DSM will actually see rather
// than its JSON spelling.
func decodeURLParam(t *testing.T, param string) string {
	t.Helper()
	var got []string
	if err := json.Unmarshal([]byte(param), &got); err != nil {
		t.Fatalf("url param %q is not a JSON array: %v", param, err)
	}
	if len(got) != 1 {
		t.Fatalf("url param %q carries %d URIs, want 1", param, len(got))
	}
	return got[0]
}

func TestListTasksRequestsExtras(t *testing.T) {
	var got url.Values
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Write([]byte(`{"success":true,"data":{"tasks":[]}}`))
	}, true)
	if _, err := c.listTasks(context.Background()); err != nil {
		t.Fatalf("listTasks: %v", err)
	}
	if want := `["transfer","detail"]`; got.Get("additional") != want {
		t.Errorf("additional = %s, want %s", got.Get("additional"), want)
	}
}

// TestListTasksReadsBothResponseShapes: DS1 returns the array as "tasks",
// DS2 as "task". Reading only one spelling makes ds_list report an empty
// Download Station while downloads are running.
func TestListTasksReadsBothResponseShapes(t *testing.T) {
	for _, key := range []string{"tasks", "task"} {
		t.Run(key, func(t *testing.T) {
			c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"success":true,"data":{"total":1,"%s":[
					{"id":"dbid_1","title":"ubuntu.iso","status":2,"size":100}]}}`, key)
			}, true)
			tasks, err := c.listTasks(context.Background())
			if err != nil {
				t.Fatalf("listTasks: %v", err)
			}
			if len(tasks) != 1 || tasks[0].Title != "ubuntu.iso" {
				t.Errorf("data.%s: got %d task(s) %+v, want the one task", key, len(tasks), tasks)
			}
		})
	}
}

// TestListTasksPagesThroughTotal: a Download Station with more tasks than one
// page must come back whole, not cut at the first page.
func TestListTasksPagesThroughTotal(t *testing.T) {
	total := dsListPageSize + 20
	requests := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		offset := 0
		fmt.Sscan(r.URL.Query().Get("offset"), &offset)
		var sb strings.Builder
		for i := offset; i < total && i < offset+dsListPageSize; i++ {
			if sb.Len() > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"id":"dbid_%d","title":"t%d","status":2}`, i, i)
		}
		fmt.Fprintf(w, `{"success":true,"data":{"total":%d,"task":[%s]}}`, total, sb.String())
	}, true)

	tasks, err := c.listTasks(context.Background())
	if err != nil {
		t.Fatalf("listTasks: %v", err)
	}
	if len(tasks) != total {
		t.Errorf("got %d task(s), want %d", len(tasks), total)
	}
	if requests != 2 {
		t.Errorf("made %d requests, want 2 pages", requests)
	}
}

// TestListTasksFailsLoudlyOnUnknownShape: if DSM counts tasks this code can't
// read, that must surface as an error. "No tasks found." would be a wrong
// answer wearing the costume of a working tool.
func TestListTasksFailsLoudlyOnUnknownShape(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"success":true,"data":{"total":3,"items":[{"id":"dbid_1"}]}}`))
	}, true)
	_, err := c.listTasks(context.Background())
	if err == nil {
		t.Fatal("want an error when DSM reports tasks that couldn't be parsed")
	}
	if !strings.Contains(err.Error(), "3 task(s)") {
		t.Errorf("error = %v, want it to name the count DSM reported", err)
	}
}

// TestClearCompletedOnlyDeletesFinished is the regression guard for the
// reason ds_clear_completed doesn't use delete_condition: it must delete
// exactly the completed tasks by id, and never touch an active or seeding one.
func TestClearCompletedOnlyDeletesFinished(t *testing.T) {
	var deleted []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("method") {
		case "list":
			w.Write([]byte(`{"success":true,"data":{"tasks":[
				{"id":"dbid_1","title":"done","status":5},
				{"id":"dbid_2","title":"active","status":2},
				{"id":"dbid_3","title":"seeding","status":8},
				{"id":"dbid_4","title":"downloaded","status":13},
				{"id":"dbid_5","title":"paused","status":3}
			]}}`))
		case "delete":
			if err := json.Unmarshal([]byte(q.Get("id")), &deleted); err != nil {
				t.Errorf("delete id param %q is not a JSON array: %v", q.Get("id"), err)
			}
			w.Write([]byte(`{"success":true}`))
		default:
			t.Errorf("unexpected method %q", q.Get("method"))
		}
	}, true)

	out, err := dsClearCompleted(context.Background(), c)
	if err != nil {
		t.Fatalf("ds_clear_completed: %v", err)
	}
	want := []string{"dbid_1", "dbid_4"}
	if strings.Join(deleted, ",") != strings.Join(want, ",") {
		t.Errorf("deleted %v, want %v (active, seeding and paused tasks must survive)", deleted, want)
	}
	if !strings.Contains(out, "Cleared 2 completed task(s)") || !strings.Contains(out, "dbid_1") {
		t.Errorf("output = %q, want the removed ids reported", out)
	}
}

// TestIdempotentRetryOnNetworkError: one retry for a read-only request whose
// first attempt died on the network — the read tools must not fail on a hiccup.
func TestIdempotentRetryOnNetworkError(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Kill the connection mid-response: neither a status code nor a
			// body reaches the client.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Skip("server can't hijack")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			return
		}
		w.Write([]byte(`{"success":true,"data":{"total":0,"tasks":[]}}`))
	}, true)

	tasks, err := c.listTasks(context.Background())
	if err != nil {
		t.Fatalf("listTasks after one dropped connection: %v", err)
	}
	if len(tasks) != 0 || calls.Load() != 2 {
		t.Errorf("calls=%d tasks=%v, want a single retry that succeeded", calls.Load(), tasks)
	}
}

// TestNoRetryOnWriteFailures: mutation requests must never be replayed by
// the generic retry path. Note the test passes an explicit destination so
// "create" is the first request on a fresh connection: net/http itself
// re-dials once when a *reused* keep-alive connection dies before any
// response bytes, and since every DSM API is a GET that transport-level
// behavior is out of this package's hands.
func TestNoRetryOnWriteFailures(t *testing.T) {
	var creates atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("method") == "create" {
			creates.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Skip("server can't hijack")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			return
		}
		w.Write([]byte(`{"success":true,"data":{}}`))
	}, true)

	if _, err := dsAdd(context.Background(), svcFor(c), c, "magnet:?xt=urn:btih:abc", "/downloads/movies"); err == nil {
		t.Fatal("expected the dropped create to fail")
	}
	if got := creates.Load(); got != 1 {
		t.Errorf("create attempted %d times, want exactly 1 (no retry on writes)", got)
	}
}

// ── FileStation tree fixtures and ports ─────────────────────────────────────

// fakeFS is a fixture filesystem for a DSM that answers SYNO.FileStation.List:
// folder path -> its entries. A path missing from the map is an unreadable
// folder (DSM error 408). Safe for the parallel walker's concurrent reads.
type fakeFS struct {
	mu sync.Mutex
	m  map[string][]fsFileEntry
}

func file(name string, size int64) fsFileEntry {
	e := fsFileEntry{Name: name}
	e.Additional.Size = size
	return e
}

func dir(parent, name string) fsFileEntry {
	return fsFileEntry{Name: name, Path: parent + "/" + name, IsDir: true}
}

func (f *fakeFS) set(path string, entries []fsFileEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[path] = entries
}

func (f *fakeFS) get(path string) ([]fsFileEntry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.m[path]
	return append([]fsFileEntry(nil), e...), ok
}

// newFSModule serves fs from a fake DSM, counting requests so tests can
// assert the walk isn't making more of them than it should.
func newFSModule(t *testing.T, fs *fakeFS, requests *int32) *dsmClient {
	t.Helper()
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if requests != nil {
			atomic.AddInt32(requests, 1)
		}
		entries, ok := fs.get(q.Get("folder_path"))
		if !ok {
			w.Write([]byte(`{"success":false,"error":{"code":408}}`))
			return
		}
		// Honour offset/limit so pagination is exercised for real.
		offset, limit := 0, len(entries)
		fmt.Sscan(q.Get("offset"), &offset)
		fmt.Sscan(q.Get("limit"), &limit)
		page := []fsFileEntry{}
		for i := offset; i < len(entries) && i < offset+limit; i++ {
			page = append(page, entries[i])
		}
		body, err := json.Marshal(map[string]any{
			"success": true,
			"data":    map[string]any{"files": page, "total": len(entries)},
		})
		if err != nil {
			t.Errorf("marshal fixture: %v", err)
		}
		w.Write(body)
	}, true)
	return c
}

func newFakeFS() *fakeFS {
	return &fakeFS{m: map[string][]fsFileEntry{
		"/downloads": {
			file("notes.txt", 1024),
			dir("/downloads", "movies"),
			dir("/downloads", "empty"),
		},
		"/downloads/movies": {
			dir("/downloads/movies", "Action"),
			file("b.mkv", 3_000_000_000),
		},
		"/downloads/movies/Action": {file("a.mkv", 700_000_000)},
		"/downloads/empty":         {},
	}}
}

func treeText(t *testing.T, c *dsmClient, webdavURL, path string, depth int, dirsOnly bool) string {
	t.Helper()
	listing, err := c.walkTree(context.Background(), webdavURL, path, depth, treeFormat{dirsOnly: dirsOnly})
	if err != nil {
		t.Fatalf("fs_tree: %v", err)
	}
	return renderTree(listing)
}

func TestFSTreeWalksWholeSubtree(t *testing.T) {
	var requests int32
	c := newFSModule(t, newFakeFS(), &requests)
	got := treeText(t, c, "", "/downloads", 0, false)
	want := "/downloads/\n/downloads/empty/\n/downloads/movies/\n/downloads/movies/Action/\n/downloads/movies/Action/a.mkv\n/downloads/movies/b.mkv\n/downloads/notes.txt"
	if got != want {
		t.Errorf("tree = %q, want %q", got, want)
	}
	// One request per folder, four folders, paginated exactly once each.
	if n := atomic.LoadInt32(&requests); n != 4 {
		t.Errorf("made %d List requests, want 4", n)
	}
}

// TestFSTreeParallelWalkWideTree: a folder with many subfolders must come
// back complete and in the same order a sequential depth-first walk would
// produce — the bounded worker pool changes latency, not output.
func TestFSTreeParallelWalkWideTree(t *testing.T) {
	const wide = 40
	fs := newFakeFS()
	fs.mu.Lock()
	var subs []fsFileEntry
	for i := 0; i < wide; i++ {
		subs = append(subs, dir("/downloads", fmt.Sprintf("sub%02d", i)))
	}
	fs.m["/downloads"] = subs
	for i := 0; i < wide; i++ {
		name := fmt.Sprintf("sub%02d", i)
		fs.m["/downloads/"+name] = []fsFileEntry{
			dir("/downloads/"+name, "inner"),
			file(name+".bin", int64(i)),
		}
		fs.m["/downloads/"+name+"/inner"] = []fsFileEntry{file("deep.txt", 1)}
	}
	fs.mu.Unlock()

	got := treeText(t, newFSModule(t, fs, nil), "", "/downloads", 0, false)

	// Expected rendering, folder by folder, exactly as the sequential donor
	// walk produced it: dirs sorted first, then files, depth-first.
	var want []string
	want = append(want, "/downloads/")
	for i := 0; i < wide; i++ {
		name := fmt.Sprintf("sub%02d", i)
		want = append(want,
			"/downloads/"+name+"/",
			"/downloads/"+name+"/inner/",
			"/downloads/"+name+"/inner/deep.txt",
			"/downloads/"+name+"/"+name+".bin",
		)
	}
	if strings.Join(want, "\n") != got {
		t.Errorf("parallel tree =\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func TestFSTreeDepthLimit(t *testing.T) {
	fs := newFakeFS()
	c := newFSModule(t, fs, nil)
	got := treeText(t, c, "", "/downloads", 1, false)

	if !strings.Contains(got, "/downloads/movies") {
		t.Errorf("tree = %q, want movies left unexpanded at depth 1", got)
	}
	if strings.Contains(got, "b.mkv") {
		t.Errorf("tree = %q, want nothing from below depth 1", got)
	}
}

// A second call walks again so a filesystem edit is immediately visible.
func TestFSTreeRefreshesEachCall(t *testing.T) {
	fs := newFakeFS()
	var requests int32
	c := newFSModule(t, fs, &requests)
	treeText(t, c, "", "/downloads", 0, false)
	before := atomic.LoadInt32(&requests)
	fs.mu.Lock()
	fs.m["/downloads"] = append(fs.m["/downloads"], file("new.txt", 0))
	fs.mu.Unlock()
	got := treeText(t, c, "", "/downloads", 0, false)
	if atomic.LoadInt32(&requests) <= before || !strings.Contains(got, "/downloads/new.txt") {
		t.Fatalf("stale listing: %s", got)
	}
}

func TestFSTreeDirsOnly(t *testing.T) {
	got := treeText(t, newFSModule(t, newFakeFS(), nil), "", "/downloads", 0, true)

	if strings.Contains(got, ".mkv") || strings.Contains(got, "notes.txt") {
		t.Errorf("dirs_only tree = %q, want no file lines", got)
	}
	// Directory paths remain even when files are filtered.
	if !strings.Contains(got, "/downloads/movies") {
		t.Errorf("dirs_only tree = %q, want folder paths", got)
	}
}

func TestFSTreeUnreadableSubfolderDoesNotAbortWalk(t *testing.T) {
	fs := newFakeFS()
	fs.mu.Lock()
	delete(fs.m, "/downloads/movies/Action") // exists as an entry, can't be listed
	fs.mu.Unlock()
	got := treeText(t, newFSModule(t, fs, nil), "", "/downloads", 0, false)

	if !strings.Contains(got, "Unreadable /downloads/movies/Action:") {
		t.Errorf("tree = %q, want the unreadable folder annotated", got)
	}
	for _, want := range []string{"b.mkv", "notes.txt"} {
		if !strings.Contains(got, want) {
			t.Errorf("tree = %q, want the rest of the walk to survive (%s missing)", got, want)
		}
	}
}

func TestFSTreeUnreadableRootIsAnError(t *testing.T) {
	fs := &fakeFS{m: map[string][]fsFileEntry{}}
	if _, err := newFSModule(t, fs, nil).walkTree(context.Background(), "", "/nope", 0, treeFormat{}); err == nil {
		t.Error("fs_tree on an unlistable root must be an error, not an empty tree")
	}
}

// TestFSTreePaginatesLargeFolder: one List call returns at most a page, so a
// folder bigger than that must be fetched across several requests or the tree
// silently loses the tail.
func TestFSTreePaginatesLargeFolder(t *testing.T) {
	var many []fsFileEntry
	for i := 0; i < fsListPageSize+250; i++ {
		many = append(many, file(fmt.Sprintf("f%04d.bin", i), 10))
	}
	var requests int32
	c := newFSModule(t, &fakeFS{m: map[string][]fsFileEntry{"/big": many}}, &requests)

	got := treeText(t, c, "", "/big", 0, false)
	if n := atomic.LoadInt32(&requests); n != 2 {
		t.Errorf("made %d List requests, want 2 pages", n)
	}
	if n := strings.Count(got, ".bin"); n != fsListPageSize+250 {
		t.Errorf("tree listed %d files, want %d", n, fsListPageSize+250)
	}
	if !strings.Contains(got, "f1249.bin") {
		t.Error("tree is missing the last entry of the second page")
	}
}
