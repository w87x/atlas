package scheduler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/tracker"
)

// The window is pure arithmetic: a same-day window, one that crosses midnight, and the off cases —
// an empty end, both ends equal, a typo. A typo disables the quiet hours rather than holding every
// job forever.
func TestQuietWindow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 2, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name string
		au   settings.Autonomy
		t    time.Time
		want bool
	}{
		{"same-day window, inside", settings.Autonomy{QuietStart: "09:00", QuietEnd: "17:00"}, at(12, 0), true},
		{"same-day window, the start minute is in", settings.Autonomy{QuietStart: "09:00", QuietEnd: "17:00"}, at(9, 0), true},
		{"same-day window, the end minute is out", settings.Autonomy{QuietStart: "09:00", QuietEnd: "17:00"}, at(17, 0), false},
		{"same-day window, the minute before", settings.Autonomy{QuietStart: "09:00", QuietEnd: "17:00"}, at(8, 59), false},
		{"crossing window, late night", settings.Autonomy{QuietStart: "23:00", QuietEnd: "07:00"}, at(23, 30), true},
		{"crossing window, after midnight", settings.Autonomy{QuietStart: "23:00", QuietEnd: "07:00"}, at(0, 0), true},
		{"crossing window, the end minute is out", settings.Autonomy{QuietStart: "23:00", QuietEnd: "07:00"}, at(7, 0), false},
		{"crossing window, the hour before", settings.Autonomy{QuietStart: "23:00", QuietEnd: "07:00"}, at(22, 59), false},
		{"no start is no window", settings.Autonomy{QuietEnd: "07:00"}, at(23, 30), false},
		{"no end is no window", settings.Autonomy{QuietStart: "23:00"}, at(23, 30), false},
		{"both ends equal is no window", settings.Autonomy{QuietStart: "23:00", QuietEnd: "23:00"}, at(23, 0), false},
		{"an impossible hour disables the window", settings.Autonomy{QuietStart: "23:00", QuietEnd: "25:00"}, at(23, 30), false},
		{"a word disables the window", settings.Autonomy{QuietStart: "23:00", QuietEnd: "7am"}, at(23, 30), false},
	}
	for _, tc := range cases {
		if got := quietWindow(tc.au, tc.t, time.UTC); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// setQuiet writes the autonomy quiet window over the test setup's {enabled: true}.
func setQuiet(t *testing.T, s *Service, start, end string) {
	t.Helper()
	if err := s.Settings.Set(context.Background(), settings.KeyAutonomy, settings.Autonomy{Enabled: true, QuietStart: start, QuietEnd: end}); err != nil {
		t.Fatal(err)
	}
}

// hhmm renders a clock time d away from base in the zone the scheduler's loc() falls back to.
func hhmm(base time.Time, d time.Duration) string {
	t := base.Add(d)
	return fmt.Sprintf("%02d:%02d", t.Hour(), t.Minute())
}

// A job due inside the window is held, not lost: next_run stays in the past, and the first tick
// after the window closes fires it exactly once. A ±30m window around now always holds now,
// whatever the midnight crossing; a window 2h ahead never does.
func TestTickHoldsDueCronDuringQuietHours(t *testing.T) {
	s, rc := setup(t)
	ctx := context.Background()
	now := time.Now().In(time.Local)
	setQuiet(t, s, hhmm(now, -30*time.Minute), hhmm(now, 30*time.Minute))
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run) VALUES('Night watch','Atlas','@every 30m','p',true,false, now()-interval '1 hour')`)

	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("a job due inside the quiet window must be held, got %d tasks", got)
	}
	var next *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT next_run FROM crons WHERE name='Night watch'`).Scan(&next); err != nil || next == nil {
		t.Fatalf("next_run must still be there: %v", err)
	}
	if next.After(now) {
		t.Fatal("a held job must keep its past next_run — the window's first tick fires it")
	}
	if !s.quietNotified {
		t.Fatal("the window's first tick raises the once-per-window flag")
	}

	// the window closes: the first tick fires the held job once, and the flag resets for the next window
	setQuiet(t, s, hhmm(now, 2*time.Hour), hhmm(now, 3*time.Hour))
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("the first tick after the window must fire the held job once, got %d tasks", got)
	}
	if !rc.has("cron.fired") {
		t.Fatal("expected a cron.fired event")
	}
	if s.quietNotified {
		t.Fatal("the flag must reset when the window closes")
	}
}

// Event-driven firings are skipped with no make-up, as the no-model skip does: the call returns 0
// and enqueues nothing; the next event after the window fires.
func TestFireEventsSkippedDuringQuietHours(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,trigger,once) VALUES('Episodes','Atlas','','p',true,false,'{"tracker":"tv"}'::jsonb,false)`)
	ev := []tracker.Event{{Kind: "changed", Key: "Breaking Bad", Detail: "status: upcoming → aired"}}

	now := time.Now().In(time.Local)
	setQuiet(t, s, hhmm(now, -30*time.Minute), hhmm(now, 30*time.Minute))
	n, err := s.FireEvents(ctx, "tv", ev)
	if err != nil || n != 0 {
		t.Fatalf("want 0 fired during the window, got %d (%v)", n, err)
	}
	if got := len(cronTasks(t, s)); got != 0 {
		t.Fatalf("a quiet-skipped firing must enqueue nothing, got %d tasks", got)
	}

	setQuiet(t, s, hhmm(now, 2*time.Hour), hhmm(now, 3*time.Hour))
	n, err = s.FireEvents(ctx, "tv", ev)
	if err != nil || n != 1 {
		t.Fatalf("want 1 fired after the window, got %d (%v)", n, err)
	}
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("the event firing must enqueue one task, got %d", got)
	}
}

// One-shot jobs are exempt: "check the result tonight at 8" is a time the user asked for, not
// autonomy guessing — a due once job fires inside the window like anywhere else.
func TestOnceJobFiresDuringQuietHours(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	now := time.Now().In(time.Local)
	setQuiet(t, s, hhmm(now, -30*time.Minute), hhmm(now, 30*time.Minute))
	insertCron(t, s, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run,once) VALUES('Tonight','Atlas','','p',true,false, now()-interval '1 hour', true)`)
	s.tick(ctx)
	if got := len(cronTasks(t, s)); got != 1 {
		t.Fatalf("a due one-shot job must fire inside the quiet window, got %d tasks", got)
	}
	var st string
	if err := s.DB.QueryRow(ctx, `SELECT status FROM tasks WHERE from_name='Tonight'`).Scan(&st); err != nil || st != tasks.Queued {
		t.Fatalf("the one-shot task must be queued, got %q (%v)", st, err)
	}
}
