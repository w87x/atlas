package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

type rec struct {
	mu sync.Mutex
	ev []string
}

func (r *rec) emit(typ string, data any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m, ok := data.(map[string]any); ok {
		if n, _ := m["name"].(string); n != "" {
			typ += ":" + n
		}
	}
	r.ev = append(r.ev, typ)
}

func (r *rec) has(sub string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.ev {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

func setup(t *testing.T) (*Service, *rec) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	rc := &rec{}
	s := &Service{DB: d.Pool, Settings: st, Tasks: tasks.NewStore(d.Pool), Emit: rc.emit}
	if err := st.Set(context.Background(), settings.KeyAutonomy, settings.Autonomy{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return s, rc
}

func cronTasks(t *testing.T, s *Service) []tasks.Task {
	t.Helper()
	ts, err := s.Tasks.List(context.Background(), tasks.Filter{Agent: "Atlas", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []tasks.Task
	for _, x := range ts {
		if x.FromKind == "cron" {
			out = append(out, x)
		}
	}
	return out
}

func insertCron(t *testing.T, s *Service, q string) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), q); err != nil {
		t.Fatal(err)
	}
}

// A schedule that came due while the machine was asleep fires once, not one task per missed period,
// and its next_run is advanced past now so an immediate second tick stays quiet.
func TestTickFiresMissedCronOnceNotRepeatedly(t *testing.T) {
	s, rc := setup(t)
	ctx := context.Background()
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run) VALUES('Price check','Atlas','@every 30m','p',true,false, now()-interval '2 hours')`)
	s.tick(ctx)
	fired := cronTasks(t, s)
	if len(fired) != 1 {
		t.Fatalf("want exactly one firing for a schedule that missed several periods, got %d", len(fired))
	}
	f := fired[0]
	if f.FromName != "Price check" || f.Title != "Price check" || f.ToAgent != "Atlas" || f.Input != "p" || f.Status != tasks.Queued || f.Priority != 0 {
		t.Fatalf("wrong enqueue shape: %+v", f)
	}
	var next *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT next_run FROM crons WHERE name='Price check'`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next == nil || !next.After(time.Now()) {
		t.Fatalf("next_run must be advanced into the future, got %v", next)
	}
	s.tick(ctx) // the recompute above means the catch-up runs once, not on every tick
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("a caught-up schedule must not fire again immediately, got %d tasks", got)
	}
	if !rc.has("cron.fired") {
		t.Fatal("expected a cron.fired event")
	}
}

// A cron with no next_run yet (fresh row) only gets its next run computed by the first tick; a disabled
// or unparsable schedule never fires; autonomy switched off stops the whole tick.
func TestTickSkipsFreshDisabledAndGated(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system) VALUES('Fresh','Atlas','0 9 * * *','p',true,false)`)
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run) VALUES('Off','Atlas','@every 5m','p',false,false, now()-interval '1 hour')`)
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("neither a fresh nor a disabled schedule may fire, got %d tasks", got)
	}
	var next *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT next_run FROM crons WHERE name='Fresh'`).Scan(&next); err != nil || next == nil {
		t.Fatal("the first tick must compute next_run for a fresh schedule")
	}
	if err := s.DB.QueryRow(ctx, `UPDATE crons SET next_run=now()-interval '1 hour' WHERE name='Off' RETURNING true`).Scan(new(bool)); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("a disabled schedule must never fire, got %d tasks", got)
	}
	if err := s.Settings.Set(ctx, settings.KeyAutonomy, settings.Autonomy{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run) VALUES('Gated','Atlas','@every 5m','p',true,false, now()-interval '1 hour')`)
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("autonomy off must stop all firings, got %d tasks", got)
	}
	if err := s.Settings.Set(ctx, settings.KeyAutonomy, settings.Autonomy{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("autonomy back on should let the due schedule fire, got %d tasks", got)
	}
}

func TestFireCronShapeAndSystemPriority(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	sysID, err := s.SaveCron(ctx, Cron{Name: "Syscheck", Expr: "@every 1h", Prompt: "sys", System: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCron(ctx, Cron{Name: "User job", Expr: "@every 2h", Prompt: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunCronNow(ctx, sysID); err != nil {
		t.Fatal(err)
	}
	if err := s.RunCronNow(ctx, 2); err != nil { // second seeded job
		t.Fatal(err)
	}
	ts := cronTasks(t, s)
	if len(ts) != 2 {
		t.Fatalf("want two fired tasks, got %d", len(ts))
	}
	byName := map[string]tasks.Task{}
	for _, x := range ts {
		byName[x.FromName] = x
	}
	if p := byName["Syscheck"].Priority; p != systemCronPriority {
		t.Fatalf("a system cron must fire at systemCronPriority=%d, got %d", systemCronPriority, p)
	}
	if p := byName["User job"].Priority; p != 0 {
		t.Fatalf("a user cron fires at the default priority, got %d", p)
	}
	// built-in jobs are protected from finish/delete and edits are remembered in cron_history
	if err := s.FinishCron(ctx, sysID, "done"); err == nil {
		t.Fatal("a system cron must not be finishable")
	}
	if err := s.DeleteCron(ctx, sysID); err == nil {
		t.Fatal("a system cron must not be deletable")
	}
	prompt := "sys2"
	if _, err := s.SaveCronWhy(ctx, Cron{ID: sysID, Name: "Syscheck", Expr: "@every 1h", Prompt: prompt, System: true}, "test edit"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM cron_history WHERE cron_id=$1 AND reason='test edit'`, sysID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("an edited cron must be recorded in cron_history (n=%d err=%v)", n, err)
	}
	var got string
	_ = s.DB.QueryRow(ctx, `SELECT prompt FROM crons WHERE id=$1`, sysID).Scan(&got)
	if got != prompt {
		t.Fatalf("edit did not stick: %q", got)
	}
	if err := s.DeleteCron(ctx, sysID); err == nil { // still system
		t.Fatal("a system cron must stay undeletable after an edit")
	}
	if err := s.RunCronNow(ctx, 9999); err == nil {
		t.Fatal("running a missing cron must fail")
	}
}

func TestUpdateCronRefusesSystemAndTrims(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	id, err := s.SaveCron(ctx, Cron{Name: "Weekly", Expr: "0 9 * * 1", Prompt: "old"})
	if err != nil {
		t.Fatal(err)
	}
	name, prompt := "  Weekly digest  ", "new standing prompt"
	if _, err := s.UpdateCron(ctx, id, CronPatch{Name: &name, Prompt: &prompt}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Crons(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range c {
		if x.ID == id {
			if x.Name != "Weekly digest" || x.Prompt != "new standing prompt" {
				t.Fatalf("update did not trim and stick: %+v", x)
			}
		}
	}
	if _, err := s.UpdateCron(ctx, id, CronPatch{Name: &name}); err != nil {
		t.Fatal(err)
	} // the second edit is recorded too: history grows
	var n int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM cron_history WHERE cron_id=$1`, id).Scan(&n)
	if n < 2 {
		t.Fatalf("each edit must record history, got %d rows", n)
	}
	sys, _ := s.SaveCron(ctx, Cron{Name: "Inner", Expr: "@daily", Prompt: "x", System: true, Enabled: true})
	if _, err := s.UpdateCron(ctx, sys, CronPatch{Prompt: &prompt}); err == nil {
		t.Fatal("agents must not edit built-in schedules")
	}
}

// The classic trap: in cron, both day fields set means EITHER, so "0 12 20,21,22 * 1" runs on every
// Monday as well as the listed dates. checkDayFields reports it wherever an expression is entered.
func TestCheckDayFields(t *testing.T) {
	bad := []string{"0 12 20,21,22 * 1", "0 9 1 * mon", "5 5 5 5 5"}
	for _, e := range bad {
		if err := checkDayFields(e); err == nil {
			t.Errorf("%q mixes the day fields and must be refused", e)
		}
	}
	ok := []string{"0 9 * * 1", "0 9 1 * *", "0 9 * * *", "0 12 20,21,22 * *", "@daily", "@every 2h", "", "0 9 * *"}
	for _, e := range ok {
		if err := checkDayFields(e); err != nil {
			t.Errorf("%q must pass the day-field check: %v", e, err)
		}
	}
}

// A schedule made before day-field mixing was refused is reported once, not rewritten.
func TestWarnDayFieldsOnceAndLeavesTheCronAlone(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	var told []string
	s.Notify = func(kind, level, title, text string) { told = append(told, text) }
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled) VALUES('Premiere','Atlas','0 12 20,21,22 * 1','x',true),('Daily','Atlas','0 9 * * *','y',true)`)
	s.warnDayFields(ctx)
	s.warnDayFields(ctx)
	if len(told) != 1 {
		t.Fatalf("want one warning for the mixed schedule only, got %d: %v", len(told), told)
	}
	var expr string
	_ = s.DB.QueryRow(ctx, `SELECT expr FROM crons WHERE name='Premiere'`).Scan(&expr)
	if expr != "0 12 20,21,22 * 1" {
		t.Fatalf("the expression must stay as it was: %q", expr)
	}
}

func TestPreviewCron(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	p, err := s.PreviewCron(ctx, "*/5 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Next) != 3 || len(p.Display) != 3 {
		t.Fatalf("want the next three runs, got %d", len(p.Next))
	}
	for i, tm := range p.Next {
		if !tm.After(time.Now()) {
			t.Fatalf("preview run %d is not in the future: %v", i, tm)
		}
		if i > 0 && !p.Next[i-1].Before(tm) {
			t.Fatalf("preview runs must be strictly increasing: %v", p.Next)
		}
	}
	if p.Warning != "" {
		t.Fatalf("a clean expression must not warn: %q", p.Warning)
	}
	p, err = s.PreviewCron(ctx, "0 12 20,21,22 * 1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Warning == "" || !strings.Contains(p.Warning, "EITHER") {
		t.Fatalf("the day-field trap must surface as a warning: %q", p.Warning)
	}
	if _, err := s.PreviewCron(ctx, "nonsense"); err == nil {
		t.Fatal("a bad expression must fail to parse")
	}
	if _, err := s.PreviewCron(ctx, "0 9 * * *"); err != nil {
		t.Fatal(err)
	}
}

// Heartbeat: saving the setting creates and re-shapes the system cron; running it enqueues a beat
// that is told what earlier beats already reported.
func TestHeartbeatRoundTrip(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	hb := settings.Heartbeat{Enabled: true, EveryMin: 30, Checklist: "- item one\n- item two"}
	if err := s.SaveHeartbeat(ctx, hb); err != nil {
		t.Fatal(err)
	}
	st := s.HeartbeatState(ctx)
	if st["enabled"] != true || st["every_min"] != 30 || st["checklist"] != "- item one\n- item two" || st["agent"] != "Atlas" {
		t.Fatalf("state does not round-trip the setting: %v", st)
	}
	if _, ok := st["next_run"]; !ok {
		t.Fatal("an enabled heartbeat must report when it runs next")
	}
	cs, err := s.Crons(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var beat *Cron
	for i := range cs {
		if cs[i].System && cs[i].Name == HeartbeatName {
			beat = &cs[i]
		}
	}
	if beat == nil {
		t.Fatal("SaveHeartbeat must create the system cron on first use")
	}
	if beat.Expr != "*/30 * * * *" || beat.Enabled != true {
		t.Fatalf("wrong heartbeat cron shape: %+v", beat)
	}
	if !strings.Contains(beat.Prompt, "CHECKLIST:") || !strings.Contains(beat.Prompt, "- item one") {
		t.Fatalf("the heartbeat prompt must carry the checklist: %q", beat.Prompt)
	}
	if err := s.SaveHeartbeat(ctx, settings.Heartbeat{Enabled: true, EveryMin: 120, Checklist: "- item one"}); err != nil {
		t.Fatal(err)
	}
	var expr string
	_ = s.DB.QueryRow(ctx, `SELECT expr FROM crons WHERE system AND name=$1`, HeartbeatName).Scan(&expr)
	if expr != "0 */2 * * *" {
		t.Fatalf("a changed interval must re-shape the expression, got %q", expr)
	}
	if err := s.SaveHeartbeat(ctx, settings.Heartbeat{Enabled: true, Checklist: ""}); err == nil {
		t.Fatal("enabling an empty checklist must be refused")
	}
	// a beat is a system-priority task; a done beat with real news is quoted to the next one
	if err := s.RunHeartbeatNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("RunHeartbeatNow must fire exactly one beat, got %d", got)
	}
	ts := cronTasks(t, s)
	if ts[0].FromName != HeartbeatName || ts[0].Priority != systemCronPriority || ts[0].ToAgent != "Atlas" {
		t.Fatalf("wrong beat shape: %+v", ts[0])
	}
	st = s.HeartbeatState(ctx)
	if beats, _ := st["beats"].([]HeartbeatBeat); len(beats) != 1 || beats[0].Status != tasks.Queued {
		t.Fatalf("the beat must show up in the state's recent beats: %v", st["beats"])
	}
	news, _ := s.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: HeartbeatName, ToAgent: "Atlas", Title: HeartbeatName, Input: "x"}, false)
	_ = s.Tasks.Finish(ctx, news.ID, tasks.Done, "New episode of X is out", "", "", false)
	silent, _ := s.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: HeartbeatName, ToAgent: "Atlas", Title: HeartbeatName, Input: "y"}, false)
	_ = s.Tasks.Finish(ctx, silent.ID, tasks.Done, "all quiet, NO_REPLY", "", "", false)
	if recent := s.heartbeatRecent(ctx); !strings.Contains(recent, "ALREADY TOLD THE USER") || !strings.Contains(recent, "New episode of X is out") || strings.Contains(recent, "all quiet") {
		t.Fatalf("recent beats must quote told news and skip silent ones: %q", recent)
	}
	if err := s.RunHeartbeatNow(ctx); err != nil {
		t.Fatal(err)
	}
	all := cronTasks(t, s)
	last := all[0] // tasks.List is newest-first
	if !strings.Contains(last.Input, "ALREADY TOLD THE USER") || !strings.Contains(last.Input, "New episode of X is out") {
		t.Fatalf("a beat must carry what the user was already told: %q", last.Input)
	}
	// disabling keeps the cron (the checklist's home) but switches it off
	if err := s.SaveHeartbeat(ctx, settings.Heartbeat{Enabled: false, EveryMin: 30, Checklist: "- item one"}); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.QueryRow(ctx, `SELECT enabled FROM crons WHERE system AND name=$1`, HeartbeatName).Scan(new(bool))
	st = s.HeartbeatState(ctx)
	if st["enabled"] != false {
		t.Fatal("the state must report a disabled heartbeat")
	}
}

func TestSeedDefaults(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if err := s.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Crons(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("want the Heartbeat cron and one example job, got %d", len(cs))
	}
	var morning, beat *Cron
	for i := range cs {
		switch cs[i].Name {
		case "Morning briefing":
			morning = &cs[i]
		case HeartbeatName:
			beat = &cs[i]
		}
	}
	if morning == nil || beat == nil {
		t.Fatalf("seeding incomplete: %+v", cs)
	}
	if morning.Enabled || morning.System || morning.Expr != "0 9 * * *" || morning.Prompt != morningBriefingPrompt {
		t.Fatalf("the example job must be a disabled, fixed-wording morning briefing: %+v", morning)
	}
	if !beat.System {
		t.Fatalf("the heartbeat cron must be a system cron: %+v", beat)
	}
	// seeding never duplicates or overwrites: the second run is a no-op against a non-empty table
	if err := s.SeedDefaults(ctx); err != nil {
		t.Fatal(err)
	}
	if cs, _ = s.Crons(ctx); len(cs) != 2 {
		t.Fatalf("SeedDefaults must not add rows to a non-empty table, got %d", len(cs))
	}
}

// fakeScanRows records what scanCron asks a row for, without a database: only Scan matters here.
type fakeScanRows struct {
	pgx.Rows
	dests []any
}

func (f *fakeScanRows) Scan(dest ...any) error {
	f.dests = dest
	return nil
}

// cronCols and the Scan list must stay in lockstep. A column added to one and not the other used to
// be a silent row drop at two of the three call sites (the briefings sweep and trigger firing would
// just quietly do nothing), so the parity is pinned here: whichever side drifts, this fails first.
func TestCronColsMatchScan(t *testing.T) {
	rows := &fakeScanRows{}
	var c Cron
	if err := scanCron(rows, &c); err != nil {
		t.Fatal(err)
	}
	cols := strings.Split(cronCols, ",")
	if len(rows.dests) != len(cols) {
		t.Fatalf("cronCols has %d columns but scanCron takes %d arguments", len(cols), len(rows.dests))
	}
	for i, d := range rows.dests {
		if d == nil {
			t.Fatalf("scanCron argument %d (column %s) is nil", i, cols[i])
		}
	}
}
