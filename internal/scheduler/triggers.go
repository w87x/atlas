package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"atlas/internal/tasks"
	"atlas/internal/tracker"
)

// Event-driven crons. A cron with a Trigger fires on what a tracker observed — the reaction to the
// change itself, not a schedule that polls for it — through FireEvents, which the tracker snapshot
// flow calls with each batch of freshly committed events.

// triggerKinds is the vocabulary a trigger may filter on: exactly the kinds the tracker writes.
var triggerKinds = []string{"added", "changed", "missing", "back", "removed", "alert"}

// eventFireCooldown is the per-job quiet window between event-driven firings: one snapshot that
// changes many rows is one fire, and a burst of snapshots minutes apart must not stack runs of one
// job on top of each other.
const eventFireCooldown = 10 * time.Minute

// normalizeTrigger trims and standardizes what a trigger says, refusing what would never fire it:
// nothing to hang the intent on, or a kind outside the tracker's vocabulary — a typo there must fail
// loudly, not live on as a trigger that quietly matches nothing.
func normalizeTrigger(t *Trigger) error {
	if t == nil {
		return nil
	}
	t.Tracker = strings.TrimSpace(t.Tracker)
	if t.Tracker == "" {
		return errors.New("a trigger names the tracker whose events fire the job (see tracker_read)")
	}
	t.Key = strings.TrimSpace(t.Key)
	t.Column = strings.TrimSpace(t.Column)
	t.Contains = strings.TrimSpace(t.Contains)
	var kinds []string
	for _, k := range t.Kinds {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || slices.Contains(kinds, k) {
			continue
		}
		if !slices.Contains(triggerKinds, k) {
			return fmt.Errorf("unknown event kind %q (a tracker writes %s)", k, strings.Join(triggerKinds, ", "))
		}
		kinds = append(kinds, k)
	}
	t.Kinds = kinds
	return nil
}

// describe renders a trigger as one line, for cron_list and tool replies, e.g.
// "TV shows · added,changed · column status · contains 'aired'".
func (t *Trigger) describe() string {
	if t == nil {
		return ""
	}
	kinds := "any event"
	if len(t.Kinds) > 0 {
		kinds = strings.Join(t.Kinds, ",")
	}
	parts := []string{t.Tracker, kinds}
	if t.Key != "" {
		parts = append(parts, "key "+t.Key)
	}
	if t.Column != "" {
		parts = append(parts, "column "+t.Column)
	}
	if t.Contains != "" {
		parts = append(parts, fmt.Sprintf("contains '%s'", t.Contains))
	}
	return strings.Join(parts, " · ")
}

// eventMatches is the whole event rule, pure: the tracker's name must be the one named (events do not
// carry it, so the caller passes the tracker they came from), the kind one of the listed (any when
// none), the row the one keyed, and the column/contains filters must hold against the event's data —
// for events have no column names of their own: the top level of Data IS the changed columns
// ({"price":{"from":8,"to":14}}), the row's full columns for added/removed, {"value":…,"target":…}
// for alerts.
func eventMatches(t *Trigger, trackerName string, ev tracker.Event) bool {
	if t == nil || !strings.EqualFold(t.Tracker, trackerName) {
		return false
	}
	if len(t.Kinds) > 0 {
		ok := false
		for _, k := range t.Kinds {
			if strings.EqualFold(k, ev.Kind) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if t.Key != "" && ev.Key != t.Key {
		return false
	}
	if t.Column != "" {
		if _, ok := ev.Data[t.Column]; !ok {
			return false
		}
	}
	if t.Contains != "" && !dataContains(t.Column, t.Contains, ev.Data) {
		return false
	}
	return true
}

// dataContains answers the contains filter: the new value of the column (or of any column, when the
// trigger does not name one) as text holds the substring, case-insensitively. A change entry
// contributes its "to", an alert its plain "value", an added or removed row its plain value — the map
// shape tells them apart where event kinds say nothing.
func dataContains(column, contains string, data map[string]any) bool {
	needle := strings.ToLower(contains)
	one := func(v any) bool {
		if m, ok := v.(map[string]any); ok {
			if to, ok := m["to"]; ok {
				v = to
			}
		}
		return strings.Contains(strings.ToLower(fmt.Sprint(v)), needle)
	}
	if column != "" {
		v, ok := data[column]
		return ok && one(v)
	}
	for _, v := range data {
		if one(v) {
			return true
		}
	}
	return false
}

// FireEvents hands one tracker's freshly committed events to its event-driven crons: every enabled
// cron whose trigger names this tracker and matches an event fires once, the matched events listed in
// a preamble above its standing prompt. Like the tick, firing is inline enqueueing of one task — as
// cheap as time-based firings already are — and the orchestrator runs it outside this call; there is
// deliberately no goroutine of its own. Anti-spam: a cron stays quiet while a run it fired earlier is
// still unfinished (found through the from_kind='cron'/from_name bookkeeping every firing writes) and
// for eventFireCooldown after its last event firing. Each call is its own batch — nothing accumulates
// between calls but the cooldown. Nil-safe without a DB so any caller may hand events over blindly.
func (s *Service) FireEvents(ctx context.Context, trackerName string, events []tracker.Event) (int, error) {
	if s == nil || s.DB == nil || s.Tasks == nil || len(events) == 0 {
		return 0, nil
	}
	if s.quietActive(ctx, time.Now()) {
		// quiet hours: event firings are skipped, not made up — the tracker's events are committed,
		// and a job waiting on them reacts to the next one after the window (as the no-model skip does)
		s.logf("info", "quiet hours: %d event(s) from %q held for the window", len(events), trackerName)
		return 0, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT `+cronCols+` FROM crons WHERE enabled AND trigger IS NOT NULL AND lower(trigger->>'tracker')=lower($1)`, trackerName)
	if err != nil {
		return 0, err
	}
	var crons []Cron
	for rows.Next() {
		var c Cron
		if err := scanCron(rows, &c); err != nil {
			// a schema mismatch here used to drop the row without a word; a trigger that silently
			// never fires is the worst failure mode this service has, so the error goes up, not out
			rows.Close()
			return 0, err
		}
		crons = append(crons, c)
	}
	rows.Close()
	fired := 0
	for _, c := range crons {
		var matched []tracker.Event
		for _, ev := range events {
			if eventMatches(c.Trigger, trackerName, ev) {
				matched = append(matched, ev)
			}
		}
		if len(matched) == 0 || s.staysQuiet(ctx, c) {
			continue
		}
		_, _ = s.DB.Exec(ctx, `UPDATE crons SET last_run=now() WHERE id=$1`, c.ID) // next_run stays the timer's
		if s.LLM != nil {
			if down, _, _ := s.LLM.Down(); down { // no model is reachable: skip rather than queue one more failure, as the tick does
				s.logf("info", "cron %q skipped: no model reachable", c.Name)
				continue
			}
		}
		if err := s.fireTriggered(ctx, c, trackerName, matched); err != nil {
			s.logf("warn", "cron %q failed to enqueue: %v", c.Name, err)
			continue
		}
		fired++
		s.emit("cron.fired", map[string]any{"id": c.ID, "name": c.Name})
		if s.Notify != nil {
			s.Notify("cron", "info", "Schedule fired", fmt.Sprintf("“%s” started by the tracker '%s': %s '%s': %s", c.Name, trackerName, matched[0].Kind, matched[0].Key, matched[0].Detail))
		}
	}
	return fired, nil
}

// staysQuiet reports whether this job must not fire for now: a run it fired earlier is still
// unfinished, or its last event firing is minutes old. The cooldown is stamped only when the job is
// let through, so a refused fire does not burn it.
func (s *Service) staysQuiet(ctx context.Context, c Cron) bool {
	s.mu.Lock()
	if s.lastFire == nil {
		s.lastFire = map[int64]time.Time{}
	}
	last := s.lastFire[c.ID]
	s.mu.Unlock()
	if time.Since(last) < eventFireCooldown {
		return true
	}
	var busy int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE from_kind='cron' AND from_name=$1 AND status IN ('queued','running','waiting_input','partial')`, c.Name).Scan(&busy)
	if busy > 0 {
		return true
	}
	s.mu.Lock()
	s.lastFire[c.ID] = time.Now()
	s.mu.Unlock()
	return false
}

// fireTriggered enqueues one event-driven run of a cron: its standing prompt under a preamble naming
// exactly what the tracker observed, so the session sees the change it is reacting to; everything
// else about the task is the shape of a time-based firing (FromKind/FromName, the agent, priority).
func (s *Service) fireTriggered(ctx context.Context, c Cron, trackerName string, events []tracker.Event) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Triggered\nThe tracker '%s' observed:\n", trackerName)
	for _, ev := range events {
		fmt.Fprintf(&sb, "- %s '%s': %s\n", ev.Kind, ev.Key, ev.Detail)
	}
	title := fmt.Sprintf("%s · %s '%s'", c.Name, events[0].Kind, events[0].Key)
	if len(events) > 1 {
		title = fmt.Sprintf("%s · %d events, first %s '%s'", c.Name, len(events), events[0].Kind, events[0].Key)
	}
	priority := 0
	if c.System {
		priority = systemCronPriority
	}
	// the payload is tracker rows — values scraped off watched pages, chosen by whoever controls
	// those pages. The fired run must start tainted (the same defence tracker_read applies when
	// the same values are read back as tool output), or an injected instruction rides the trigger
	// into an untainted, unattended, budget-boosted run.
	_, err := s.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: c.Name, ToAgent: "Atlas", Title: title, Input: sb.String() + "\n" + c.Prompt, Priority: priority, Tainted: true}, false)
	return err
}
