package scheduler

import (
	"context"
	"strconv"
	"strings"
	"time"

	"atlas/internal/settings"
)

// Quiet hours: the half of autonomy's manners that says when not to knock. A window (in the user's
// time zone) in which scheduled autonomy stays quiet — a time-based job due inside it is held, not
// lost: its next_run stays in the past, so the first tick after the window fires it once, exactly
// like a schedule missed while the machine slept does. Event-driven firings (FireEvents) are
// skipped with no make-up: the tracker's events are committed, and a job waiting on them reacts to
// the next one after the window — as the tick's no-model-reachable skip does. One-shot jobs are
// exempt: "check the result tonight at 8" is a time the user asked for, not autonomy guessing.

// quietActive reports whether t falls inside the autonomy quiet window.
func (s *Service) quietActive(ctx context.Context, t time.Time) bool {
	return quietWindow(s.autonomy(ctx), t, s.loc(ctx))
}

// quietWindow is the pure half: the window in the given zone, at the given instant. The window
// may cross midnight (23:00–07:00); either end missing or unparseable, or both ends equal, means
// no window at all — a typo disables the quiet hours rather than holding every job forever.
func quietWindow(au settings.Autonomy, t time.Time, loc *time.Location) bool {
	start, ok1 := parseHHMM(au.QuietStart)
	end, ok2 := parseHHMM(au.QuietEnd)
	if !ok1 || !ok2 || start == end {
		return false
	}
	local := t.In(loc)
	min := local.Hour()*60 + local.Minute()
	if start < end {
		return min >= start && min < end
	}
	return min >= start || min < end // crosses midnight
}

// parseHHMM reads a "HH:MM" window end into minutes since midnight.
func parseHHMM(v string) (int, bool) {
	h, m, ok := strings.Cut(strings.TrimSpace(v), ":")
	if !ok {
		return 0, false
	}
	hh, err1 := strconv.Atoi(strings.TrimSpace(h))
	mm, err2 := strconv.Atoi(strings.TrimSpace(m))
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, false
	}
	return hh*60 + mm, true
}
