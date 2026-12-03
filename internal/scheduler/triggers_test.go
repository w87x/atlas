package scheduler

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tracker"
)

// eventMatches is the whole feature in one pure rule: the tracker by name (case-insensitive), the
// kind, the keyed row, the changed column, the substring in the new value — and every empty filter
// lets everything through, while a typo in a column or a kind simply never fires.
func TestEventMatches(t *testing.T) {
	changed := tracker.Event{Kind: "changed", Key: "Breaking Bad", Detail: "status: upcoming → aired",
		Data: map[string]any{"status": map[string]any{"from": "upcoming", "to": "aired"}, "price": map[string]any{"from": float64(8), "to": float64(14)}}}
	added := tracker.Event{Kind: "added", Key: "FEVM X", Data: map[string]any{"model": "RTX 5090", "price": float64(499)}}
	alert := tracker.Event{Kind: "alert", Key: "nvr1", Detail: "nvr: ms 14 > 10 (was 8)", Data: map[string]any{"value": float64(14), "target": float64(10)}}
	gone := tracker.Event{Kind: "missing", Key: "x"} // empty data, as the tracker writes it
	cases := []struct {
		name    string
		trigger *Trigger
		tracker string
		ev      tracker.Event
		want    bool
	}{
		{"no trigger never matches", nil, "TV shows", changed, false},
		{"another tracker", &Trigger{Tracker: "movies"}, "TV shows", changed, false},
		{"tracker name is case-insensitive", &Trigger{Tracker: "TV Shows"}, "tv shows", changed, true},
		{"a bare trigger matches any event of the tracker", &Trigger{Tracker: "tv"}, "TV", added, true},
		{"kind filter", &Trigger{Tracker: "tv", Kinds: []string{"added"}}, "tv", changed, false},
		{"kind filter is case-insensitive", &Trigger{Tracker: "tv", Kinds: []string{"Changed"}}, "tv", changed, true},
		{"several kinds", &Trigger{Tracker: "tv", Kinds: []string{"added", "missing"}}, "tv", gone, true},
		{"wrong row", &Trigger{Tracker: "tv", Key: "other"}, "tv", changed, false},
		{"the keyed row", &Trigger{Tracker: "tv", Key: "Breaking Bad"}, "tv", changed, true},
		{"wrong column", &Trigger{Tracker: "tv", Column: "seaons"}, "tv", changed, false},
		{"column on a change", &Trigger{Tracker: "tv", Column: "status"}, "tv", changed, true},
		{"column on an added row's full columns", &Trigger{Tracker: "tv", Column: "model"}, "tv", added, true},
		{"an alert's data keys are value/target", &Trigger{Tracker: "tv", Column: "value"}, "tv", alert, true},
		{"contains reads the to value", &Trigger{Tracker: "tv", Contains: "14"}, "tv", changed, true},
		{"contains reads an added row's plain value", &Trigger{Tracker: "tv", Contains: "rtx"}, "tv", added, true},
		{"contains is case-insensitive", &Trigger{Tracker: "tv", Contains: "RTX"}, "tv", added, true},
		{"contains can miss every column", &Trigger{Tracker: "tv", Contains: "rtz"}, "tv", added, false},
		{"contains pinned to the changed column", &Trigger{Tracker: "tv", Column: "status", Contains: "aired"}, "tv", changed, true},
		{"contains pinned to a column whose value lacks it", &Trigger{Tracker: "tv", Column: "status", Contains: "rtx"}, "tv", added, false},
		{"nothing to find in an event with empty data", &Trigger{Tracker: "tv", Contains: "x"}, "tv", gone, false},
		{"column on an event with empty data", &Trigger{Tracker: "tv", Column: "status"}, "tv", gone, false},
		{"contains reads an alert's value", &Trigger{Tracker: "tv", Contains: "14"}, "tv", alert, true},
	}
	for _, tc := range cases {
		if got := eventMatches(tc.trigger, tc.tracker, tc.ev); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func mustCrons(t *testing.T, s *Service) []Cron {
	t.Helper()
	cs, err := s.Crons(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// Saving: a job needs expression or trigger; a trigger that could never fire anything (no tracker, a
// kind outside the tracker's vocabulary) is refused; a good one is trimmed and standardized, and it
// survives the round trip through the table and later edits.
func TestTriggerPersistenceAndValidation(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if _, err := s.SaveCron(ctx, Cron{Name: "nothing", Prompt: "p"}); err == nil || !strings.Contains(err.Error(), "expression") {
		t.Fatalf("a job with neither expression nor trigger must be refused: %v", err)
	}
	if err := normalizeTrigger(&Trigger{}); err == nil || !strings.Contains(err.Error(), "tracker") {
		t.Fatalf("a trigger without a tracker name must be refused: %v", err)
	}
	if err := normalizeTrigger(&Trigger{Tracker: "tv", Kinds: []string{"aired"}}); err == nil || !strings.Contains(err.Error(), "unknown event kind") {
		t.Fatalf("a kind outside the tracker's vocabulary must be refused: %v", err)
	}
	good := &Trigger{Tracker: " tv shows ", Kinds: []string{" Added", "", "added", "ALERT"}}
	if err := normalizeTrigger(good); err != nil {
		t.Fatal(err)
	}
	want := &Trigger{Tracker: "tv shows", Kinds: []string{"added", "alert"}}
	if !reflect.DeepEqual(good, want) {
		t.Fatalf("trims, lowercases and dedupes: got %+v, want %+v", good, want)
	}
	id, err := s.SaveCron(ctx, Cron{Name: "dub hunt", Prompt: "hunt the RU dub. Reply NO_REPLY when there is none.", Enabled: true,
		Trigger: &Trigger{Tracker: "TV shows", Kinds: []string{"changed"}, Column: "status", Contains: "aired"}})
	if err != nil {
		t.Fatal(err)
	}
	var c Cron
	for _, x := range mustCrons(t, s) {
		if x.ID == id {
			c = x
		}
	}
	if !reflect.DeepEqual(c.Trigger, &Trigger{Tracker: "TV shows", Kinds: []string{"changed"}, Column: "status", Contains: "aired"}) {
		t.Fatalf("the trigger must round-trip through the table: %+v", c.Trigger)
	}
	if c.NextRun != nil {
		t.Fatalf("a trigger-only job has no schedule to compute a next run for: %+v", c)
	}
	prompt := "hunt the RU dub for the show that aired. Reply NO_REPLY when there is none."
	if _, err := s.UpdateCron(ctx, id, CronPatch{Prompt: &prompt}); err != nil {
		t.Fatal(err)
	}
	for _, x := range mustCrons(t, s) {
		if x.ID == id && (x.Prompt != prompt || x.Trigger == nil || x.Trigger.Contains != "aired") {
			t.Fatalf("an edit must keep the trigger: %+v", x)
		}
	}
	if _, err := s.UpdateCron(ctx, id, CronPatch{Trigger: &Trigger{Tracker: "TV shows", Kinds: []string{"added"}}}); err != nil {
		t.Fatal(err)
	}
	for _, x := range mustCrons(t, s) {
		if x.ID == id && !reflect.DeepEqual(x.Trigger, &Trigger{Tracker: "TV shows", Kinds: []string{"added"}}) {
			t.Fatalf("an UpdateCron with a trigger patch replaces it: %+v", x.Trigger)
		}
	}
	plain, err := s.SaveCron(ctx, Cron{Name: "plain", Expr: "@daily", Prompt: "p", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range mustCrons(t, s) {
		if x.ID == plain && x.Trigger != nil {
			t.Fatalf("a cron without a trigger must load a nil one: %+v", x)
		}
	}
}

// FireEvents: matching crons fire once with the matched events spelled out in a preamble (and only
// their own matches, not the batch), a cron may be both timed and event-driven, and nothing fires for
// the wrong tracker or a disabled job. One call is one batch: fired again, quiet.
func TestFireEventsFiresMatchingCrons(t *testing.T) {
	s, rc := setup(t)
	ctx := context.Background()
	var told []string
	s.Notify = func(kind, level, title, text string) { told = append(told, title+" · "+text) }
	prompt := "Hunt the RU dub for the show that just aired. Reply NO_REPLY when there is none yet."
	dub, err := s.SaveCron(ctx, Cron{Name: "dub hunt", Prompt: prompt, Enabled: true,
		Trigger: &Trigger{Tracker: "TV shows", Kinds: []string{"changed"}, Column: "status", Contains: "aired"}})
	if err != nil {
		t.Fatal(err)
	}
	restock, err := s.SaveCron(ctx, Cron{Name: "restock", Expr: "@daily", Prompt: "Tell me what changed on the tracker. Reply NO_REPLY when the user need not know.", Enabled: true, Trigger: &Trigger{Tracker: "TV shows"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCron(ctx, Cron{Name: "wrong tracker", Expr: "@daily", Prompt: "should never fire", Enabled: true, Trigger: &Trigger{Tracker: "Movies"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveCron(ctx, Cron{Name: "switched off", Expr: "@daily", Prompt: "should never fire", Trigger: &Trigger{Tracker: "TV shows"}}); err != nil {
		t.Fatal(err)
	}
	events := []tracker.Event{
		{Kind: "added", Key: "Foo", Detail: "added", Data: map[string]any{"status": "upcoming"}},
		{Kind: "changed", Key: "Breaking Bad", Detail: "status: upcoming → aired", Data: map[string]any{"status": map[string]any{"from": "upcoming", "to": "aired"}}},
		{Kind: "alert", Key: "nvr1", Detail: "nvr: ms 14 > 10 (was 8)", Data: map[string]any{"value": float64(14), "target": float64(10)}},
	}
	n, err := s.FireEvents(ctx, "TV shows", events)
	if err != nil || n != 2 {
		t.Fatalf("want the dub hunt (changed) and restock (any) crons to fire: n=%d err=%v", n, err)
	}
	ts := cronTasks(t, s)
	if len(ts) != 2 {
		t.Fatalf("exactly two tasks, none for the wrong tracker or the disabled job: %+v", ts)
	}
	byName := map[string]tasks.Task{}
	for _, x := range ts {
		byName[x.FromName] = x
	}
	dubTask, restockTask := byName["dub hunt"], byName["restock"]
	if dubTask.ID == 0 || restockTask.ID == 0 {
		t.Fatalf("want tasks for dub hunt and restock: %+v", ts)
	}
	if dubTask.Title != "dub hunt · changed 'Breaking Bad'" || dubTask.ToAgent != "Atlas" || dubTask.Status != tasks.Queued || dubTask.Priority != 0 {
		t.Fatalf("wrong fired-task shape: %+v", dubTask)
	}
	// event payloads are web-derived: the fired run must start tainted, or an injected instruction
	// rides the trigger into an untainted, unattended, budget-boosted run
	if !dubTask.Tainted || !restockTask.Tainted {
		t.Fatalf("trigger-fired tasks must be born tainted: %+v %+v", dubTask, restockTask)
	}
	if !strings.HasPrefix(dubTask.Input, "## Triggered\nThe tracker 'TV shows' observed:\n- changed 'Breaking Bad': status: upcoming → aired\n") {
		t.Fatalf("the preamble must list exactly the matched events: %q", dubTask.Input)
	}
	if strings.Contains(dubTask.Input, "Foo") || strings.Contains(dubTask.Input, "nvr1") || !strings.HasSuffix(dubTask.Input, prompt) {
		t.Fatalf("the standing prompt follows under its own matches only: %q", dubTask.Input)
	}
	if !strings.Contains(restockTask.Input, "- added 'Foo': added") || !strings.Contains(restockTask.Input, "- changed 'Breaking Bad'") || !strings.Contains(restockTask.Input, "- alert 'nvr1'") {
		t.Fatalf("an any-event trigger lists the whole batch: %q", restockTask.Input)
	}
	if restockTask.Title != "restock · 3 events, first added 'Foo'" {
		t.Fatalf("a multi-event fire says so in the title: %q", restockTask.Title)
	}
	// LastRun is stamped the way a scheduled firing stamps it; next_run remains the timer's alone
	for _, c := range mustCrons(t, s) {
		switch c.ID {
		case dub:
			if c.LastRun == nil || c.NextRun != nil {
				t.Fatalf("an event firing stamps last_run; a trigger-only job keeps next_run empty: %+v", c)
			}
		case restock:
			if c.LastRun == nil || c.NextRun == nil {
				t.Fatalf("a both-modes job keeps its schedule next to the event firing: %+v", c)
			}
		}
	}
	if !rc.has("cron.fired:dub hunt") || !rc.has("cron.fired:restock") {
		t.Fatalf("each firing is announced like a scheduled one: %v", rc.ev)
	}
	joined := strings.Join(told, "\n")
	if !strings.Contains(joined, "Schedule fired · “dub hunt” started by the tracker 'TV shows'") {
		t.Fatalf("the notification must carry the trigger context: %v", told)
	}
	s.tick(ctx) // an event-driven job has no schedule: a tick must not fire or plan one for it
	if got := len(cronTasks(t, s)); got != 2 {
		t.Fatalf("the tick must not add or schedule anything: %d", got)
	}
	for _, c := range mustCrons(t, s) {
		if c.ID == dub && c.NextRun != nil {
			t.Fatalf("a trigger-only job must not gain a next_run from ticks: %+v", c)
		}
	}
	if n, _ := s.FireEvents(ctx, "TV shows", events); n != 0 {
		t.Fatalf("the same burst twice fires once, not twice: %d", n)
	}
	if n, _ := s.FireEvents(ctx, "Books", events); n != 0 {
		t.Fatalf("a tracker no cron names never fires one: %d", n)
	}
}

// Debounce: a cron does not fire while a run it fired earlier is unfinished, nor twice within the
// cooldown — the two guards proven apart — and FireEvents is nil-safe without a DB.
func TestFireEventsDebounceAndNilSafety(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if _, err := s.SaveCron(ctx, Cron{Name: "dub hunt", Prompt: "hunt", Enabled: true, Trigger: &Trigger{Tracker: "tv shows"}}); err != nil {
		t.Fatal(err)
	}
	clear := func() {
		s.mu.Lock()
		s.lastFire = map[int64]time.Time{}
		s.mu.Unlock()
	}
	fire := func() int {
		n, _ := s.FireEvents(ctx, "TV Shows", []tracker.Event{{Kind: "added", Key: "Foo", Detail: "added"}})
		return n
	}
	if n := fire(); n != 1 {
		t.Fatalf("the first fire lands: %d", n)
	}
	first := cronTasks(t, s)[0] // tasks.List is newest-first
	if n := fire(); n != 0 {
		t.Fatalf("fired again at once, the burst must not fire twice: %d", n)
	}
	if err := s.Tasks.Finish(ctx, first.ID, tasks.Done, "ok", "", "", false); err != nil {
		t.Fatal(err)
	}
	if n := fire(); n != 0 {
		t.Fatalf("the run is finished but the cooldown is fresh — still quiet: %d", n)
	}
	clear()
	if n := fire(); n != 1 {
		t.Fatalf("with the run finished and the cooldown spent, the next event fires: %d", n)
	}
	clear()
	if n := fire(); n != 0 {
		t.Fatalf("queued again — the unfinished-run guard alone holds: %d", n)
	}
	if got := len(cronTasks(t, s)); got != 2 {
		t.Fatalf("want exactly the two fired tasks across the whole dance: %d", got)
	}
	var dead *Service
	if n, err := dead.FireEvents(ctx, "TV shows", []tracker.Event{{Kind: "added"}}); n != 0 || err != nil {
		t.Fatalf("a nil service fires nothing: %d %v", n, err)
	}
	if n, err := (&Service{}).FireEvents(ctx, "TV shows", []tracker.Event{{Kind: "added"}}); n != 0 || err != nil {
		t.Fatalf("a service without a DB fires nothing: %d %v", n, err)
	}
	if n, _ := s.FireEvents(ctx, "TV shows", nil); n != 0 {
		t.Fatal("an empty batch fires nothing")
	}
}

// The hygiene review must not merge event-driven jobs into standing-prompt ones — what fires them
// cannot survive the merge — and undoing a rewrite must not strip a job of its trigger; the plain
// cluster beside them still merges, so the machinery itself is seen running.
func TestReviewJobsLeavesTriggerJobsAloneAndUndoKeepsTheTrigger(t *testing.T) {
	s, fake := setupJobs(t)
	ctx := context.Background()
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		return testutil.Reply{Content: `{"same":true,"prompt":"Check Avito prices for the FEVM U (under 800000) and V (under 900000); reply NO_REPLY when neither is.","expr":"@daily","why":"the same check"}`}
	}
	trig1, err := s.SaveCron(ctx, Cron{Name: "avito t", Expr: "@daily", Prompt: "Check Avito price for the FEVM T box and tell me if it is under 700000. Reply NO_REPLY if nothing.", Enabled: true, Trigger: &Trigger{Tracker: "board"}})
	if err != nil {
		t.Fatal(err)
	}
	mkCron(t, s, "avito u", "Check Avito price for the FEVM U box and tell me if it is under 800000. Reply NO_REPLY if nothing.")
	mkCron(t, s, "avito v", "Check Avito price for the FEVM V box and tell me if it is under 900000. Reply NO_REPLY if nothing.")
	if _, err := s.SaveCron(ctx, Cron{Name: "avito w", Expr: "@daily", Prompt: "Check Avito price for the FEVM W box and tell me if it is under 950000. Reply NO_REPLY if nothing.", Enabled: true, Trigger: &Trigger{Tracker: "board", Kinds: []string{"changed"}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReviewJobs(ctx); err != nil || n != 1 {
		t.Fatalf("only the plain cluster merges, never the trigger jobs: n=%d err=%v", n, err)
	}
	ps, _ := s.JobProposals(ctx, "pending")
	for _, p := range ps {
		for _, id := range p.CronIDs {
			if id == trig1 {
				t.Fatalf("a trigger job must not be merged away: %+v", p)
			}
		}
	}
	// a rewrite applies to a trigger job like any other, and undoing it restores the prompt without
	// stripping the trigger (cron_history predates triggers)
	newPrompt := "Check Avito price for the FEVM T box (under 700000); reply NO_REPLY when it is not."
	pid, err := s.addJobProposal(ctx, "rewrite", []int64{trig1}, "Rewrite avito t", newPrompt, "", "same check, tighter words", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyJobProposal(ctx, pid, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range mustCrons(t, s) {
		if c.ID == trig1 && (c.Prompt != newPrompt || c.Trigger == nil || c.Trigger.Tracker != "board") {
			t.Fatalf("applying a rewrite keeps the trigger: %+v", c)
		}
	}
	if err := s.UndoJobProposal(ctx, pid); err != nil {
		t.Fatal(err)
	}
	for _, c := range mustCrons(t, s) {
		if c.ID == trig1 && (c.Prompt == newPrompt || c.Trigger == nil || c.Trigger.Tracker != "board") {
			t.Fatalf("undo restores the prompt and still keeps the trigger: %+v", c)
		}
	}
}
