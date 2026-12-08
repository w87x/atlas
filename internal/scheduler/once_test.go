package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"atlas/internal/tools"
)

// ParseAt must read the shapes a user actually says, deterministically, and name
// the accepted shapes when it cannot.
func TestParseAt(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, loc)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"in 20m", now.Add(20 * time.Minute)},
		{"in 2h30m", now.Add(150 * time.Minute)},
		{"90m", now.Add(90 * time.Minute)},
		{"in 90s", now.Add(90 * time.Second)},
		{"17:00", time.Date(2026, 12, 8, 17, 0, 0, 0, loc)},
		{"17:00:30", time.Date(2026, 12, 8, 17, 0, 30, 0, loc)},
		{"09:00", time.Date(2026, 12, 9, 9, 0, 0, 0, loc)},          // that clock passed today: tomorrow
		{"today 17:00", time.Date(2026, 12, 8, 17, 0, 0, 0, loc)},   // qualified: no roll
		{"tomorrow 09:00", time.Date(2026, 12, 9, 9, 0, 0, 0, loc)}, // qualified: exactly tomorrow
		{"2026-12-09 17:00", time.Date(2026, 12, 9, 17, 0, 0, 0, loc)},
		{"2026-12-10T08:30", time.Date(2026, 12, 10, 8, 30, 0, 0, loc)},
		{"2026-12-10", time.Date(2026, 12, 10, 0, 0, 0, 0, loc)},
	}
	for _, c := range cases {
		got, err := ParseAt(c.in, now, loc)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("ParseAt(%q) = %v %v, want %v", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "sometime soon", "2020-01-01 00:00 tomorrow", "in", "17 past 5"} {
		if got, err := ParseAt(bad, now, loc); err == nil {
			t.Errorf("ParseAt(%q) = %v, want an error", bad, got)
		}
	}
}

// A once job whose time has come fires exactly one task and finishes itself; a
// second tick stays quiet. This is the once-shaped promise the recurring
// expression could not make honestly.
func TestTickFiresOnceJobAndFinishesIt(t *testing.T) {
	s, rc := setup(t)
	ctx := context.Background()
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run,once) VALUES('Pizza out','Atlas','','remind the user the pizza is ready',true,false, now()-interval '1 minute', true)`)
	s.tick(ctx)
	fired := cronTasks(t, s)
	if len(fired) != 1 {
		t.Fatalf("a due one-shot job must fire once, got %d tasks", len(fired))
	}
	if fired[0].FromName != "Pizza out" || fired[0].Input != "remind the user the pizza is ready" {
		t.Fatalf("wrong enqueue shape: %+v", fired[0])
	}
	var enabled bool
	var note string
	var next *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT enabled, finished_note, next_run FROM crons WHERE name='Pizza out'`).Scan(&enabled, &note, &next); err != nil {
		t.Fatal(err)
	}
	if enabled || !strings.Contains(note, "one-shot") || next != nil {
		t.Fatalf("the job must finish itself: enabled=%v note=%q next=%v", enabled, note, next)
	}
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("a finished one-shot must not fire again, got %d tasks", got)
	}
	if !rc.has("cron.fired") {
		t.Fatal("expected a cron.fired event")
	}
}

// A once job still in the future does not fire, and creating one through the
// tool lands the row in the right shape.
func TestCreateOnceJobViaTool(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	tl, _ := reg.Get("cron_create")
	run := func(args string) (string, error) {
		v, e := tl.Run(ctx, &tools.Env{}, json.RawMessage(args))
		return v, e
	}
	out, err := run(`{"name":"Check the render","at":"in 5m","prompt":"check whether the render finished and tell the user"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "fires once at") || !strings.Contains(out, "finishes itself") {
		t.Fatalf("the answer must say it is one-shot: %s", out)
	}
	var once bool
	var expr string
	var next *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT once, expr, next_run FROM crons WHERE name='Check the render'`).Scan(&once, &expr, &next); err != nil {
		t.Fatal(err)
	}
	if !once || expr != "" || next == nil || time.Until(*next) < 4*time.Minute || time.Until(*next) > 6*time.Minute {
		t.Fatalf("the row must be one-shot with its time: once=%v expr=%q next=%v", once, expr, next)
	}
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("a future one-shot must not fire, got %d tasks", got)
	}

	// at does not combine with expr or trigger, and a past time is refused
	if _, err := run(`{"name":"Bad","at":"in 5m","expr":"@daily","prompt":"p"}`); err == nil || !strings.Contains(err.Error(), "do not combine") {
		t.Fatalf("at + expr must be refused, got %v", err)
	}
	if _, err := run(`{"name":"Bad","at":"2020-01-01 00:00","prompt":"p"}`); err == nil || !strings.Contains(err.Error(), "past") {
		t.Fatalf("a past time must be refused, got %v", err)
	}
	if _, err := run(`{"name":"Bad","at":"maybe later","prompt":"p"}`); err == nil || !strings.Contains(err.Error(), "could not read the time") {
		t.Fatalf("an unreadable time must be refused with the accepted shapes, got %v", err)
	}
}

// A once job keeps its shape through edits: renaming and re-prompting work,
// turning it recurring is refused with where to go instead.
func TestUpdateOnceJobRefusesRecurrence(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	at := time.Now().Add(time.Hour)
	id, err := s.SaveCron(ctx, Cron{Name: "Later", Prompt: "p", Enabled: true, Once: true, NextRun: &at})
	if err != nil {
		t.Fatal(err)
	}
	name := "Much later"
	if _, err := s.UpdateCron(ctx, id, CronPatch{Name: &name}); err != nil {
		t.Fatalf("a rename must work: %v", err)
	}
	expr := "@daily"
	if _, err := s.UpdateCron(ctx, id, CronPatch{Expr: &expr}); err == nil || !strings.Contains(err.Error(), "one-shot") {
		t.Fatal("turning a one-shot job recurring must be refused with guidance")
	}
	// the direct save path enforces the same honesty: a past time, or at with a trigger
	past := time.Now().Add(-time.Hour)
	if _, err := s.SaveCron(ctx, Cron{Name: "Stale", Prompt: "p", Enabled: true, Once: true, NextRun: &past}); err == nil || !strings.Contains(err.Error(), "past") {
		t.Fatal("a past one-shot time must be refused")
	}
}
