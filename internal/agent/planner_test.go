package agent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atlas/internal/testutil"
)

// The planner pre-step (plan.go): every interactive message gets one cheap classification ahead of
// the main run. Obvious talk is caught by the gate without a model call, work gets a plan card, and
// no healthy, raving or stalled classifier may ever slow or break the turn that follows it.

// planAnswer is what a healthy fast model returns for a task message.
const planAnswer = `{"kind":"task","title":"Compare prices","steps":["list the three sites","fetch each price for X","compare and report"]}`

// plannerSpy routes the classifier one scripted answer and every other call a plain reply, counting
// the classify calls so a test can say exactly how many model calls a message really cost.
func plannerSpy(h *harness, planReply, other testutil.Reply) func() (plans, total int) {
	var mu sync.Mutex
	var plans, total int
	h.fake.Handler = func(req map[string]any, call int) testutil.Reply {
		plan := isPlanCall(req)
		mu.Lock()
		total++
		if plan {
			plans++
		}
		mu.Unlock()
		if plan {
			return planReply
		}
		return other
	}
	return func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return plans, total
	}
}

// isPlanCall tells the classifier's requests apart from real turns by their system prompt.
func isPlanCall(req map[string]any) bool {
	_, sys, _ := msgAt(req, 0)
	return sys == planPrompt
}

// tightPlanBudget shortens the pre-step's latency budget so a test can watch it give up without
// waiting out the production bound.
func tightPlanBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := planBudget
	planBudget = d
	t.Cleanup(func() { planBudget = old })
}

// waitTurn sends one interactive message and returns once the chat has gone quiet again.
func waitTurn(t *testing.T, h *harness, text string) {
	t.Helper()
	if err := h.e.UserMessage(context.Background(), UserMsg{Text: text}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool { return !h.e.ChatBusy(ChatKey("web", "")) })
}

func agentReplies(t *testing.T, h *harness, text string) (n int) {
	t.Helper()
	_ = h.e.DB.QueryRow(context.Background(), `SELECT count(*) FROM chat_messages WHERE role='agent' AND text=$1`, text).Scan(&n)
	return
}

// A task-y message is classified by the fast model in exactly one call and keeps its title and steps.
func TestClassifyPlansATaskInOneCall(t *testing.T) {
	h := newHarness(t)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer}, testutil.Reply{Content: "done"})
	p, ok := h.e.classify(context.Background(), "check prices for X on 3 sites and compare")
	if !ok || p.Kind != "task" {
		t.Fatalf("a work message must classify as a task, got (%+v, %v)", p, ok)
	}
	if p.Title != "Compare prices" || len(p.Steps) != 3 {
		t.Fatalf("plan = %+v", p)
	}
	if plans, _ := count(); plans != 1 {
		t.Fatalf("classification must cost exactly one model call, spent %d", plans)
	}
}

// Obvious conversation is answered by the gate: kind convo, and not one model call spent on it.
func TestClassifyGateSparesSmallTalk(t *testing.T) {
	h := newHarness(t)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer}, testutil.Reply{Content: "hey!"})
	p, ok := h.e.classify(context.Background(), "hi there!")
	if !ok || p.Kind != "convo" || len(p.Steps) != 0 {
		t.Fatalf("small talk must classify as conversation with no steps, got (%+v, %v)", p, ok)
	}
	if plans, total := count(); plans != 0 || total != 0 {
		t.Fatalf("the gate must not spend a model call on small talk: %d classify, %d total", plans, total)
	}
}

// emptyPlan is the classifier's failure shape: no plan, and ok false.
func emptyPlan(p Plan, ok bool) bool {
	return !ok && p.Kind == "" && p.Title == "" && len(p.Steps) == 0
}

// A plan with too many steps comes back cut to the contract, and a raving or failing fast model
// yields no plan at all — never an error to the turn.
func TestClassifySurvivesBadAndBrokenAnswers(t *testing.T) {
	h := newHarness(t)
	p, ok := h.e.classify(context.Background(), "check prices for X on 3 sites and compare")
	if !emptyPlan(p, ok) {
		t.Fatalf("no fake answer must mean no plan, got (%+v, %v)", p, ok)
	}
	for _, reply := range []testutil.Reply{
		{Content: "I would much rather not answer in JSON today, sorry!"},
		{Content: `{"kind":"existential musing","title":"on prices"}`},
		{Status: 500},
	} {
		count := plannerSpy(h, reply, testutil.Reply{Content: "done"})
		if p, ok := h.e.classify(context.Background(), "check prices for X on 3 sites and compare"); !emptyPlan(p, ok) {
			t.Fatalf("a bad fast model must yield no plan: reply %+v → (%+v, %v)", reply, p, ok)
		}
		if plans, _ := count(); plans != 1 {
			t.Fatalf("exactly one fruitless call per attempt, spent %d", plans)
		}
	}
	// the outline is cleaned, not trusted: over-long steps are trimmed and anything past the sixth is cut
	seven := `{"kind":"task","title":"  Compare  prices  ","steps":["  one", "two","   ","three","four","five","six","seven"]}`
	count := plannerSpy(h, testutil.Reply{Content: seven}, testutil.Reply{Content: "done"})
	if p, ok := h.e.classify(context.Background(), "check prices for X on 3 sites and compare"); !ok || p.Kind != "task" {
		t.Fatalf("a sloppy but valid plan is still a plan, got (%+v, %v)", p, ok)
	} else if p.Title != "Compare prices" || len(p.Steps) != 6 || p.Steps[0] != "one" || p.Steps[2] != "three" {
		t.Fatalf("the outline must be trimmed and capped: %+v", p)
	}
	if plans, _ := count(); plans != 1 {
		t.Fatalf("classification must cost exactly one model call, spent %d", plans)
	}
}

// The classification is time-boxed: a fast model that stalls past the budget gives up and the
// turn proceeds with whatever came back — nothing.
func TestClassifyGivesUpAtItsBudget(t *testing.T) {
	h := newHarness(t)
	tightPlanBudget(t, 250*time.Millisecond)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer, DelayMS: 600}, testutil.Reply{Content: "done"})
	start := time.Now()
	p, ok := h.e.classify(context.Background(), "check prices for X on 3 sites and compare")
	if !emptyPlan(p, ok) {
		t.Fatalf("a stalled fast model must yield no plan, got (%+v, %v)", p, ok)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("classification must give up at its budget, took %s", took)
	}
	if plans, _ := count(); plans != 1 {
		t.Fatalf("the stalled call still happened and was counted once, got %d", plans)
	}
}

// The interactive path in full: a task-y message classifies once, the run gets its plan card event
// before anything else, the plan's title names the run, and the answer is untouched.
func TestChatTurnEmitsThePlan(t *testing.T) {
	h := newHarness(t)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer}, testutil.Reply{Content: "prices compared, report below"})
	var mu sync.Mutex
	var plans []map[string]any
	var starts []RunInfo
	h.e.Emit = func(typ string, data any) {
		mu.Lock()
		defer mu.Unlock()
		switch d := data.(type) {
		case map[string]any:
			if typ == "run.plan" {
				plans = append(plans, d)
			}
		case RunInfo:
			if typ == "run.start" {
				starts = append(starts, d)
			}
		}
	}
	waitTurn(t, h, "check prices for X on 3 sites and compare")
	mu.Lock()
	defer mu.Unlock()
	if len(plans) != 1 || len(starts) == 0 {
		t.Fatalf("expected exactly one plan event and a run, got %d plans / %d starts", len(plans), len(starts))
	}
	last := starts[len(starts)-1]
	if plans[0]["run"] != last.ID {
		t.Fatalf("the plan must belong to the run it precedes: %+v vs run %d", plans[0], last.ID)
	}
	if plans[0]["kind"] != "task" || plans[0]["title"] != "Compare prices" || len(plans[0]["steps"].([]string)) != 3 {
		t.Fatalf("plan payload = %+v", plans[0])
	}
	if last.Title != "Compare prices" {
		t.Fatalf("a task's plan names its run, title %q", last.Title)
	}
	if n := agentReplies(t, h, "prices compared, report below"); n != 1 {
		t.Fatalf("the turn must still answer once, got %d replies", n)
	}
	if n, _ := count(); n != 1 {
		t.Fatalf("the interactive path must classify once per message, called %d times", n)
	}
}

// Small talk in the interactive path: the gate answers it, the run is still a completely normal
// turn, and the plan event says convo — nothing the chat would show as a card.
func TestChatTurnOfSmallTalkClassifiesWithoutCalls(t *testing.T) {
	h := newHarness(t)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer}, testutil.Reply{Content: "hey! what are you up to?"})
	var mu sync.Mutex
	var plans []map[string]any
	h.e.Emit = func(typ string, data any) {
		if typ == "run.plan" {
			mu.Lock()
			plans = append(plans, data.(map[string]any))
			mu.Unlock()
		}
	}
	waitTurn(t, h, "hi there!")
	mu.Lock()
	defer mu.Unlock()
	if len(plans) != 1 || plans[0]["kind"] != "convo" || plans[0]["title"] != "" || len(plans[0]["steps"].([]string)) != 0 {
		t.Fatalf("small talk must surface a bare convo plan, got %+v", plans)
	}
	if n := agentReplies(t, h, "hey! what are you up to?"); n != 1 {
		t.Fatalf("the turn must answer once, got %d replies", n)
	}
	if p, total := count(); p != 0 || total < 1 {
		t.Fatalf("the gate must spare small talk a classify call (%d), though the turn itself ran (%d)", p, total)
	}
}

// A planner whose answers are garbage changes nothing: no plan event, no title, a normal answer.
func TestChatTurnIgnoresAGarbagePlan(t *testing.T) {
	h := newHarness(t)
	count := plannerSpy(h, testutil.Reply{Content: "no JSON today, sunshine"}, testutil.Reply{Content: "all done"})
	var plans atomic.Int32
	h.e.Emit = func(typ string, data any) {
		if typ == "run.plan" {
			plans.Add(1)
		}
	}
	waitTurn(t, h, "check prices for X on 3 sites and compare")
	if n := plans.Load(); n != 0 {
		t.Fatalf("an unparsable plan must surface nothing, %d events", n)
	}
	if n, _ := count(); n != 1 {
		t.Fatalf("exactly one fruitless classify call, got %d", n)
	}
	if n := agentReplies(t, h, "all done"); n != 1 {
		t.Fatalf("the turn must answer normally, got %d replies", n)
	}
}

// Never blocking: with the fast model stalled far past the budget, the turn still runs and ends
// on time — the pre-step is skipped, not waited on.
func TestChatTurnDoesNotWaitForAStalledPlanner(t *testing.T) {
	h := newHarness(t)
	tightPlanBudget(t, 300*time.Millisecond)
	count := plannerSpy(h, testutil.Reply{Content: planAnswer, DelayMS: 1000}, testutil.Reply{Content: "quick answer"})
	var plans atomic.Int32
	h.e.Emit = func(typ string, data any) {
		if typ == "run.plan" {
			plans.Add(1)
		}
	}
	start := time.Now()
	waitTurn(t, h, "check prices for X on 3 sites and compare")
	if took := time.Since(start); took > 1000*time.Millisecond {
		t.Fatalf("the turn must not wait out the stalled planner (budget 300ms, fake sleeps 1000ms), took %s", took)
	}
	if n := plans.Load(); n != 0 {
		t.Fatalf("a stalled planner must yield no plan, %d events", n)
	}
	if n := agentReplies(t, h, "quick answer"); n != 1 {
		t.Fatalf("the turn must answer normally, got %d replies", n)
	}
	if n, _ := count(); n != 1 {
		t.Fatalf("the stalled classify call happened exactly once, got %d", n)
	}
}

// Gate sanity: the tiny cue list is what stands between a plan card and a silent turn, so the cases
// it must catch and the ones it must let through are pinned.
func TestObviouslyConvoGate(t *testing.T) {
	for _, text := range []string{
		"hi there!", "thanks, that's great", "ok", "sounds good", "morning!", "perfect, thank you",
	} {
		if !obviouslyConvo(text) {
			t.Fatalf("obvious conversation must be gated without a call: %q", text)
		}
	}
	for _, text := range []string{
		"check prices for X on 3 sites and compare", "book the hotel", "please check the weather in Paris",
		"can you help me with something?", "I want to build a greenhouse behind the house",
		strings.Repeat("hi ", 60),
	} {
		if obviouslyConvo(text) {
			t.Fatalf("a task or a question must reach the model, not the gate: %q", text)
		}
	}
}
