package scheduler

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// setupJobs wires the scheduler against a fresh database with a scriptable fake model, the way the app
// wires it (DB + settings + the task queue + the router).
func setupJobs(t *testing.T) (*Service, *testutil.FakeLLM) {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	s := &Service{DB: d.Pool, Settings: st, Tasks: tasks.NewStore(d.Pool), LLM: r, Emit: func(string, any) {}}
	if err := st.Set(context.Background(), settings.KeyAutonomy, settings.Autonomy{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return s, fake
}

func mkCron(t *testing.T, s *Service, name, prompt string) int64 {
	t.Helper()
	id, err := s.SaveCron(context.Background(), Cron{Name: name, Agent: "Atlas", Expr: "@daily", Prompt: prompt, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mkRun(t *testing.T, s *Service, from, status, result string) int64 {
	t.Helper()
	ctx := context.Background()
	x, err := s.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: from, ToAgent: "Atlas", Title: from, Input: "x"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tasks.Finish(ctx, x.ID, status, result, "", "", false); err != nil {
		t.Fatal(err)
	}
	return x.ID
}

// jobsDistance needs no model: identical prompts are 0, disjoint ones 1, and the same check over two
// items stays far closer than the merge threshold while an unrelated job does not.
func TestJobsDistance(t *testing.T) {
	avitoX := "Check Avito price for the FEVM X box and tell me if it is under 700000. Reply NO_REPLY if nothing."
	avitoY := "Check Avito price for the FEVM Y box and tell me if it is under 800000. Reply NO_REPLY if nothing."
	film := "Watch rutracker for the Haunted Hotel torrent and download it when it appears."
	if d := jobsDistance(avitoX, avitoX); d != 0 {
		t.Fatalf("identical prompts must be distance 0, got %v", d)
	}
	if d := jobsDistance(avitoX, film); d <= 0.5 {
		t.Fatalf("unrelated prompts cannot pass the threshold, got %v", d)
	}
	if d := jobsDistance(avitoX, avitoY); d > 0.5 {
		t.Fatalf("the same check over two items must cluster (<= 0.5), got %v", d)
	}
	if d := jobsDistance("", avitoX); d != 1 {
		t.Fatalf("an empty prompt has nothing in common, got %v", d)
	}
}

// The union-find clustering groups near-duplicates transitively — a chain of pairwise-similar jobs is one
// cluster, unlike jobs stays out, and a lone job never comes back as a cluster of one.
func TestClusterJobsNearDuplicates(t *testing.T) {
	jobs := []jobRow{
		{ID: 1, Name: "avito x", Expr: "@daily", Prompt: "Check Avito price for the FEVM X box and tell me if it is under 700000. Reply NO_REPLY if nothing."},
		{ID: 2, Name: "avito y", Expr: "@daily", Prompt: "Check Avito price for the FEVM Y box and tell me if it is under 800000. Reply NO_REPLY if nothing."},
		{ID: 3, Name: "avito z", Expr: "@daily", Prompt: "Check Avito price for the FEVM Z box and tell me if it is under 900000. Reply NO_REPLY if nothing."},
		{ID: 4, Name: "film", Expr: "@daily", Prompt: "Watch rutracker for the Haunted Hotel torrent and download it when it appears."},
	}
	cs := clusterJobs(jobs, 0.5)
	if len(cs) != 1 {
		t.Fatalf("the three near-duplicates are one cluster, got %d: %+v", len(cs), cs)
	}
	if len(cs[0]) != 3 || cs[0][0].ID != 1 || cs[0][1].ID != 2 || cs[0][2].ID != 3 {
		t.Fatalf("wrong cluster contents or order: %+v", cs[0])
	}
	if cs := clusterJobs(jobs[3:], 0.5); len(cs) != 0 {
		t.Fatalf("a single job is not a cluster, got %+v", cs)
	}
	// a chain joins through its middle even when the ends differ the most
	chain := []jobRow{
		{ID: 10, Prompt: "check the morning mail for the boss and reply NO_REPLY if nothing"},
		{ID: 11, Prompt: "check the evening mail for the boss and reply NO_REPLY if nothing"},
		{ID: 12, Prompt: "check the evening mail for the partner and reply NO_REPLY if nothing"},
	}
	if cs := clusterJobs(chain, 0.5); len(cs) != 1 || len(cs[0]) != 3 {
		t.Fatalf("a transitive chain must fuse into one cluster: %+v", cs)
	}
}

// keepsNumbers: every figure of every original must survive the rewrite — the guard refuses a merge that
// drops or changes a threshold, ignores the separators while comparing, and skips 1–2 digit numbers (too
// many false matches on dates and short counts to police).
func TestKeepsNumbers(t *testing.T) {
	orig := []string{"Tell me if it is under 700000 RUB.", "Warn me when fewer than 150 items are left."}
	if !keepsNumbers(orig, "Under 700000 say so; 150 items or fewer deserves a warning.") {
		t.Fatal("all numbers kept must pass")
	}
	if keepsNumbers(orig, "Under 800000 say so; 150 items or fewer deserves a warning.") {
		t.Fatal("a changed threshold must be refused")
	}
	if !keepsNumbers(orig, "Under 7 0 000 0 RUB say so. Fewer than 150 items deserves a warning.") {
		t.Fatal("scattered digits that still form the original figure are kept")
	}
	if keepsNumbers(orig, "Under 700000 say so. Fewer than 15 items deserves a warning.") {
		t.Fatal("a dropped three-digit threshold must be refused")
	}
	if !keepsNumbers([]string{"small numbers like 25 stay"}, "25 became 24") {
		t.Fatal("singles and pairs change freely — the guard polices three digits and up")
	}
}

// The full review pass under the safe default: near-duplicates become one merge proposal (the model sees
// only the cluster, distance needs no model), a job that keeps failing becomes a rewrite proposal — both
// wait for the user, nothing is applied. A merged prompt that loses a threshold is refused outright.
func TestReviewJobsMergesAndRewritesSafeDefaultWaits(t *testing.T) {
	s, fake := setupJobs(t)
	ctx := context.Background()
	var told []string
	s.Notify = func(kind, level, title, text string) { told = append(told, title+" "+text) }
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		sys, _ := ms[0].(map[string]any)["content"].(string)
		switch {
		case strings.Contains(sys, "ONE kind of check"):
			return testutil.Reply{Content: `{"same":true,"prompt":"Check Avito prices for X (under 700000), Y (under 800000) and Z (under 900000); reply NO_REPLY when none is under its limit.","expr":"@hourly","why":"the same check over three items"}`}
		case strings.Contains(sys, "review one scheduled job"):
			return testutil.Reply{Content: `{"revise":true,"prompt":"Check the Haunted Hotel torrent on the mobile site; reply NO_REPLY when nothing new.","why":"the desktop site blocked three runs"}`}
		}
		return testutil.Reply{Content: `{"same":false}`}
	}
	a := mkCron(t, s, "avito x", "Check Avito price for the FEVM X box and tell me if it is under 700000. Reply NO_REPLY if nothing.")
	b := mkCron(t, s, "avito y", "Check Avito price for the FEVM Y box and tell me if it is under 800000. Reply NO_REPLY if nothing.")
	c := mkCron(t, s, "avito z", "Check Avito price for the FEVM Z box and tell me if it is under 900000. Reply NO_REPLY if nothing.")
	mkCron(t, s, "film", "Watch rutracker for the Haunted Hotel torrent and download it when it appears.")
	for range 3 {
		mkRun(t, s, "film", tasks.Failed, "blocked by the desktop site")
	}
	n, err := s.ReviewJobs(ctx)
	if err != nil || n != 2 {
		t.Fatalf("want one merge and one rewrite proposal: n=%d err=%v", n, err)
	}
	ps, err := s.JobProposals(ctx, "pending")
	if err != nil || len(ps) != 2 {
		t.Fatalf("safe (the default): both wait for the user: %+v (%v)", ps, err)
	}
	var merge *JobProposal
	for i := range ps {
		if ps[i].Kind == "merge" {
			merge = &ps[i]
		}
	}
	if merge == nil || len(merge.CronIDs) != 3 || merge.CronIDs[0] != a || merge.CronIDs[1] != b || merge.CronIDs[2] != c {
		t.Fatalf("the three similar jobs are one proposal: %+v", merge)
	}
	if merge.NewExpr != "@hourly" || !strings.Contains(merge.NewPrompt, "Y (under 800000)") || !strings.Contains(merge.OldPrompt, "FEVM") {
		t.Fatalf("missing merged prompt, expr or old prompt: %+v", merge)
	}
	if len(merge.Names) != 3 {
		t.Fatalf("the cluster evidence must name all three jobs: %v", merge.Names)
	}
	for _, p := range ps {
		if p.Auto {
			t.Fatalf("the safe dial applies nothing by itself: %+v", p)
		}
	}
	// nothing changed yet: the jobs still run as they were
	cs, _ := s.Crons(ctx)
	for _, x := range cs {
		if (x.ID == a || x.ID == b || x.ID == c) && !strings.Contains(x.Prompt, "FEVM") {
			t.Fatalf("a pending proposal must not change the job: %+v", x)
		}
	}
	if len(told) < 2 {
		t.Fatalf("each waiting proposal is announced once: %v", told)
	}

	// armed: the review proposes again and applies by itself (dismissed long enough to unblock)
	_ = s.Settings.Set(ctx, settings.KeyAutonomy, settings.Autonomy{Enabled: true, JobsMode: "armed"})
	_, _ = s.DB.Exec(ctx, `UPDATE job_proposals SET status='dismissed', decided_at=now()-interval '30 days' WHERE status='pending'`)
	told = told[:0]
	if n, _ := s.ReviewJobs(ctx); n < 1 {
		t.Fatal("armed: the review proposes again")
	}
	cs, _ = s.Crons(ctx)
	for _, x := range cs {
		if x.ID == c && (x.Enabled || x.FinishedAt == nil) {
			t.Fatalf("armed applies the merge: the absorbed jobs are finished: %+v", x)
		}
		if x.ID == a && !strings.Contains(x.Prompt, "X (under 700000)") {
			t.Fatalf("armed applies the merge: the keeper runs the merged prompt: %q", x.Prompt)
		}
		if strings.Contains(x.Name, "film") && !strings.Contains(x.Prompt, "mobile site") {
			t.Fatalf("armed applies the rewrite by itself: %q", x.Prompt)
		}
	}
	var applied int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM job_proposals WHERE status='applied' AND auto`).Scan(&applied)
	if applied < 2 {
		t.Fatalf("applied proposals are marked as automatic: %d", applied)
	}
}

// A merge is refused wholesale when the merged prompt loses or changes a figure the original jobs carried,
// whatever the model said it did.
func TestReviewJobsRefusesAMergeThatLosesNumbers(t *testing.T) {
	s, fake := setupJobs(t)
	ctx := context.Background()
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		return testutil.Reply{Content: `{"same":true,"prompt":"Check Avito prices for X, Y and Z; reply NO_REPLY when everything is fine.","expr":"@daily","why":"same check"}'`}
	}
	mkCron(t, s, "avito x", "Check Avito price for the FEVM X box and tell me if it is under 700000. Reply NO_REPLY if nothing.")
	mkCron(t, s, "avito y", "Check Avito price for the FEVM Y box and tell me if it is under 800000. Reply NO_REPLY if nothing.")
	if n, err := s.ReviewJobs(ctx); err != nil || n != 0 {
		t.Fatalf("a merge that drops both thresholds must be refused: n=%d err=%v", n, err)
	}
	if ps, _ := s.JobProposals(ctx, "pending"); len(ps) != 0 {
		t.Fatalf("no proposal may be filed: %+v", ps)
	}
}

// Applying a merge keeps the first job with the merged prompt and finishes the others; undo puts every job
// back exactly as it was, switched on again. Errors: applying twice, undoing a pending proposal, touching
// one that does not exist.
func TestApplyAndUndoJobProposalRoundTrip(t *testing.T) {
	s, _ := setupJobs(t)
	ctx := context.Background()
	a := mkCron(t, s, "morning mail", "Check the morning mail. Reply NO_REPLY if nothing.")
	b := mkCron(t, s, "evening mail", "Check the evening mail. Reply NO_REPLY if nothing.")
	id, err := s.addJobProposal(ctx, "merge", []int64{a, b}, "Merge morning mail, evening mail",
		"Check the morning and evening mail. Reply NO_REPLY if nothing.", "@hourly", "the same check twice a day", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyJobProposal(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	cs, _ := s.Crons(ctx)
	for _, x := range cs {
		switch x.ID {
		case a:
			if x.Prompt != "Check the morning and evening mail. Reply NO_REPLY if nothing." || x.Expr != "@hourly" || !x.Enabled || x.FinishedAt != nil {
				t.Fatalf("the keeper must run the merged prompt on the new schedule: %+v", x)
			}
		case b:
			if x.Enabled || x.FinishedAt == nil || x.FinishedNote != fmt.Sprintf("merged into #%d", a) {
				t.Fatalf("the absorbed job is switched off and kept with the reason: %+v", x)
			}
		}
	}
	var status string
	var hist []int64
	if err := s.DB.QueryRow(ctx, `SELECT status, undo_ids FROM job_proposals WHERE id=$1`, id).Scan(&status, &hist); err != nil || status != "applied" || len(hist) != 2 {
		t.Fatalf("the proposal is applied with the history rows to undo it: status=%s undo=%v (%v)", status, hist, err)
	}
	if err := s.ApplyJobProposal(ctx, id, false); err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Fatalf("applying twice must say already applied: %v", err)
	}
	if err := s.UndoJobProposal(ctx, id); err != nil {
		t.Fatal(err)
	}
	cs, _ = s.Crons(ctx)
	for _, x := range cs {
		if !x.Enabled || x.FinishedAt != nil {
			t.Fatalf("undo puts every job back, switched on: %+v", x)
		}
		switch x.ID {
		case a:
			if x.Prompt != "Check the morning mail. Reply NO_REPLY if nothing." || x.Expr != "@daily" {
				t.Fatalf("undo restores the keeper's own prompt: %+v", x)
			}
		case b:
			if x.Prompt != "Check the evening mail. Reply NO_REPLY if nothing." {
				t.Fatalf("undo revives the absorbed job with its own prompt: %+v", x)
			}
		}
	}
	_ = s.DB.QueryRow(ctx, `SELECT status FROM job_proposals WHERE id=$1`, id).Scan(&status)
	if status != "undone" {
		t.Fatalf("the proposal is marked undone, got %q", status)
	}
	if err := s.UndoJobProposal(ctx, id); err == nil {
		t.Fatal("undoing a proposal that is not applied must fail")
	}
	if err := s.ApplyJobProposal(ctx, 9999, false); err == nil || err.Error() != "no such proposal" {
		t.Fatalf("applying a missing proposal says no such proposal: %v", err)
	}
	id2, _ := s.addJobProposal(ctx, "rewrite", []int64{a}, "Rewrite morning mail", "p", "", "", "")
	if err := s.UndoJobProposal(ctx, id2); err == nil {
		t.Fatal("a pending proposal has nothing to undo")
	}
}

// The sweep turns finished runs of briefing schedules into linked briefings (reply = instruction) and
// never twice: silent runs post nothing, other schedules post nothing, the first sweep only sets the
// baseline so history does not flood the Briefings tab.
func TestSweepCronBriefingsLinksScheduleRuns(t *testing.T) {
	s, _ := setupJobs(t)
	ctx := context.Background()
	morning := mkCron(t, s, "Morning briefing", morningBriefingPrompt)
	mkCron(t, s, "Price check", "Check the price once a day. Reply NO_REPLY if nothing.")
	s.sweepCronBriefings(ctx) // baseline only
	var n int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM briefings`).Scan(&n)
	if n != 0 {
		t.Fatalf("the first sweep must only set the baseline, got %d briefings", n)
	}
	mkRun(t, s, "Morning briefing", tasks.Done, "Two feeds have new items; the NAS download finished; one task is due today.")
	mkRun(t, s, "Morning briefing", tasks.Done, "NO_REPLY")
	mkRun(t, s, "Price check", tasks.Done, "The price fell by 3 percent.")
	mkRun(t, s, "Morning briefing", tasks.Failed, "the model did not answer")
	s.sweepCronBriefings(ctx)
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM briefings`).Scan(&n)
	if n != 1 {
		t.Fatalf("only the real briefing run posts a briefing: got %d", n)
	}
	var agent, title, body string
	var imp int
	var kind string
	var parent int64
	if err := s.DB.QueryRow(ctx, `SELECT agent, title, body, importance, kind, parent_cron_id FROM briefings ORDER BY id DESC LIMIT 1`).
		Scan(&agent, &title, &body, &imp, &kind, &parent); err != nil {
		t.Fatal(err)
	}
	if agent != "Atlas" || title != "Morning briefing" || !strings.Contains(body, "the NAS download finished") || imp != 2 || kind != "briefing" || parent != morning {
		t.Fatalf("wrong briefing shape: agent=%q title=%q imp=%d kind=%q parent=%d body=%q", agent, title, imp, kind, parent, body)
	}
	s.sweepCronBriefings(ctx) // idempotent
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM briefings`).Scan(&n)
	if n != 1 {
		t.Fatalf("a run must never be briefed twice: %d", n)
	}
	mkRun(t, s, "Morning briefing", tasks.Done, "Tomorrow: nothing at all.")
	s.sweepCronBriefings(ctx)
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM briefings`).Scan(&n)
	if n != 2 {
		t.Fatalf("a later run posts its own briefing: %d", n)
	}
	// ── unread older briefings of the same schedule retire when a newer one files ──
	// A digest schedule reports a moving state: today's "E01+E02 released" replaces what
	// yesterday's still-unread "E01 released" had to say. The delivered one stays: only what
	// still nags is superseded.
	var old1, old2 int64
	_ = s.DB.QueryRow(ctx, `SELECT id FROM briefings WHERE body LIKE '%NAS download%'`).Scan(&old1)
	_ = s.DB.QueryRow(ctx, `SELECT id FROM briefings WHERE body LIKE '%nothing at all%'`).Scan(&old2)
	if old1 == 0 || old2 == 0 || old1 == old2 {
		t.Fatalf("bad test: briefings not found, %d and %d", old1, old2)
	}
	if old1 > old2 {
		t.Fatalf("bad test: ids out of order, %d then %d", old1, old2)
	}
	if err := s.DB.QueryRow(ctx, `SELECT status FROM briefings WHERE id=$1`, old1).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "superseded" {
		t.Fatalf("the older unread briefing must retire when a newer one files, got status %q", kind)
	}
	if err := s.DB.QueryRow(ctx, `SELECT COALESCE(superseded_by,0) FROM briefings WHERE id=$1`, old1).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if parent != old2 {
		t.Fatalf("the retired briefing must name what replaced it: %d, want %d", parent, old2)
	}
}
