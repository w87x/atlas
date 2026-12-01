package app

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/agent"
	"atlas/internal/hub"
	"atlas/internal/memory"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// setupBriefings wires the app far enough for the briefing reply flow: the engine can enqueue, the
// notification centre stays out of it (the app is never Ready in tests).
func setupBriefings(t *testing.T) *App {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	ts := tasks.NewStore(d.Pool)
	mem := memory.New(d.Pool, r, st)
	a := &App{Hub: hub.New(), DB: d, Settings: st, LLM: r, Memory: mem, Sessions: agent.NewSessionStore(d.Pool), Tasks: ts}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: ts, Memory: mem, Settings: st})
	return a
}

func onlyTask(t *testing.T, a *App, q string, args ...any) tasks.Task {
	t.Helper()
	rows, err := a.DB.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []tasks.Task
	for rows.Next() {
		var x tasks.Task
		if err := rows.Scan(&x.FromKind, &x.FromName, &x.ToAgent, &x.Title, &x.Input); err != nil {
			t.Fatal(err)
		}
		out = append(out, x)
	}
	if len(out) != 1 {
		t.Fatalf("want exactly one task, got %d", len(out))
	}
	return out[0]
}

// A reply to a briefing a schedule produced is an instruction: it dispatches a fresh user task whose
// input is the schedule's standing prompt plus the reply, in the same enqueue shape the auto-review
// loop uses. A bare send counts as "go".
func TestReplyToScheduleBriefingDispatchesRun(t *testing.T) {
	a := setupBriefings(t)
	ctx := context.Background()
	var cronID int64
	prompt := "Compile the morning briefing for the user. Write it as a briefing."
	if err := a.DB.QueryRow(ctx, `INSERT INTO crons(name,agent,expr,prompt,enabled,system) VALUES('Morning briefing','Atlas','0 9 * * *',$1,true,false) RETURNING id`,
		prompt).Scan(&cronID); err != nil {
		t.Fatal(err)
	}
	b, err := a.AddBriefing(ctx, "Atlas", "Morning briefing", "Two feeds have new items; one task is due today.", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(ctx, `UPDATE briefings SET parent_cron_id=$2 WHERE id=$1`, b.ID, cronID); err != nil {
		t.Fatal(err)
	}
	if got, err := a.GetBriefing(ctx, b.ID); err != nil || !got.Runnable || got.ParentCronID != cronID {
		t.Fatalf("a linked briefing must read as runnable: %+v (%v)", got, err)
	}
	got, err := a.ReplyBriefing(ctx, b.ID, "go")
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply != "go" || got.Status != "delivered" {
		t.Fatalf("the reply must still be recorded on the briefing: %+v", got)
	}
	x := onlyTask(t, a, `SELECT from_kind, from_name, to_agent, title, input FROM tasks`)
	if x.FromKind != "user" || x.FromName != "briefing" || x.ToAgent != "Atlas" || x.Title != "Morning briefing" {
		t.Fatalf("wrong dispatch shape: %+v", x)
	}
	if x.Input != prompt+"\n\nThe user replied to this schedule's briefing: go. Act accordingly." {
		t.Fatalf("the dispatch must run the parent prompt plus the reply: %q", x.Input)
	}
	// free text rides along the same way; an empty send is a plain "go"
	b2, _ := a.AddBriefing(ctx, "Atlas", "Morning briefing", "Tomorrow's items, queued below.", 2)
	_, _ = a.DB.Exec(ctx, `UPDATE briefings SET parent_cron_id=$2 WHERE id=$1`, b2.ID, cronID)
	if _, err := a.ReplyBriefing(ctx, b2.ID, ""); err != nil {
		t.Fatal(err)
	}
	rows, err := a.DB.Query(ctx, `SELECT from_kind, from_name, input FROM tasks`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var inputs []string
	for rows.Next() {
		var k, n, in string
		if rows.Scan(&k, &n, &in) == nil {
			inputs = append(inputs, k+"/"+n+"/"+in)
		}
	}
	if len(inputs) != 2 || !strings.Contains(inputs[1], "briefing: go. Act accordingly.") {
		t.Fatalf("an empty reply to a runnable briefing dispatches a go: %v", inputs)
	}
}

// Regression: a question briefing's reply keeps the old flow — recorded on the briefing, handed to the
// agent as a plain "Reply to …" task, never dispatched as a schedule run.
func TestReplyToQuestionBriefingStillAnswersDirectly(t *testing.T) {
	a := setupBriefings(t)
	ctx := context.Background()
	b, err := a.AddQuestion(ctx, "Memory", "Question — coffee or tea?", "Which does the user prefer?\n\nBased on: a chat from Tuesday said both.", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := a.GetBriefing(ctx, b.ID); got.Runnable {
		t.Fatal("a question briefing is never runnable")
	}
	got, err := a.ReplyBriefing(ctx, b.ID, "tea, please")
	if err != nil {
		t.Fatal(err)
	}
	if got.Reply != "tea, please" || got.Status != "delivered" || got.Runnable {
		t.Fatalf("the answer must be recorded like before: %+v", got)
	}
	x := onlyTask(t, a, `SELECT from_kind, from_name, to_agent, title, input FROM tasks`)
	if x.FromKind != "user" || x.FromName != "user" || x.ToAgent != "Atlas" {
		t.Fatalf("question replies keep the user-to-agent shape: %+v", x)
	}
	if x.Title != "Reply to “Question — coffee or tea?”" || x.Input != "The user replied to your briefing “Question — coffee or tea?” with:\ntea, please" {
		t.Fatalf("question replies keep exactly the old wording: %+v", x)
	}
}

// A plain briefing without a parent schedule also keeps the old generic hand-off.
func TestReplyToPlainBriefingStillGoesToTheAgent(t *testing.T) {
	a := setupBriefings(t)
	b, err := a.AddBriefing(context.Background(), "Memory", "Memory digest — 1 Jan", "You read two chapters.", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReplyBriefing(context.Background(), b.ID, "keep that up"); err != nil {
		t.Fatal(err)
	}
	x := onlyTask(t, a, `SELECT from_kind, from_name, to_agent, title, input FROM tasks`)
	if x.FromName != "user" || !strings.HasPrefix(x.Input, "The user replied to your briefing") {
		t.Fatalf("a plain briefing's reply is not dispatched as a schedule run: %+v", x)
	}
}

// A briefing with a subject replaces what its still-unread predecessor on the same subject had to
// say: a watch that alerts again, an alert that fires again — one nagging line, not a pile. An
// already-read briefing keeps its place in history, and briefings without a subject (digests,
// questions) never take part.
func TestBriefingSupersession(t *testing.T) {
	a := setupBriefings(t)
	ctx := context.Background()

	first, err := a.AddBriefing(ctx, "Atlas", "Page watch: price", "$649 → $589 (-$60)", 2, "watch:1")
	if err != nil {
		t.Fatal(err)
	}
	read, err := a.AddBriefing(ctx, "Atlas", "Tracker Price: drop", "price is now 589", 2, "tracker:2:drop")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetBriefingStatus(ctx, read.ID, "delivered"); err != nil { // the user got to this one
		t.Fatal(err)
	}
	other, err := a.AddBriefing(ctx, "Atlas", "Page watch: stock", "out → in stock", 2, "watch:7")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := a.AddBriefing(ctx, "Memory", "Memory digest — 1 Jan", "You read two chapters.", 2)
	if err != nil {
		t.Fatal(err)
	}

	// the same watch reports again: its unread briefing is superseded, pointing at the replacement
	again, err := a.AddBriefing(ctx, "Atlas", "Page watch: price", "$589 → $549 (-$40)", 2, "watch:1")
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != "new" || again.SupersededBy != 0 {
		t.Fatalf("the replacement is a fresh briefing: %+v", again)
	}
	got, err := a.GetBriefing(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "superseded" || got.SupersededBy != again.ID {
		t.Fatalf("the unread predecessor must point at its replacement: %+v", got)
	}

	// a read briefing of a subject that fires again keeps its place…
	if err := a.SetBriefingStatus(ctx, again.ID, "delivered"); err != nil {
		t.Fatal(err)
	}
	third, err := a.AddBriefing(ctx, "Atlas", "Tracker Price: drop", "price is now 549", 2, "tracker:2:drop")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := a.GetBriefing(ctx, read.ID); got.Status != "delivered" {
		t.Fatalf("read briefings are never superseded: %+v", got)
	}
	if got, _ := a.GetBriefing(ctx, third.ID); got.Status != "new" {
		t.Fatalf("the new firing is its own fresh briefing: %+v", got)
	}

	// …and subjects never bleed into each other, nor into subject-less briefings
	for _, id := range []int64{other.ID, plain.ID} {
		if got, _ := a.GetBriefing(ctx, id); got.Status != "new" {
			t.Fatalf("an unrelated briefing must stay untouched: %+v", got)
		}
	}
}
