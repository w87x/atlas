package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// One-shot schedules: the once-shaped half of autonomy. "Remind me in 20 minutes", "check the
// result tonight at 8" — before this existed, such an ask could only be a recurring cron, which
// re-fires daily (or yearly, for a day-pinned date) until something finishes it. A once job carries
// its single firing time in next_run, fires like any cron, and finishes itself.

// ParseAt reads a one-shot firing time in the shapes a user actually says: relative ("in 20m",
// "in 2h30m", a bare "90m"), a clock time ("17:00", "17:00:30" — today, or tomorrow when that
// clock has already passed), a day-qualified clock ("today 17:00", "tomorrow 09:00") or an
// absolute datetime ("2026-12-09 17:00", ISO, or a bare date at midnight). It is deterministic:
// no guesswork beyond the today/tomorrow roll, and every failure names the accepted shapes.
func ParseAt(s string, now time.Time, loc *time.Location) (time.Time, error) {
	orig := strings.TrimSpace(s)
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return time.Time{}, errors.New("no time given")
	}
	// relative: "in <duration>", or a bare duration when it parses as one
	if rel := strings.TrimSpace(strings.TrimPrefix(s, "in ")); rel != s || isBareDuration(s) {
		d, err := time.ParseDuration(rel)
		if err != nil || d <= 0 {
			return time.Time{}, fmt.Errorf("could not read the wait in %q — use \"in 20m\" or \"in 2h30m\"", orig)
		}
		return now.Add(d), nil
	}
	// clock time, optionally qualified with today/tomorrow
	day := 0
	if rest, ok := strings.CutPrefix(s, "tomorrow "); ok {
		day, s = 1, rest
	} else if rest, ok = strings.CutPrefix(s, "today "); ok {
		s = rest
	}
	for _, layout := range []string{"15:04", "15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			out := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc).AddDate(0, 0, day)
			if day == 0 && !out.After(now) {
				out = out.AddDate(0, 0, 1) // that clock already passed today: tomorrow
			}
			return out, nil
		}
	}
	// absolute datetime — against the original case: an ISO separator T must not be
	// lowercased away before the layout tries to match it
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, orig, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("could not read the time %q — use \"in 20m\", \"17:00\", \"tomorrow 09:00\" or \"2026-12-09 17:00\"", orig)
}

// isBareDuration says whether s reads as a bare duration ("90m", "2h") rather than a clock or
// date; a bare number is not one.
func isBareDuration(s string) bool {
	if s == "" || !strings.ContainsAny(s, "hms") {
		return false
	}
	_, err := time.ParseDuration(s)
	return err == nil
}

// fireOnce fires a one-shot job whose time has come and finishes it. The row is finished before
// the task is enqueued — a crash between the two cannot double-fire — and put back if the enqueue
// fails, so the firing is lost only when creating the task itself is impossible.
func (s *Service) fireOnce(ctx context.Context, c Cron, now time.Time) {
	if c.NextRun == nil || c.NextRun.After(now) {
		return
	}
	if _, err := s.DB.Exec(ctx, `UPDATE crons SET last_run=now(), enabled=false, next_run=NULL, finished_at=now(), finished_note='one-shot: fired at its time' WHERE id=$1`, c.ID); err != nil {
		s.logf("warn", "cron %q could not be finished: %v", c.Name, err)
		return
	}
	if s.LLM != nil {
		if down, _, _ := s.LLM.Down(); down { // no model reachable: skip rather than queue a failure
			s.logf("info", "cron %q skipped: no model reachable", c.Name)
			return
		}
	}
	if err := s.fireCron(ctx, c); err != nil {
		s.logf("warn", "cron %q failed to enqueue, switched back on: %v", c.Name, err)
		_, _ = s.DB.Exec(ctx, `UPDATE crons SET enabled=true, next_run=$2, finished_at=NULL, finished_note='' WHERE id=$1`, c.ID, c.NextRun)
		return
	}
	s.emit("cron.fired", map[string]any{"id": c.ID, "name": c.Name})
	if s.Notify != nil {
		s.Notify("cron", "info", "Schedule fired", fmt.Sprintf("“%s” started", c.Name))
	}
}
