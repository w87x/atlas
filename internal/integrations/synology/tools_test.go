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
	"time"

	"assistant/internal/linkstore"
	"assistant/internal/settings"
	"assistant/internal/testutil"
	"assistant/internal/tools"

	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeNAS is a scriptable DSM: API discovery and the auth endpoint are real
// enough for the service to log in; everything else goes to a per-test
// handler on the parsed query. It counts logins, logouts and API requests so
// tests can assert session behavior at the tool level.
type fakeNAS struct {
	*httptest.Server

	mu        sync.Mutex
	loginQ    []string // raw query of every login request
	logoutQ   []string // raw query of every logout request
	apiQ      []string // raw query of every non-auth API request
	nlogin    int
	handler   func(q url.Values, r *http.Request) string
	sessionOf func(login int) string
}

const fakeAPIs = `{"success":true,"data":{
	"SYNO.API.Auth":{"path":"auth.cgi","maxVersion":6},
	"SYNO.DownloadStation2.Task":{"path":"DownloadStation/entry.cgi","maxVersion":2},
	"SYNO.DownloadStation2.Task.Complete":{"path":"DownloadStation/task_complete.cgi","maxVersion":1},
	"SYNO.DownloadStation.Statistic":{"path":"DownloadStation/statistic.cgi","maxVersion":1},
	"SYNO.DownloadStation.Info":{"path":"DownloadStation/info.cgi","maxVersion":2},
	"SYNO.FileStation.List":{"path":"FileStation/file_share.cgi","maxVersion":2},
	"SYNO.FileStation.Sharing":{"path":"FileStation/file_sharing.cgi","maxVersion":3},
	"SYNO.FileStation.Upload":{"path":"entry.cgi","maxVersion":2},
	"SYNO.FileStation.CreateFolder":{"path":"entry.cgi","maxVersion":2},
	"SYNO.FileStation.Rename":{"path":"entry.cgi","maxVersion":2},
	"SYNO.FileStation.Delete":{"path":"entry.cgi","maxVersion":2},
	"SYNO.FileStation.CopyMove":{"path":"entry.cgi","maxVersion":3}
}}`

func newFakeNAS(t *testing.T, handler func(q url.Values, r *http.Request) string) *fakeNAS {
	t.Helper()
	n := &fakeNAS{handler: handler, sessionOf: func(login int) string {
		return fmt.Sprintf("s-%d", login)
	}}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/webapi/query.cgi" && q.Get("api") == "SYNO.API.Info":
			fmt.Fprint(w, fakeAPIs)
		case r.URL.Path == "/webapi/auth.cgi" && q.Get("method") == "login":
			n.mu.Lock()
			n.nlogin++
			login := n.nlogin
			n.loginQ = append(n.loginQ, r.URL.RawQuery)
			n.mu.Unlock()
			fmt.Fprintf(w, `{"success":true,"data":{"sid":%q}}`, n.sessionOf(login))
		case r.URL.Path == "/webapi/auth.cgi" && q.Get("method") == "logout":
			n.mu.Lock()
			n.logoutQ = append(n.logoutQ, r.URL.RawQuery)
			n.mu.Unlock()
			fmt.Fprint(w, `{"success":true}`)
		default:
			n.mu.Lock()
			n.apiQ = append(n.apiQ, r.URL.RawQuery)
			h := n.handler
			n.mu.Unlock()
			if h == nil {
				fmt.Fprint(w, `{"success":true,"data":{}}`)
				return
			}
			fmt.Fprint(w, h(q, r))
		}
	}))
	t.Cleanup(n.Close)
	return n
}

func (n *fakeNAS) setHandler(h func(q url.Values, r *http.Request) string) {
	n.mu.Lock()
	n.handler = h
	n.mu.Unlock()
}

func (n *fakeNAS) logins() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.nlogin
}

func (n *fakeNAS) apiRequests() []url.Values {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]url.Values, 0, len(n.apiQ))
	for _, raw := range n.apiQ {
		v, err := url.ParseQuery(raw)
		if err == nil {
			out = append(out, v)
		}
	}
	return out
}

func (n *fakeNAS) loginValues(i int) url.Values {
	n.mu.Lock()
	defer n.mu.Unlock()
	v, err := url.ParseQuery(n.loginQ[i])
	if err != nil {
		return url.Values{}
	}
	return v
}

func (n *fakeNAS) logoutValues() []url.Values {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []url.Values
	for _, raw := range n.logoutQ {
		if v, err := url.ParseQuery(raw); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// harness wires a fake NAS into the full stack: a throwaway database, the
// settings store with the NAS configured, the service with a link store, and
// the tool registry. call drives registered tools exactly as the agent
// runner would.
type harness struct {
	svc  *Service
	nas  *fakeNAS
	reg  *tools.Registry
	st   *settings.Store
	dav  *httptest.Server
	pool *pgxpool.Pool // the throwaway database behind st, for DB-backed extras (the watcher snapshot)
	call func(name string, args any) (string, error)
}

func newHarness(t *testing.T, handler func(q url.Values, r *http.Request) string) *harness {
	t.Helper()
	return newHarnessCfg(t, handler, func(c *settings.Synology) {})
}

// newHarnessCfg is newHarness with a hook to amend the settings (e.g. point
// WebdavURL at a second test server) and an extra server factory.
func newHarnessCfg(t *testing.T, handler func(q url.Values, r *http.Request) string, amend func(*settings.Synology)) *harness {
	t.Helper()
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	nas := newFakeNAS(t, handler)
	ctx := context.Background()

	cfg := settings.Synology{
		URL: nas.URL, Account: "u", Password: "p",
		Volume: "volume1", AllowPrivate: true, TimeoutSeconds: 5,
	}
	amend(&cfg)
	if err := st.Set(ctx, settings.KeySynology, cfg); err != nil {
		t.Fatal(err)
	}

	svc := &Service{Settings: st, Links: linkstore.New(time.Hour, 16)}
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)

	h := &harness{svc: svc, nas: nas, reg: reg, st: st, pool: d.Pool}
	h.call = func(name string, args any) (string, error) {
		t.Helper()
		tool, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %s is not registered", name)
		}
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		out, err := tool.Run(ctx, &tools.Env{Agent: "t"}, b)
		if err != nil {
			t.Logf("%s: %v", name, err)
		}
		return out, err
	}
	return h
}

func TestRegisterToolsFlags(t *testing.T) {
	d := testutil.DB(t)
	svc := &Service{Settings: settings.New(d.Pool)}
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, svc)

	want := map[string]struct {
		risk tools.Risk
		auto bool
	}{
		"ds_add":             {tools.RiskWrite, false},
		"ds_list":            {tools.RiskRead, false},
		"ds_pause":           {tools.RiskWrite, true},
		"ds_resume":          {tools.RiskWrite, true},
		"ds_complete":        {tools.RiskWrite, false},
		"ds_delete":          {tools.RiskWrite, false},
		"ds_clear_completed": {tools.RiskWrite, true},
		"fs_list":            {tools.RiskRead, false},
		"fs_tree":            {tools.RiskRead, false},
		"fs_share":           {tools.RiskWrite, false},
		"fs_upload":          {tools.RiskWrite, false},
		"fs_mkdir":           {tools.RiskWrite, false},
		"fs_copy":            {tools.RiskWrite, false},
		"fs_move":            {tools.RiskWrite, false},
		"fs_task_status":     {tools.RiskRead, false},
		"fs_rename":          {tools.RiskWrite, false},
		"fs_delete":          {tools.RiskWrite, false},
	}
	for name, w := range want {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("tool %s is not registered", name)
			continue
		}
		if tool.Category != "synology" {
			t.Errorf("%s: category = %q, want synology", name, tool.Category)
		}
		if tool.Risk != w.risk {
			t.Errorf("%s: risk = %v, want %v", name, tool.Risk, w.risk)
		}
		if tool.Auto != w.auto {
			t.Errorf("%s: auto = %v, want %v", name, tool.Auto, w.auto)
		}
		if tool.Params == nil {
			t.Errorf("%s: params schema missing", name)
		}
	}
	if n := len(want); len(reg.All()) < n {
		t.Errorf("registry has %d tools, want at least %d", len(reg.All()), n)
	}
}

// TestLoginAndSharedSession: the service logs in once, sends the SID with
// every DSM request, and one settings generation serves any number of
// concurrent tool calls with that single session.
func TestLoginAndSharedSession(t *testing.T) {
	h := newHarness(t, nil)

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = h.call("ds_list", map[string]any{})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent ds_list[%d]: %v", i, err)
		}
	}

	if got := h.nas.logins(); got != 1 {
		t.Errorf("logins = %d, want exactly 1 for a whole concurrent burst", got)
	}
	login := h.nas.loginValues(0)
	for param, want := range map[string]string{
		"account": "u",
		"passwd":  "p",
		"method":  "login",
		"session": "DownloadStation",
		"format":  "sid",
	} {
		if got := login.Get(param); got != want {
			t.Errorf("login %s = %q, want %q", param, got, want)
		}
	}
	for _, q := range h.nas.apiRequests() {
		if got := q.Get("_sid"); got != "s-1" {
			t.Errorf("API request carried _sid=%q, want s-1", got)
		}
	}
}

// TestSessionErrorReAuthsOnce: a session that DSM reports invalid (119) is
// re-established inside the same tool call — one fresh login, not one per
// concurrent caller.
func TestSessionErrorReAuthsOnce(t *testing.T) {
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if q.Get("api") == "SYNO.DownloadStation.Statistic" {
			if q.Get("_sid") == "s-1" {
				return `{"success":false,"error":{"code":119}}`
			}
			return `{"success":true,"data":{"speed_download":0,"speed_upload":0}}`
		}
		return `{"success":true,"data":{"total":0,"task":[]}}`
	})

	out, err := h.call("ds_list", map[string]any{})
	if err != nil {
		t.Fatalf("ds_list after session error: %v", err)
	}
	if !strings.Contains(out, "Download speed: 0 B/s") {
		t.Errorf("ds_list = %q, want the speed header", out)
	}
	if got := h.nas.logins(); got != 2 {
		t.Errorf("logins = %d, want the initial login plus exactly one re-login", got)
	}
}

// TestDSAddMagnetAndStagedToken: a plain magnet goes to DSM unchanged, and a
// staged token is resolved to the magnet it stands for — the whole point of
// staging is that the long URI never travels through another hop that could
// mangle it.
func TestDSAddMagnetAndStagedToken(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:deadbeef&dn=Some+Movie&tr=udp%3A%2F%2Ftracker%3A1337"

	var mu sync.Mutex
	var gotURI, gotDest string
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if q.Get("method") == "getconfig" {
			return `{"success":true,"data":{"default_destination":"/downloads"}}`
		}
		mu.Lock()
		gotURI, gotDest = q.Get("url"), q.Get("destination")
		mu.Unlock()
		return `{"success":true,"data":{"task_id":["dbid_7"]}}`
	})

	out, err := h.call("ds_add", map[string]any{"uri": magnet})
	if err != nil {
		t.Fatalf("ds_add magnet: %v", err)
	}
	if !strings.Contains(out, "dbid_7") {
		t.Errorf("ds_add = %q, want the new task id", out)
	}
	if got := decodeURLParam(t, gotURI); got != magnet {
		t.Errorf("DSM received uri %q, want %q untouched", got, magnet)
	}

	token := h.svc.Links.Stage(magnet, "Some Movie")
	if !strings.HasPrefix(token, "t:") {
		t.Fatalf("Stage returned %q, want a t: token", token)
	}
	out, err = h.call("ds_add", map[string]any{"uri": token})
	if err != nil {
		t.Fatalf("ds_add staged token: %v", err)
	}
	mu.Lock()
	uri, dest := gotURI, gotDest
	mu.Unlock()
	if got := decodeURLParam(t, uri); got != magnet {
		t.Errorf("staged token was resolved to %q, want the magnet %q", got, magnet)
	}
	if !strings.Contains(out, "(Some Movie)") {
		t.Errorf("ds_add = %q, want the staged name echoed", out)
	}
	if dest != `"downloads"` && dest != "" {
		t.Errorf("destination = %q, want the canonical default", dest)
	}
}

// TestDSListHeaderAndFilter: ds_list absorbs the old status tool — speeds and
// per-bucket counts first, then the (optionally filtered) task lines.
func TestDSListHeaderAndFilter(t *testing.T) {
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if q.Get("api") == "SYNO.DownloadStation.Statistic" {
			return `{"success":true,"data":{"speed_download":4404019,"speed_upload":830464}}`
		}
		return `{"success":true,"data":{"total":3,"task":[
			{"id":"dbid_1","title":"ubuntu-24.04.iso","status":2,"size":6000000000,
			 "additional":{"transfer":{"size_downloaded":3000000000,"speed_download":4404019},
			               "detail":{"destination":"downloads"}}},
			{"id":"dbid_2","title":"debian-13.iso","status":5,"size":4000000000,
			 "additional":{"transfer":{"size_downloaded":4000000000},
			               "detail":{"destination":"downloads/iso"}}},
			{"id":"dbid_3","title":"seeded-show.s01","status":8,"size":1000,
			 "additional":{"transfer":{"size_downloaded":1000},
			               "detail":{"destination":""}}}
		]}}`
	})

	out, err := h.call("ds_list", map[string]any{})
	if err != nil {
		t.Fatalf("ds_list: %v", err)
	}
	for _, want := range []string{
		"Download speed: 4.2 MB/s",
		"Upload speed:   811.0 KB/s",
		"Tasks total:    3",
		"Downloading:  1",
		"Finished:     1",
		"Seeding:      1",
		"[downloading] ubuntu-24.04.iso",
		"Progress: 50.0%",
		"Destination: /downloads",
		"[finished] debian-13.iso",
		"[seeding] seeded-show.s01",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ds_list is missing %q:\n%s", want, out)
		}
	}

	filtered, err := h.call("ds_list", map[string]any{"filter": "finished"})
	if err != nil {
		t.Fatalf("ds_list filtered: %v", err)
	}
	if !strings.Contains(filtered, "[finished] debian-13.iso") {
		t.Errorf("filtered ds_list = %q, want the finished task", filtered)
	}
	if strings.Contains(filtered, "[downloading]") || strings.Contains(filtered, "[seeding]") {
		t.Errorf("filtered ds_list = %q, want only finished tasks", filtered)
	}
	// The header counts every task, so it still disagrees with a filter on
	// purpose: it describes the NAS, not the filtered view.
	if !strings.Contains(filtered, "Tasks total:    3") {
		t.Errorf("filtered ds_list = %q, want the unfiltered header", filtered)
	}
}

// TestFilesystemPathsOnWire: every filesystem tool sends File Station the
// canonical /share/path form, whichever spelling the caller used. Each call
// makes exactly one API request, so the whole table can share one session.
func TestFilesystemPathsOnWire(t *testing.T) {
	var got url.Values
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		got = q
		return `{"success":true,"data":{"links":[{"id":"x","url":"http://nas/x"}]}}`
	})
	cases := []struct {
		tool  string
		args  map[string]any
		field string
		want  string
	}{
		{"fs_list", map[string]any{"path": "/volume1/downloads"}, "folder_path", "/downloads"},
		{"fs_list", map[string]any{"path": "/volume1"}, "method", "list_share"},
		{"fs_share", map[string]any{"path": "volume1/downloads/a"}, "path", `["/downloads/a"]`},
		{"fs_mkdir", map[string]any{"path": "downloads/new"}, "folder_path", `["/downloads"]`},
		{"fs_rename", map[string]any{"path": "/volume1/downloads/a", "new_name": "b"}, "path", `["/downloads/a"]`},
		{"fs_delete", map[string]any{"paths": "/volume1/downloads/a,downloads/b"}, "path", `["/downloads/a","/downloads/b"]`},
		{"fs_copy", map[string]any{"paths": "/volume1/downloads/a", "destination": "/volume1/media"}, "dest_folder_path", "/media"},
		{"fs_move", map[string]any{"paths": "downloads/a", "destination": "media"}, "path", `["/downloads/a"]`},
	}
	for _, tc := range cases {
		t.Run(tc.tool+"_"+tc.field, func(t *testing.T) {
			if _, err := h.call(tc.tool, tc.args); err != nil {
				t.Fatalf("%s: %v", tc.tool, err)
			}
			if got.Get(tc.field) != tc.want {
				t.Errorf("%s sent %s=%s, want %s", tc.tool, tc.field, got.Get(tc.field), tc.want)
			}
		})
	}
}

func TestUploadDefaultAndPhysicalPath(t *testing.T) {
	var mu sync.Mutex
	uploadPath := ""
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if r.Method != http.MethodPost {
			return `{"success":true,"data":{}}`
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			return `{"success":true,"data":{}}`
		}
		defer r.MultipartForm.RemoveAll()
		mu.Lock()
		uploadPath = r.FormValue("path")
		mu.Unlock()
		return `{"success":true,"data":{}}`
	})
	for _, dest := range []string{"", "/volume1/downloads/incoming", "downloads/incoming"} {
		t.Run(dest, func(t *testing.T) {
			args := map[string]any{"filename": "test.torrent", "content_base64": "dGVzdA=="}
			if dest != "" {
				args["destination"] = dest
			}
			out, err := h.call("fs_upload", args)
			if err != nil {
				t.Fatalf("fs_upload: %v", err)
			}
			if !strings.Contains(out, "test.torrent") {
				t.Errorf("fs_upload = %q, want the filename echoed", out)
			}
			mu.Lock()
			defer mu.Unlock()
			if uploadPath != "/downloads/incoming" {
				t.Errorf("upload path = %q, want /downloads/incoming", uploadPath)
			}
		})
	}
}

// TestInvalidPathsNeverReachNAS: after a session has been opened by a valid
// call, rejected paths fail in the tool itself and never produce another
// request.
func TestInvalidPathsNeverReachNAS(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.call("ds_add", map[string]any{"uri": "magnet:?xt=urn:btih:abc", "destination": "/downloads"}); err != nil {
		t.Fatalf("valid ds_add: %v", err)
	}
	before := len(h.nas.apiRequests())
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"fs_delete", map[string]any{"paths": "/volume2/downloads/a"}},
		{"fs_delete", map[string]any{"paths": "/volume1"}},
		{"fs_move", map[string]any{"paths": "/downloads/a", "destination": "/downloads/../media"}},
		{"ds_add", map[string]any{"uri": "magnet:?xt=urn:btih:abc", "destination": "/volume2/downloads"}},
		{"fs_tree", map[string]any{"path": "/volume2"}},
	} {
		if _, err := h.call(tc.tool, tc.args); err == nil {
			t.Errorf("accepted %+v", tc)
		}
	}
	if n := len(h.nas.apiRequests()) - before; n != 0 {
		t.Errorf("invalid paths produced %d API requests, want 0", n)
	}
	if got := h.nas.logins(); got != 1 {
		t.Errorf("logins = %d, want the single session the valid call opened", got)
	}
}

// TestCanonPaths: the list-canonicalization helper splits commas, drops
// blanks, and refuses foreign volumes and the bare root.
func TestCanonPaths(t *testing.T) {
	d := testutil.DB(t)
	s := &Service{Settings: settings.New(d.Pool)}
	// volume1 by default; DB-backed settings resolve no row for the key.
	got, err := s.canonPaths(context.Background(), "/volume1/a, b,", "paths")
	if err != nil || strings.Join(got, "|") != "/a|/b" {
		t.Errorf("canonPaths = %v, %v", got, err)
	}
	if _, err := s.canonPaths(context.Background(), "/volume1/a,/volume2/b", "paths"); err == nil {
		t.Error("accepted a foreign-volume path in a list")
	}
	if _, err := s.canonPaths(context.Background(), "/volume1", "paths"); err == nil {
		t.Error("accepted the bare volume root")
	}
}

// TestCloseLogout: Close ends the DSM session with the SID it was issued.
func TestCloseLogout(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.call("ds_list", map[string]any{}); err != nil {
		t.Fatalf("ds_list: %v", err)
	}
	h.svc.Close(context.Background())

	logouts := h.nas.logoutValues()
	if len(logouts) != 1 {
		t.Fatalf("logout requests = %d, want 1", len(logouts))
	}
	if got := logouts[0].Get("_sid"); got != "s-1" {
		t.Errorf("logout _sid = %q, want s-1", got)
	}
	if got := logouts[0].Get("method"); got != "logout" {
		t.Errorf("logout method = %q", got)
	}

	// A call after Close builds a fresh session rather than reusing the
	// logged-out one.
	if _, err := h.call("ds_list", map[string]any{}); err != nil {
		t.Fatalf("ds_list after Close: %v", err)
	}
	if got := h.nas.logins(); got != 2 {
		t.Errorf("logins = %d, want a fresh login after Close", got)
	}
}

// ── fs_tree through the registry: WebDAV and the parallel FileStation walk ──

func TestFSTreeWebDAVViaTools(t *testing.T) {
	var davRequests, fsRequests int32
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&davRequests, 1)
		if r.Method != "PROPFIND" {
			t.Errorf("method = %s, want PROPFIND", r.Method)
		}
		if got := r.Header.Get("Depth"); got != "infinity" {
			t.Errorf("Depth = %q, want infinity", got)
		}
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(davFixture("/downloads",
			"/downloads/notes.txt|1024",
			"/downloads/empty|",
			"/downloads/movies|",
			"/downloads/movies/b.mkv|3000000000",
			"/downloads/movies/Action|",
			"/downloads/movies/Action/a.mkv|700000000",
		)))
	}))
	t.Cleanup(dav.Close)

	h := newHarnessCfg(t, func(q url.Values, r *http.Request) string {
		atomic.AddInt32(&fsRequests, 1)
		return `{"success":true,"data":{"files":[],"total":0}}`
	}, func(c *settings.Synology) { c.WebdavURL = dav.URL })

	out, err := h.call("fs_tree", map[string]any{"path": "/downloads"})
	if err != nil {
		t.Fatalf("fs_tree: %v", err)
	}
	want := "/downloads/\n/downloads/empty/\n/downloads/movies/\n/downloads/movies/Action/\n/downloads/movies/Action/a.mkv\n/downloads/movies/b.mkv\n/downloads/notes.txt"
	if out != want {
		t.Errorf("webdav fs_tree =\n%s\nwant:\n%s", out, want)
	}
	if n := atomic.LoadInt32(&davRequests); n != 1 {
		t.Errorf("PROPFIND requests = %d, want 1", n)
	}
	if n := atomic.LoadInt32(&fsRequests); n != 0 {
		t.Errorf("FileStation requests = %d, want 0 when WebDAV works", n)
	}
}

func TestFSTreeFileStationViaTools(t *testing.T) {
	fs := newFakeFS()
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if q.Get("api") != "SYNO.FileStation.List" {
			return `{"success":true,"data":{}}`
		}
		entries, ok := fs.get(q.Get("folder_path"))
		if !ok {
			return `{"success":false,"error":{"code":408}}`
		}
		offset, limit := 0, len(entries)
		fmt.Sscan(q.Get("offset"), &offset)
		fmt.Sscan(q.Get("limit"), &limit)
		page := []fsFileEntry{}
		for i := offset; i < len(entries) && i < offset+limit; i++ {
			page = append(page, entries[i])
		}
		body, _ := json.Marshal(map[string]any{
			"success": true,
			"data":    map[string]any{"files": page, "total": len(entries)},
		})
		return string(body)
	})

	out, err := h.call("fs_tree", map[string]any{"path": "/volume1/downloads/"})
	if err != nil {
		t.Fatalf("fs_tree: %v", err)
	}
	want := "/downloads/\n/downloads/empty/\n/downloads/movies/\n/downloads/movies/Action/\n/downloads/movies/Action/a.mkv\n/downloads/movies/b.mkv\n/downloads/notes.txt"
	if out != want {
		t.Errorf("fs_tree =\n%s\nwant:\n%s", out, want)
	}

	// depth and dirs_only through the registered tool
	deep, err := h.call("fs_tree", map[string]any{"path": "/downloads", "depth": 1})
	if err != nil || !strings.Contains(deep, "/downloads/movies") || strings.Contains(deep, "b.mkv") {
		t.Errorf("depth-1 fs_tree = %q, %v", deep, err)
	}
	dirs, err := h.call("fs_tree", map[string]any{"path": "/downloads", "dirs_only": true})
	if err != nil || strings.Contains(dirs, ".mkv") || !strings.Contains(dirs, "/downloads/movies") {
		t.Errorf("dirs_only fs_tree = %q, %v", dirs, err)
	}
}

// TestFSListSharesAndContents: fs_list without a path lists shares; with one
// it lists that folder's contents, canonicalized for display.
func TestFSListSharesAndContents(t *testing.T) {
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if q.Get("method") == "list_share" {
			return `{"success":true,"data":{"shares":[
				{"name":"downloads","path":"/downloads","isdir":true,"additional":{"size":0,"time":{"mtime":1700000000}}}
			]}}`
		}
		return `{"success":true,"data":{"files":[
			{"name":"movies","path":"/downloads/movies","isdir":true,"additional":{"size":0,"time":{"mtime":1700000001}}},
			{"name":"a.mkv","path":"/downloads/a.mkv","isdir":false,"additional":{"size":1500000000,"time":{"mtime":1700000002}}}
		]}}`
	})

	shares, err := h.call("fs_list", map[string]any{})
	if err != nil {
		t.Fatalf("fs_list shares: %v", err)
	}
	if !strings.Contains(shares, "[dir] /downloads/") {
		t.Errorf("shares = %q, want the canonical share path", shares)
	}

	contents, err := h.call("fs_list", map[string]any{"path": "/volume1/downloads"})
	if err != nil {
		t.Fatalf("fs_list contents: %v", err)
	}
	for _, want := range []string{"[dir] /downloads/movies/", "[file] /downloads/a.mkv", "1.4 GB"} {
		if !strings.Contains(contents, want) {
			t.Errorf("contents = %q, want %q", contents, want)
		}
	}
}

// TestCopyMoveAndTaskStatus: fs_move reports a finished asynchronous task as
// done; fs_task_status reads the same polling path for one that is still
// running or one that has since completed.
func TestCopyMoveAndTaskStatus(t *testing.T) {
	var mu sync.Mutex
	finished := true
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		switch q.Get("method") {
		case "start":
			return `{"success":true,"data":{"taskid":"cfmid_1"}}`
		case "status":
			mu.Lock()
			defer mu.Unlock()
			if finished {
				return `{"success":true,"data":{"finished":true}}`
			}
			return `{"success":true,"data":{"finished":false}}`
		}
		return `{"success":true,"data":{}}`
	})

	out, err := h.call("fs_move", map[string]any{"paths": "/downloads/a.mkv,/downloads/b.mkv", "destination": "/media"})
	if err != nil {
		t.Fatalf("fs_move: %v", err)
	}
	if !strings.Contains(out, "Moved 2 item(s) to /media.") {
		t.Errorf("fs_move = %q, want the immediate completion report", out)
	}

	mu.Lock()
	finished = false
	mu.Unlock()
	if out, err = h.call("fs_task_status", map[string]any{"task_id": "cfmid_1"}); err != nil {
		t.Fatalf("fs_task_status: %v", err)
	}
	if !strings.Contains(out, "still running") {
		t.Errorf("fs_task_status = %q, want still running", out)
	}

	mu.Lock()
	finished = true
	mu.Unlock()
	if out, err = h.call("fs_task_status", map[string]any{"task_id": "cfmid_1"}); err != nil {
		t.Fatalf("fs_task_status: %v", err)
	}
	if !strings.Contains(out, "finished") {
		t.Errorf("fs_task_status = %q, want finished", out)
	}
}

// TestFSUploadOverwriteAndSID: the upload POST carries the SID in the query
// string, not as a form field, and passes overwrite through.
func TestFSUploadOverwriteAndSID(t *testing.T) {
	var mu sync.Mutex
	sidInQuery, overwrite := "", ""
	h := newHarness(t, func(q url.Values, r *http.Request) string {
		if r.Method != http.MethodPost {
			return `{"success":true,"data":{}}`
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			return `{"success":true,"data":{}}`
		}
		defer r.MultipartForm.RemoveAll()
		mu.Lock()
		defer mu.Unlock()
		sidInQuery = q.Get("_sid")
		overwrite = r.FormValue("overwrite")
		return `{"success":true,"data":{}}`
	})
	if _, err := h.call("fs_upload", map[string]any{
		"filename": "movie.torrent", "content_base64": "dGVzdA==",
		"destination": "/downloads", "overwrite": true,
	}); err != nil {
		t.Fatalf("fs_upload: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if sidInQuery != "s-1" {
		t.Errorf("upload _sid = %q, want s-1 in the query string", sidInQuery)
	}
	if overwrite != "true" {
		t.Errorf("upload overwrite = %q, want true", overwrite)
	}
}
