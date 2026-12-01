package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// The plan gate (plangate.go): an unattended root run — a cron firing, a standing intent waking —
// shows its plan to the user as ONE ask before executing step one, and waits for approve / revise /
// decline. Everything the user is watching runs as before, and a run with no (or a thin) plan never
// asks. The ask is the ordinary ask machinery, so a gate nobody answers parks the task in
// waiting_input carrying the question, and a decline cancels the run before it starts.

// gateFake steers the fake model: the classifier always answers with the given plan JSON, every
// other call replies with the given text. It reports how many classify calls were made.
func gateFake(h *harness, planJSON, reply string) func() int {
	var mu sync.Mutex
	var n int
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		if isPlanCall(req) {
			mu.Lock()
			n++
			mu.Unlock()
			return testutil.Reply{Content: planJSON}
		}
		return testutil.Reply{Content: reply}
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// answerGate auto-answers every ask with ans and reports how many asks were shown.
func answerGate(h *harness, ans string) func() int {
	var mu sync.Mutex
	var n int
	prev := h.e.Emit
	h.e.Emit = func(typ string, data any) {
		if typ == "ask.request" {
			if d, ok := data.(map[string]any); ok {
				if id, ok := d["id"].(int64); ok {
					mu.Lock()
					n++
					mu.Unlock()
					go h.e.AnswerAsk(id, ans)
				}
			}
		}
		prev(typ, data)
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// runCronTask drives one cron-fired task synchronously through RunTask, exactly as the dispatcher
// would, in a session the test can inspect afterwards.
func runCronTask(t *testing.T, h *harness, input string) (tasks.Task, *Session) {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: "morning check", ToAgent: AtlasName, Input: input, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	out := h.e.RunTask(ctx, task, TaskOpts{})
	return out, sess
}

// sessionText concatenates one session's messages, for asserting what the run (or a later resume)
// can see in its context.
func sessionText(t *testing.T, h *harness, sess *Session) string {
	t.Helper()
	ms, err := h.e.Sessions.Messages(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, m := range ms {
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}
	return sb.String()
}

// The full approve path: the run classifies once, asks exactly once with the numbered plan and the
// three gate options, records the approved plan in the session, and only then does the real work.
func TestPlanGateAsksOnceAndRunsOnApproval(t *testing.T) {
	h := newHarness(t)
	classified := gateFake(h, planAnswer, "all compared, report below")
	asked := answerGate(h, "Run it (Recommended)")
	out, sess := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.Done || !strings.Contains(out.Result, "all compared") {
		t.Fatalf("an approved plan must run to completion, task = %+v", out)
	}
	if n := asked(); n != 1 {
		t.Fatalf("the gate must ask exactly once, asked %d times", n)
	}
	if n := classified(); n != 1 {
		t.Fatalf("the gate must classify exactly once, classified %d times", n)
	}
	text := sessionText(t, h, sess)
	if !strings.Contains(text, "work through these numbered steps") || !strings.Contains(text, "1. list the three sites") {
		t.Fatalf("the approved plan must reach the run's context, session:\n%s", text)
	}
	for _, req := range h.fake.Recorded() { // the model saw the note too, not just the database
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "work through these numbered steps") {
				return
			}
		}
	}
	t.Fatal("no model turn ever received the approved plan")
}

// The ask itself: a clarify (so it renders everywhere a task question does), the numbered steps in
// its text, and the three gate options — recommended first.
func TestPlanGateAskShape(t *testing.T) {
	h := newHarness(t)
	gateFake(h, planAnswer, "done")
	var mu sync.Mutex
	var shape map[string]any
	prev := h.e.Emit
	h.e.Emit = func(typ string, data any) {
		if typ == "ask.request" {
			mu.Lock()
			shape = data.(map[string]any)
			mu.Unlock()
		}
		prev(typ, data)
	}
	asked := answerGate(h, "Run it")
	runCronTask(t, h, "check prices for X on 3 sites and compare")
	if asked() != 1 {
		t.Fatal("the gate did not ask")
	}
	mu.Lock()
	defer mu.Unlock()
	if shape["kind"] != "clarify" {
		t.Fatalf("the gate asks a clarify (it must park, not deny, when it lapses): %+v", shape)
	}
	if q, _ := shape["text"].(string); !strings.Contains(q, "1. list the three sites") || !strings.Contains(q, "revised numbered list") {
		t.Fatalf("the question must carry the numbered plan and the revise hint: %q", q)
	}
	opts, _ := shape["options"].([]string)
	if len(opts) != 3 || !strings.HasPrefix(opts[0], "Run it (Recommended)") || !strings.HasPrefix(opts[1], "Run it, don't ask again") || !strings.HasPrefix(opts[2], "Cancel") {
		t.Fatalf("options = %+v", opts)
	}
}

// A revised numbered list replaces the plan's steps; the run follows the user's outline.
func TestPlanGateHonoursARevisedList(t *testing.T) {
	h := newHarness(t)
	gateFake(h, planAnswer, "done your way")
	answerGate(h, "1. only check site A\n2. report the cheaper price")
	out, sess := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.Done {
		t.Fatalf("a revised plan is still an approval, task = %+v", out)
	}
	text := sessionText(t, h, sess)
	if !strings.Contains(text, "1. only check site A") || !strings.Contains(text, "2. report the cheaper price") {
		t.Fatalf("the revised steps must reach the run's context, session:\n%s", text)
	}
	if strings.Contains(text, "list the three sites") {
		t.Fatalf("the original steps must be gone once revised, session:\n%s", text)
	}
}

// "Don't ask again" settles the task: a rerun of the same task (a recovery pass reusing the task,
// a refire is a new task) proceeds without asking or even classifying again.
func TestPlanGateWithoutAskAgainSettlesTheTask(t *testing.T) {
	h := newHarness(t)
	classified := gateFake(h, planAnswer, "all compared")
	asked := answerGate(h, "Run it, don't ask again")
	out, _ := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.Done {
		t.Fatalf("task = %+v", out)
	}
	ctx := context.Background()
	sess2, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess2, Task: &out, Input: "retry the comparison with what you know", Provenance: "system"})
	if err != nil || res.Text != "all compared" {
		t.Fatalf("the settled rerun must proceed normally: (%+v, %v)", res, err)
	}
	if n := asked(); n != 1 {
		t.Fatalf("a settled task must not be asked again, asked %d times", n)
	}
	if n := classified(); n != 1 {
		t.Fatalf("a settled task must not even classify again, classified %d times", n)
	}
}

// Decline cancels the run before it starts: no model turn, the task ends cancelled, not failed.
func TestPlanGateDeclineCancelsBeforeAnyWork(t *testing.T) {
	h := newHarness(t)
	gateFake(h, planAnswer, "this must never run")
	answerGate(h, "Cancel")
	out, _ := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.Cancelled {
		t.Fatalf("a declined plan must cancel the task, status %q (%s)", out.Status, out.Error)
	}
	if !strings.Contains(out.Error, "declined") {
		t.Fatalf("the cancellation must say why: %q", out.Error)
	}
	for _, req := range h.fake.Recorded() {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "this must never run") {
				t.Fatal("the declined instruction reached a model turn")
			}
		}
	}
	if n := len(h.fake.Recorded()); n != 1 {
		t.Fatalf("a declined run must spend exactly the classify call, spent %d", n)
	}
}

// Nobody answers: the ask lapses, the task parks in waiting_input carrying the question, and the
// question stays in the session so the later answer (which resumes this session) makes sense.
func TestPlanGateLapseParksTheTask(t *testing.T) {
	h := newHarness(t)
	gateFake(h, planAnswer, "all compared")
	old := clarifyAskTimeout
	clarifyAskTimeout = 40 * time.Millisecond
	t.Cleanup(func() { clarifyAskTimeout = old })
	out, sess := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.WaitingInput {
		t.Fatalf("an unanswered gate must park the task, status %q", out.Status)
	}
	if !strings.Contains(out.Question, "1. list the three sites") || !strings.Contains(out.Question, "revised numbered list") {
		t.Fatalf("the parked question must carry the plan: %q", out.Question)
	}
	if text := sessionText(t, h, sess); !strings.Contains(text, "this plan was sent to the user for approval") {
		t.Fatalf("the session must explain the wait to the resumed run:\n%s", text)
	}
}

// Thin plans never ask: a two-step cron is routine checking, not substantial work.
func TestPlanGateIgnoresThinPlans(t *testing.T) {
	h := newHarness(t)
	gateFake(h, `{"kind":"task","title":"Quick check","steps":["look","report"]}`, "done")
	var asks int
	prev := h.e.Emit
	h.e.Emit = func(typ string, data any) {
		if typ == "ask.request" {
			asks++
		}
		prev(typ, data)
	}
	out, _ := runCronTask(t, h, "check if the site is up")
	if out.Status != tasks.Done || asks != 0 {
		t.Fatalf("a thin plan must run unasked: task %+v, %d asks", out, asks)
	}
}

// Which runs the gate applies to: unattended cron/intent roots on their first attempt only.
func TestGatedRun(t *testing.T) {
	wake := time.Now().Add(time.Hour)
	cron := tasks.Task{FromKind: "cron", Depth: 0}
	spec := func(t tasks.Task, interactive bool) RunSpec {
		return RunSpec{Task: &t, Interactive: interactive}
	}
	cases := []struct {
		name string
		spec RunSpec
		want bool
	}{
		{"a cron root", spec(cron, false), true},
		{"an intent root", spec(tasks.Task{FromKind: "intent"}, false), true},
		{"a user task is watched", spec(tasks.Task{FromKind: "user"}, false), false},
		{"a system task is housekeeping", spec(tasks.Task{FromKind: "system"}, false), false},
		{"a sub-run cannot reach the user", spec(tasks.Task{FromKind: "cron", Depth: 1}, false), false},
		{"an interactive turn", spec(cron, true), false},
		{"a restarted task", spec(tasks.Task{FromKind: "cron", Restarts: 1}, false), false},
		{"a task waking from sleep", spec(tasks.Task{FromKind: "cron", WakeAt: &wake}, false), false},
		{"no task at all", RunSpec{}, false},
	}
	for _, c := range cases {
		if got := gatedRun(c.spec); got != c.want {
			t.Fatalf("%s: gatedRun = %v, want %v", c.name, got, c.want)
		}
	}
}

// Reading the answer: button labels, refusals however phrased, guidance, and revised lists.
func TestPlanGateVerdict(t *testing.T) {
	steps := []string{"one", "two", "three"}
	cases := []struct {
		name         string
		ans          string
		wantSteps    []string
		wantGuidance string
		want         planGateVerdictT
	}{
		{"the recommended button", "Run it (Recommended)", steps, "", gateApproved},
		{"plain yes", "ok", steps, "", gateApproved},
		{"don't ask again", "Run it, don't ask again", steps, "", gateApprovedAlways},
		{"without asking, rephrased", "just run it without asking me again", steps, "", gateApprovedAlways},
		{"cancel", "Cancel", steps, "", gateDeclined},
		{"a plain no", "no", steps, "", gateDeclined},
		{"cancel with a please", "cancel it please", steps, "", gateDeclined},
		{"guidance rides along", "run it, but skip the email", steps, "run it, but skip the email", gateApproved},
		{"a numbered list revises", "1. alpha\n2. beta", []string{"alpha", "beta"}, "", gateApproved},
		{"parenthesised numbers count", "1) alpha\n2) beta\n3) gamma", []string{"alpha", "beta", "gamma"}, "", gateApproved},
		{"a sentence is not a list", "just the cheap sites please", steps, "just the cheap sites please", gateApproved},
		{"an email is not a refusal", "run it but don't cancel my order", steps, "run it but don't cancel my order", gateApproved},
	}
	for _, c := range cases {
		gotSteps, gotGuidance, got := planGateVerdict(c.ans, steps)
		if got != c.want || gotGuidance != c.wantGuidance || strings.Join(gotSteps, "|") != strings.Join(c.wantSteps, "|") {
			t.Fatalf("%s: planGateVerdict(%q) = (%v, %q, %v), want (%v, %q, %v)", c.name, c.ans, gotSteps, gotGuidance, got, c.wantSteps, c.wantGuidance, c.want)
		}
	}
}

// The revised list is cleaned by the planner's rules: capped at six, blanks dropped.
func TestPlanGateRevisedListIsCleaned(t *testing.T) {
	in := "1. one\n2. two\n3. three\n4. four\n5. five\n6. six\n7. seven"
	steps, ok := parseStepList(in)
	if !ok || len(steps) != 7 {
		t.Fatalf("parseStepList = (%v, %v)", steps, ok)
	}
	if cleaned := planSteps(steps); len(cleaned) != 6 || cleaned[5] != "six" {
		t.Fatalf("a revised list must be capped like the planner's: %v", cleaned)
	}
	if _, ok := parseStepList("not a list at all"); ok {
		t.Fatal("unnumbered text must not parse as a list")
	}
	if _, ok := parseStepList("24 hours maximum"); ok {
		t.Fatal("bare digits must not parse as a list")
	}
	if _, ok := parseStepList(""); ok {
		t.Fatal("an empty answer must not parse as a list")
	}
}
