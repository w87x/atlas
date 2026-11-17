package synology

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"assistant/internal/settings"
	"assistant/internal/testutil"
)

// ── pure detection logic ───────────────────────────────────────────────────

func TestWatchDiff(t *testing.T) {
	task := func(id string, status int, size int64) dsTask {
		return dsTask{ID: id, Title: "t-" + id, Status: dsTaskStatus(dsStatusName(status)), Size: size}
	}
	byID := func(rows []watchRow) map[string]watchRow {
		out := make(map[string]watchRow, len(rows))
		for _, r := range rows {
			out[r.TaskID] = r
		}
		return out
	}

	t.Run("first sight of a downloading task", func(t *testing.T) {
		rows, events := watchDiff([]dsTask{task("dbid_1", 2, 100)}, nil)
		if len(events) != 0 {
			t.Errorf("events = %d, want 0", len(events))
		}
		if r := byID(rows)["dbid_1"]; r.Done || r.Moved {
			t.Errorf("new incomplete task recorded as %#v, want done=false, moved=false", r)
		}
	})
	t.Run("first sight of a finished task is settled, never an event", func(t *testing.T) {
		rows, events := watchDiff([]dsTask{task("dbid_1", 5, 100)}, nil)
		if len(events) != 0 {
			t.Errorf("events = %d, want 0 for a completion that predates the watcher", len(events))
		}
		if r := byID(rows)["dbid_1"]; !r.Done || !r.Moved {
			t.Errorf("pre-existing completion recorded as %#v, want done=true, moved=true", r)
		}
	})
	t.Run("downloading to finished is the event", func(t *testing.T) {
		prev, _ := watchDiff([]dsTask{task("dbid_1", 2, 100)}, nil)
		rows, events := watchDiff([]dsTask{task("dbid_1", 5, 100)}, byID(prev))
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
		if events[0].ID != "dbid_1" {
			t.Errorf("event task = %s, want dbid_1", events[0].ID)
		}
		if r := byID(rows)["dbid_1"]; !r.Done || r.Moved {
			t.Errorf("completed task recorded as %#v, want done=true, moved=false until settled", r)
		}
	})
	t.Run("seeding counts as complete", func(t *testing.T) {
		prev, _ := watchDiff([]dsTask{task("dbid_1", 2, 100)}, nil)
		_, events := watchDiff([]dsTask{task("dbid_1", 8, 100)}, byID(prev))
		if len(events) != 1 {
			t.Fatalf("events = %d, want 1 for downloading→seeding", len(events))
		}
	})
	t.Run("already-announced completions never fire again", func(t *testing.T) {
		prev, _ := watchDiff([]dsTask{task("dbid_1", 2, 100)}, nil)
		rows, _ := watchDiff([]dsTask{task("dbid_1", 5, 100)}, byID(prev))
		snap := byID(rows)
		_, events := watchDiff([]dsTask{task("dbid_1", 5, 100)}, snap)
		if len(events) != 0 {
			t.Errorf("events = %d, want 0 for a still-finished task", len(events))
		}
		// A finished task DSM puts back to work (re-download, hash check) and
		// finishes again is the same download: still exactly one announcement.
		rows, events = watchDiff([]dsTask{task("dbid_1", 2, 100)}, snap)
		if len(events) != 0 || byID(rows)["dbid_1"].Done != true {
			t.Errorf("regression to downloading lost the done flag or re-announced: %+v %d", byID(rows)["dbid_1"], len(events))
		}
		_, events = watchDiff([]dsTask{task("dbid_1", 5, 100)}, byID(rows))
		if len(events) != 0 {
			t.Errorf("events = %d, want 0 on the second completion of one task", len(events))
		}
	})
	t.Run("error to finished", func(t *testing.T) {
		prev, _ := watchDiff([]dsTask{task("dbid_1", 2, 100)}, nil)
		rows, _ := watchDiff([]dsTask{task("dbid_1", 101, 100)}, byID(prev)) // error
		_, events := watchDiff([]dsTask{task("dbid_1", 5, 100)}, byID(rows))
		if len(events) != 1 {
			t.Errorf("events = %d, want 1: a retried task that completes is done", len(events))
		}
	})
}

func TestMatchRule(t *testing.T) {
	cfg := settings.DownloadWatch{MovesEnabled: true, Rules: []settings.DownloadWatchRule{
		{Pattern: "ubuntu", Destination: "/media/iso", Enabled: true},
		{Pattern: "Arch.Linux", Destination: "/volume1/media/tv", Enabled: true},
		{Pattern: "disabled-rule", Destination: "/x", Enabled: false},
		{Pattern: "", Destination: "/everything", Enabled: true},
	}}
	if got := matchRule(cfg, "volume1", "Arch.Linux.S02E04"); got != "/media/tv" {
		t.Errorf("matchRule = %q, want the canonicalized /media/tv", got)
	}
	if got := matchRule(cfg, "volume1", "ubuntu-24.04-live-amd64.iso"); got != "/media/iso" {
		t.Errorf("matchRule = %q, want /media/iso", got)
	}
	if got := matchRule(cfg, "volume1", "debian-13.iso"); got != "" {
		t.Errorf("matchRule = %q, want nothing without a matching rule", got)
	}
	// The first matching rule wins, not the most specific one.
	cfg.Rules = []settings.DownloadWatchRule{
		{Pattern: "arch", Destination: "/media/tv", Enabled: true},
		{Pattern: "arch.linux.s02", Destination: "/media/season", Enabled: true},
	}
	if got := matchRule(cfg, "volume1", "Arch.Linux.S02E04"); got != "/media/tv" {
		t.Errorf("matchRule = %q, want the first matching rule /media/tv", got)
	}
	// A disabled switch or a rule whose destination is not a usable path on
	// the configured volume applies no move — bare roots and foreign volumes
	// must not send finished files somewhere the user did not name.
	cfg.Rules = []settings.DownloadWatchRule{
		{Pattern: "debian", Destination: "/volume2/media", Enabled: true},
		{Pattern: "debian", Destination: "/", Enabled: true},
		{Pattern: "debian", Destination: "/media/iso", Enabled: true},
	}
	if got := matchRule(cfg, "volume1", "debian-13.iso"); got != "/media/iso" {
		t.Errorf("matchRule = %q, want the only valid rule /media/iso", got)
	}
}

// ── snapshot store ─────────────────────────────────────────────────────────

func TestWatcherSnapshotRoundTrip(t *testing.T) {
	d := testutil.DB(t)
	w := &Watcher{DB: d.Pool}
	ctx := context.Background()

	row := watchRow{TaskID: "dbid_9", Title: "some.show.s01", Status: "downloading",
		Size: 42, Done: false, Moved: true, MoveTaskID: ""}
	if err := w.saveTask(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["dbid_9"] != row {
		t.Fatalf("loadTasks = %#v, want the stored row %#v", got, row)
	}

	row.Status, row.Size, row.Done, row.Moved, row.MoveTaskID = "finished", 43, true, false, "cfmid_2"
	if err := w.saveTask(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err = w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["dbid_9"] != row {
		t.Fatalf("upsert: loadTasks = %#v, want the updated row %#v", got, row)
	}
}

// ── settings shape ─────────────────────────────────────────────────────────

func TestDownloadWatchSettingsJSON(t *testing.T) {
	def := settings.DefaultDownloadWatch()
	if def.Enabled || def.MovesEnabled {
		t.Error("watcher and moves must be off by default")
	}
	if def.IntervalSeconds != 300 {
		t.Errorf("default interval = %d, want 300", def.IntervalSeconds)
	}
	blob := `{"enabled":true,"interval_seconds":60,"moves_enabled":true,
		"rules":[{"pattern":"arch","destination":"/media/tv","enabled":false}]}`
	var cfg settings.DownloadWatch
	if err := json.Unmarshal([]byte(blob), &cfg); err != nil {
		t.Fatal(err)
	}
	want := settings.DownloadWatch{Enabled: true, IntervalSeconds: 60, MovesEnabled: true,
		Rules: []settings.DownloadWatchRule{{Pattern: "arch", Destination: "/media/tv", Enabled: false}}}
	if cfg.Enabled != want.Enabled || cfg.IntervalSeconds != want.IntervalSeconds ||
		cfg.MovesEnabled != want.MovesEnabled || len(cfg.Rules) != 1 || cfg.Rules[0] != want.Rules[0] {
		t.Fatalf("unmarshal = %#v, want %#v", cfg, want)
	}
}

// ── end-to-end through the fake NAS ────────────────────────────────────────

// watchFlow wires a watcher against a powers-of-two-stage fake NAS: one task
// whose status the test advances, and handlers for the hygiene requests. It
// records every CopyMove start, status check and delete as "api:method" so
// the copy-then-delete wire behavior is assertable exactly.
type watchFlow struct {
	w     *Watcher
	h     *harness
	mu    sync.Mutex
	reqs  []string
	notes []string
}

func newWatchFlow(t *testing.T, handler func(q url.Values, r *http.Request) string) *watchFlow {
	t.Helper()
	h := newHarness(t, handler)
	var f watchFlow
	f.h = h
	f.w = &Watcher{Service: h.svc, DB: h.pool}
	// One status call per poll tick: bounded enough for steady poll loops.
	f.w.CopyWait = time.Nanosecond
	f.w.Notify = func(title, body string) {
		f.mu.Lock()
		f.notes = append(f.notes, title+"\n"+body)
		f.mu.Unlock()
	}
	return &f
}

func (f *watchFlow) record(kind url.Values) {
	f.mu.Lock()
	f.reqs = append(f.reqs, kind.Get("api")+":"+kind.Get("method")+":"+kind.Get("path"))
	f.mu.Unlock()
}

func (f *watchFlow) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func (f *watchFlow) notifications() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.notes...)
}

// ds2Body renders a one-task Download Station list page: status 2 downloading,
// 5 finished, 8 seeding.
func ds2Body(status int, destination string) string {
	return fmt.Sprintf(`{"success":true,"data":{"total":1,"task":[
		{"id":"dbid_1","title":"Arch.Linux.S02E04","status":%d,"size":734003200,
		 "additional":{"transfer":{"size_downloaded":734003200},"detail":{"destination":"%s"}}}]}}`,
		status, destination)
}

func moveCfg(moves bool) settings.DownloadWatch {
	cfg := settings.DefaultDownloadWatch()
	cfg.Enabled = true
	cfg.Rules = []settings.DownloadWatchRule{{Pattern: "arch.linux", Destination: "/media/tv", Enabled: true}}
	if moves {
		cfg.MovesEnabled = true
	}
	return cfg
}

// TestWatcherCopyThenDelete: a downloading→finished transition with a matching
// rule and moves enabled produces exactly one notification and the safe move
// on the wire — one CopyMove start without remove_src and without overwrite,
// then, only once the copy is confirmed, one delete of the source. A third
// poll with nothing changed is fully quiet, and the snapshot says settled.
func TestWatcherCopyThenDelete(t *testing.T) {
	var mu sync.Mutex
	state := 2
	var f *watchFlow
	f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
		switch q.Get("api") {
		case "SYNO.DownloadStation2.Task":
			mu.Lock()
			defer mu.Unlock()
			return ds2Body(state, "downloads")
		case "SYNO.FileStation.CopyMove":
			switch q.Get("method") {
			case "start":
				f.record(q)
				return `{"success":true,"data":{}}` // small copy: completed synchronously
			case "status":
				f.record(q)
				return `{"success":true,"data":{"finished":true}}`
			}
		case "SYNO.FileStation.Delete":
			f.record(q)
			return `{"success":true,"data":{}}`
		}
		return `{"success":true,"data":{}}`
	})
	ctx := context.Background()

	if err := f.w.poll(ctx, moveCfg(true)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.notifications()); n != 0 {
		t.Fatalf("downloading poll produced %d notification(s), want 0", n)
	}
	if got := f.requests(); len(got) != 0 {
		t.Fatalf("downloading poll touched the NAS filesystem: %v", got)
	}

	mu.Lock()
	state = 5
	mu.Unlock()
	if err := f.w.poll(ctx, moveCfg(true)); err != nil {
		t.Fatal(err)
	}

	if n := len(f.notifications()); n != 1 {
		t.Fatalf("completion poll produced %d notification(s), want 1", n)
	}
	notes := f.notifications()
	if wantTitle, wantBody := "Download complete: Arch.Linux.S02E04",
		"Arch.Linux.S02E04 (700.0 MB) finished downloading. Moved to /media/tv."; notes[0] != wantTitle+"\n"+wantBody {
		t.Errorf("notification = %+q, want %q then %q", notes[0], wantTitle, wantBody)
	}
	if got, want := f.requests(), []string{
		"SYNO.FileStation.CopyMove:start:[\"/downloads/Arch.Linux.S02E04\"]",
		"SYNO.FileStation.Delete:delete:[\"/downloads/Arch.Linux.S02E04\"]",
	}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("API requests = %v, want a copy then a delete of the source", got)
	}

	mu.Lock()
	state = 5
	mu.Unlock()
	before := len(f.requests())
	if err := f.w.poll(ctx, moveCfg(true)); err != nil {
		t.Fatal(err)
	}
	if after := len(f.requests()); after != before {
		t.Errorf("third poll made %d new request(s), want 0", after-before)
	}
	if n := len(f.notifications()); n != 1 {
		t.Errorf("repeated polls notified %d times, want exactly 1", n)
	}
	rows, err := f.w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows["dbid_1"]; !r.Done || !r.Moved || r.MoveTaskID != "" {
		t.Errorf("snapshot row = %#v, want done and moved with no task id left", r)
	}
	if r := f.requests()[0]; !strings.Contains(r, "Arch.Linux.S02E04") {
		t.Errorf("start request %q lost the source path", r)
	}
}

// TestWatcherMovesNeedConsent covers the two no-move cases end to end: moves
// disabled, and no rule matching the title. Either way the completion is
// announced, the snapshot settles, and not one file is touched.
func TestWatcherMovesNeedConsent(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  settings.DownloadWatch
	}{
		{"moves disabled", moveCfg(false)},
		{"no matching rule", func() settings.DownloadWatch {
			cfg := moveCfg(true)
			cfg.Rules[0].Pattern = "ubuntu.iso"
			return cfg
		}()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			state := 2
			var f *watchFlow
			f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
				if q.Get("api") == "SYNO.DownloadStation2.Task" {
					mu.Lock()
					defer mu.Unlock()
					return ds2Body(state, "downloads")
				}
				f.record(q)
				return `{"success":true,"data":{}}`
			})
			ctx := context.Background()
			if err := f.w.poll(ctx, tt.cfg); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			state = 5
			mu.Unlock()
			if err := f.w.poll(ctx, tt.cfg); err != nil {
				t.Fatal(err)
			}
			if n := len(f.notifications()); n != 1 {
				t.Fatalf("notifications = %d, want 1", n)
			}
			if got := f.requests(); len(got) != 0 {
				t.Errorf("file requests = %v, want none", got)
			}
			rows, err := f.w.loadTasks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if r := rows["dbid_1"]; !r.Done || !r.Moved {
				t.Errorf("snapshot row = %#v, want settled without a move", r)
			}
		})
	}
}

// TestWatcherPendingCopySettle: a copy that outruns the event tick is checked
// on later polls by its DSM task id — never started twice — and the delete
// happens only once the copy reports finished.
func TestWatcherPendingCopySettle(t *testing.T) {
	var mu sync.Mutex
	state := 2
	starts, statuses := 0, 0
	var f *watchFlow
	f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
		switch q.Get("api") {
		case "SYNO.DownloadStation2.Task":
			mu.Lock()
			defer mu.Unlock()
			return ds2Body(state, "downloads")
		case "SYNO.FileStation.CopyMove":
			switch q.Get("method") {
			case "start":
				mu.Lock()
				starts++
				mu.Unlock()
				f.record(q)
				return `{"success":true,"data":{"taskid":"cfmid_2"}}`
			case "status":
				mu.Lock()
				statuses++
				done := statuses >= 2
				mu.Unlock()
				f.record(q)
				return fmt.Sprintf(`{"success":true,"data":{"finished":%t}}`, done)
			}
		case "SYNO.FileStation.Delete":
			f.record(q)
			return `{"success":true,"data":{}}`
		}
		return `{"success":true,"data":{}}`
	})
	ctx := context.Background()
	cfg := moveCfg(true)

	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	state = 5
	mu.Unlock()
	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	notes := f.notifications()
	if n := len(notes); n != 1 {
		t.Fatalf("notifications = %d, want 1 (the copy pending, not done)", n)
	}
	if !strings.Contains(notes[0], "being copied to /media/tv") {
		t.Errorf("notification = %q, want the pending-copy wording", notes[0])
	}
	rows, err := f.w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows["dbid_1"]; r.Moved || r.MoveTaskID != "cfmid_2" {
		t.Errorf("pending row = %#v, want moved=false with the copy task id", r)
	}

	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if n := len(f.notifications()); n != 1 {
		t.Errorf("reviews of the same download notified %d times, want 1", n)
	}
	got := f.requests()
	want := []string{
		"SYNO.FileStation.CopyMove:start:[\"/downloads/Arch.Linux.S02E04\"]",
		"SYNO.FileStation.CopyMove:status:",
		"SYNO.FileStation.CopyMove:status:",
		"SYNO.FileStation.Delete:delete:[\"/downloads/Arch.Linux.S02E04\"]",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("API requests = %v, want one start, a status check per tick, one delete", got)
	}
	rows, err = f.w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows["dbid_1"]; !r.Moved || r.MoveTaskID != "" {
		t.Errorf("settled row = %#v, want moved with the task id cleared", r)
	}
}

// TestWatcherMoveFailureRetries: a move that Download Station refuses is
// announced as failed and retried on the next poll (copy attempts are
// idempotent-safe: overwrite=false), until the user turns moves off — then
// the pending move is cancelled and nothing is ever deleted.
func TestWatcherMoveFailureRetries(t *testing.T) {
	var mu sync.Mutex
	state := 2
	var f *watchFlow
	f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
		switch q.Get("api") {
		case "SYNO.DownloadStation2.Task":
			mu.Lock()
			defer mu.Unlock()
			return ds2Body(state, "downloads")
		case "SYNO.FileStation.CopyMove":
			if q.Get("method") == "start" {
				f.record(q)
				return `{"success":false,"error":{"code":403}}` // destination does not exist
			}
		}
		return `{"success":true,"data":{}}`
	})
	ctx := context.Background()
	cfg := moveCfg(true)

	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	state = 5
	mu.Unlock()
	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	notes := f.notifications()
	if len(notes) != 1 || !strings.Contains(notes[0], "Moving to /media/tv failed") {
		t.Fatalf("notification = %q, want the move failure", strings.Join(notes, "<>"))
	}
	if got := f.requests(); len(got) != 1 {
		t.Errorf("requests = %v, want a single copy attempt", got)
	}

	// Next poll: the pending move is attempted again (once), not deleted.
	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if n := len(f.notifications()); n != 1 {
		t.Errorf("a retried move failed again produced %d new notifications, want 0", n-1)
	}
	if got := f.requests(); len(got) != 2 {
		t.Errorf("requests = %v, want exactly one retry copy attempt", got)
	}
	for _, req := range f.requests() {
		if strings.Contains(req, "Delete") {
			t.Errorf("a failing move deleted something: %v", req)
		}
	}

	// Moves off: the pending move is cancelled, not resumed.
	cfg.MovesEnabled = false
	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if got := f.requests(); len(got) != 2 {
		t.Errorf("requests = %v, want no new attempt after moves were turned off", got)
	}
	rows, err := f.w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows["dbid_1"]; !r.Done || !r.Moved {
		t.Errorf("cancelled row = %#v, want settled with the failure left behind", r)
	}
}

// TestWatcherFirstSeenCompleteSettled: a task that was finished before the
// watcher ever looked is recorded as done but never announced or moved, even
// with a matching rule and moves enabled.
func TestWatcherFirstSeenCompleteSettled(t *testing.T) {
	var f *watchFlow
	f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
		if q.Get("api") == "SYNO.DownloadStation2.Task" {
			return ds2Body(5, "downloads")
		}
		f.record(q)
		return `{"success":true,"data":{}}`
	})
	ctx := context.Background()
	if err := f.w.poll(ctx, moveCfg(true)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.notifications()); n != 0 {
		t.Errorf("notifications = %d, want 0 for a completion never observed", n)
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("file requests = %v, want none", got)
	}
	rows, err := f.w.loadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := rows["dbid_1"]; !r.Done || !r.Moved {
		t.Errorf("snapshot row = %#v, want settled on first sight", r)
	}
}

// TestWatcherSkipsWhenAlreadyThere: a rule whose destination is the folder the
// download already lives in must not copy a file onto itself (or "move" it
// into the same place with a delete happily in tow).
func TestWatcherSkipsWhenAlreadyThere(t *testing.T) {
	var mu sync.Mutex
	state := 2
	var f *watchFlow
	f = newWatchFlow(t, func(q url.Values, r *http.Request) string {
		if q.Get("api") == "SYNO.DownloadStation2.Task" {
			mu.Lock()
			defer mu.Unlock()
			return ds2Body(state, "downloads")
		}
		f.record(q)
		return `{"success":true,"data":{}}`
	})
	ctx := context.Background()
	cfg := moveCfg(true)
	cfg.Rules[0].Destination = "/downloads"

	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	state = 5
	mu.Unlock()
	if err := f.w.poll(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if n := len(f.notifications()); n != 1 {
		t.Fatalf("notifications = %d, want 1", n)
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("file requests = %v, want none for a self-move", got)
	}
}
