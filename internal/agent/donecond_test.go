package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// The done-condition pass: a task carrying a condition has its final answer judged against it
// before the answer is accepted. Unmet → the answer goes back (the send-back the honesty pass
// shapes); met → the verdict badges the task.
func TestDoneConditionSendsBackUntilMet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "get the tests passing", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.e.Tasks.SetDoneCondition(ctx, task.ID, "the tests pass"); err != nil {
		t.Fatal(err)
	}

	// the fake model answers plainly; the verdict calls carry the reviewer prompt. First verdict:
	// unmet. Second: met — the send-back was worth its turn.
	verdicts, answers := 0, 0
	h.fake.Handler = func(req map[string]any, call int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "done-condition reviewer") {
				verdicts++
				if verdicts == 1 {
					return testutil.Reply{Content: `{"met":false,"why":"the report never mentions a test run"}`}
				}
				return testutil.Reply{Content: `{"met":true}`}
			}
		}
		answers++
		return testutil.Reply{Content: fmt.Sprintf("I did the work, attempt %d.", answers)}
	}

	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "get the tests passing", Provenance: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if verdicts != 2 {
		t.Fatalf("want two verdicts (one unmet, one met), got %d", verdicts)
	}
	if answers != 2 {
		t.Fatalf("the unmet verdict must send the answer back once: got %d answers", answers)
	}
	if !strings.Contains(res.Text, "attempt 2") {
		t.Fatalf("the accepted answer must be the second one, got %q", res.Text)
	}
	meta, err := h.e.Tasks.Meta(ctx, task.ID)
	if err != nil || meta == nil || meta.CriteriaMet == nil || !*meta.CriteriaMet {
		t.Fatalf("the met verdict must badge the task: %+v (%v)", meta, err)
	}
}

// A condition that stays unmet through both send-backs does not hold the task hostage: the answer
// is accepted with the gap noted, and the verdict — with the gap — badged on the task.
func TestDoneConditionGivesUpWithANote(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "open the PR", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.e.Tasks.SetDoneCondition(ctx, task.ID, "the PR is up"); err != nil {
		t.Fatal(err)
	}

	answers := 0
	h.fake.Handler = func(req map[string]any, call int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "done-condition reviewer") {
				return testutil.Reply{Content: `{"met":false,"why":"no PR appears anywhere in the report"}`}
			}
		}
		answers++
		return testutil.Reply{Content: fmt.Sprintf("The PR story, attempt %d.", answers)}
	}

	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "open the PR", Provenance: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if answers != 3 { // two send-backs, then the budget is spent and the answer stands
		t.Fatalf("want two send-backs (three answers), got %d", answers)
	}
	if !strings.Contains(res.Text, "[done-condition:") || !strings.Contains(res.Text, "no PR appears anywhere") {
		t.Fatalf("the accepted answer must carry the gap note, got %q", res.Text)
	}
	meta, err := h.e.Tasks.Meta(ctx, task.ID)
	if err != nil || meta == nil || meta.CriteriaMet == nil || *meta.CriteriaMet {
		t.Fatalf("the unmet verdict must badge the task with the gap: %+v (%v)", meta, err)
	}
	if meta.CriteriaGap != "no PR appears anywhere in the report" {
		t.Fatalf("the gap must ride on the meta, got %q", meta.CriteriaGap)
	}
}

// A task without a condition is untouched by the pass: no verdict calls, the answer accepted
// as-is. And a condition set mid-run is seen: the fresh read at the final-answer path picks up
// what task_done_when recorded.
func TestDoneConditionWithoutConditionIsUntouched(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "say hi", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}

	verdicts, answers := 0, 0
	h.fake.Handler = func(req map[string]any, call int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "done-condition reviewer") {
				verdicts++
				return testutil.Reply{Content: `{"met":true}`}
			}
		}
		answers++
		return testutil.Reply{Content: "Hi."}
	}

	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "say hi", Provenance: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if verdicts != 0 || answers != 1 || res.Text != "Hi." {
		t.Fatalf("a condition-less task must pass through untouched: %d verdicts, %d answers, text %q", verdicts, answers, res.Text)
	}
}
