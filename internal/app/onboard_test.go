package app

import (
	"context"
	"math"
	"strings"
	"testing"

	"atlas/internal/agent"
	"atlas/internal/hub"
	"atlas/internal/memory"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/tasksum"
	"atlas/internal/testutil"
)

// setupOnboarding wires the app far enough for the interview flow: tasks can be enqueued and
// finished, facts can be stored, notifications stay out of it (the app is never Ready in tests).
func setupOnboarding(t *testing.T) *App {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	ts := tasks.NewStore(d.Pool)
	mem := memory.New(d.Pool, r, st)
	a := &App{Hub: hub.New(), DB: d, Settings: st, LLM: r, Memory: mem, Sessions: agent.NewSessionStore(d.Pool), Tasks: ts, TaskSum: &tasksum.Store{DB: d.Pool}}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: ts, Memory: mem, Settings: st, TaskSum: a.TaskSum})
	return a
}

// interviewTasks lists the interview tasks in the queue table, most recent last.
func interviewTasks(t *testing.T, a *App) []tasks.Task {
	t.Helper()
	ts, err := a.Tasks.List(context.Background(), tasks.Filter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []tasks.Task
	for _, x := range ts {
		if x.FromName == interviewFrom {
			out = append(out, x)
		}
	}
	return out
}

// The post-setup interview is queued once: fresh setup gets exactly one task, a repeat trigger is
// refused both while one is in flight and once onboarding is marked done.
func TestPostSetupInterviewQueuedOnce(t *testing.T) {
	a := setupOnboarding(t)
	ctx := context.Background()

	a.MaybeQueuePostSetupInterview(ctx)
	if got := len(interviewTasks(t, a)); got != 1 {
		t.Fatalf("a fresh setup must queue one interview, got %d", got)
	}
	x := interviewTasks(t, a)[0]
	if x.FromKind != "user" || x.ToAgent != "Atlas" || x.Title != interviewTitle {
		t.Fatalf("wrong interview task shape: %+v", x)
	}
	for _, want := range []string{
		`question: "What tech is around you that I should know about`,
		`question: "When you want something to watch or listen to, how should I handle it?"`,
		`question: "When something needs you, how should I reach you?"`,
		`question: "Anything I should never do without asking first? Empty is fine."`,
		`question: "And what should I call myself? A short name I go by with you — 'Atlas' or an empty answer keeps the default."`,
		"In-app bell (Recommended)",
	} {
		if !strings.Contains(x.Input, want) {
			t.Fatalf("the interview input must carry the fixed question set; missing %q in:\n%s", want, x.Input)
		}
	}
	if strings.Contains(x.Input, "Telegram") {
		t.Fatalf("an unconfigured channel must not be offered in the reach options:\n%s", x.Input)
	}

	a.MaybeQueuePostSetupInterview(ctx) // one is queued already: no second interview
	if got := len(interviewTasks(t, a)); got != 1 {
		t.Fatalf("a queued interview must suppress another trigger, got %d", got)
	}

	// the queued one is answered (done) and marked onboarded: the trigger stays silent afterwards
	if err := a.Tasks.Finish(ctx, x.ID, tasks.Done, "thanks — noted", "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := a.Settings.Set(ctx, settings.KeyOnboarding, settings.Onboarding{Done: true}); err != nil {
		t.Fatal(err)
	}
	a.MaybeQueuePostSetupInterview(ctx)
	if got := len(interviewTasks(t, a)); got != 1 {
		t.Fatalf("onboarding done must suppress the interview forever, got %d", got)
	}
}

// The Teach button dispatches the same interview as a user-triggered task, refuses while one is
// underway, and works any time afterwards — done or not.
func TestTeachButtonDispatchPath(t *testing.T) {
	a := setupOnboarding(t)
	ctx := context.Background()

	first, err := a.QueueInterview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.FromKind != "user" || first.FromName != interviewFrom || first.ToAgent != "Atlas" {
		t.Fatalf("the teach button must dispatch the interview task, got %+v", first)
	}
	if _, err := a.QueueInterview(ctx); err == nil {
		t.Fatal("a second interview while one is underway must be refused")
	}
	if err := a.Tasks.Finish(ctx, first.ID, tasks.Done, "thanks — noted", "", "", false); err != nil {
		t.Fatal(err)
	}
	again, err := a.QueueInterview(ctx)
	if err != nil {
		t.Fatalf("the teach button must work again once the first interview finished: %v", err)
	}
	if got := len(interviewTasks(t, a)); got != 2 {
		t.Fatalf("re-teaching queues a fresh interview, got %d tasks", got)
	}
	if again.ID == first.ID {
		t.Fatal("re-teaching must not reuse the finished task")
	}
}

// The reach options follow the configuration: a paired Telegram bot is offered (and recommended)
// instead of the plain bell.
func TestInterviewReachOptionsFollowConfig(t *testing.T) {
	a := setupOnboarding(t)
	ctx := context.Background()
	if err := a.Settings.Set(ctx, settings.KeyTelegram, settings.Telegram{Enabled: true, Token: "x", GroupID: 7}); err != nil {
		t.Fatal(err)
	}
	x, err := a.QueueInterview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Telegram (Recommended)", "Telegram topic", "In-app bell —"} {
		if !strings.Contains(x.Input, want) {
			t.Fatalf("reach options must offer %q, got:\n%s", want, x.Input)
		}
	}
	if strings.Contains(x.Input, "In-app bell (Recommended)") {
		t.Fatalf("the bell must not be recommended when Telegram is configured:\n%s", x.Input)
	}
}

// What the interview asked and was answered becomes durable user-bank facts at the user's word —
// one per answer, the follow-up, and a short summary of the setup — and marks onboarding done.
func TestInterviewAnswersBecomeUserFacts(t *testing.T) {
	a := setupOnboarding(t)
	ctx := context.Background()
	x, err := a.QueueInterview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(q, ans string) {
		if _, err := a.DB.Exec(ctx, `INSERT INTO ask_history(run_id,task_id,agent,kind,question,answer,outcome,channel,topic,asked_at)
			VALUES(1,$1,'Atlas','clarify',$2,$3,'answered','task','',now())`, x.ID, q, ans); err != nil {
			t.Fatal(err)
		}
	}
	ask("1. What tech is around you…\n2. …\n(answer each, one per line)",
		"Tech: DS923+ with a couple of VMs\nMedia: Find, then get it on my go-ahead\nReach: In-app bell (Recommended)\nLimits: never touch the DSM Settings app\nName: X-99")
	ask("Which VM runs the indexers?", "the one called media")

	if err := a.Tasks.Finish(ctx, x.ID, tasks.Done, "Thank you — noted.", "", "", false); err != nil {
		t.Fatal(err)
	}
	out, err := a.Tasks.Get(ctx, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.taskDone(ctx, out)

	if ob := settings.Load(ctx, a.Settings, settings.KeyOnboarding, settings.Onboarding{}); !ob.Done {
		t.Fatal("a finished interview must mark onboarding done")
	}
	if pers := settings.Load(ctx, a.Settings, settings.KeyPersonality, settings.Personality{}); pers.Name != "X-99" {
		t.Fatalf("the chosen name must become the personality display name, got %+v", pers)
	}
	type fact struct {
		text       string
		source     string
		confidence float64
	}
	rows, err := a.DB.Query(ctx, `SELECT f.text, f.source, f.confidence FROM memory_facts f
		JOIN memory_banks b ON b.id=f.bank_id WHERE b.kind='user' AND b.name='user' AND f.valid_to IS NULL ORDER BY f.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var facts []fact
	for rows.Next() {
		var f fact
		if err := rows.Scan(&f.text, &f.source, &f.confidence); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, f)
	}
	wantExact := map[string]bool{
		"The tech around the user: DS923+ with a couple of VMs":                         true,
		"How the user wants watch-and-listen handled: Find, then get it on my go-ahead": true,
		"How to reach the user when something needs them: In-app bell":                  true,
		"Atlas must never, without asking first: never touch the DSM Settings app":      true,
		"From the interview — Which VM runs the indexers? — the one called media":       true,
	}
	var sawSummary bool
	for _, f := range facts {
		if !wantExact[f.text] && !strings.HasPrefix(f.text, "The user's setup at a glance: ") {
			t.Fatalf("unexpected fact stored from the interview: %+v", f)
		}
		if f.source != "user" || math.Abs(f.confidence-0.95) > 0.001 {
			t.Fatalf("interview facts are the user's own word at high confidence, got source=%q conf=%v for %q", f.source, f.confidence, f.text)
		}
		if strings.HasPrefix(f.text, "The user's setup at a glance: ") {
			sawSummary = true
			for _, want := range []string{"DS923+", "Find, then get it on my go-ahead", "In-app bell", "DSM Settings app", "media"} {
				if !strings.Contains(f.text, want) {
					t.Fatalf("the summary fact lost an answer: %q", f.text)
				}
			}
		}
		delete(wantExact, f.text)
	}
	if len(wantExact) != 0 {
		t.Fatalf("missing stored facts: %v", wantExact)
	}
	if !sawSummary {
		t.Fatal("the interview must also store a short summary fact about the setup")
	}
}
