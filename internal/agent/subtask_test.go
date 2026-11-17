package agent

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// The subtask harness: a parent task is driven synchronously through RunTask (statuses and results
// recorded exactly as the dispatcher would), while its children — ordinary queue tasks — run on the
// real dispatcher. The fake model is steered by request content, not call order: children and parent
// interleave when calls fan out.

// runRootTask drives one task synchronously through RunTask and returns the finished row.
func runRootTask(t *testing.T, h *harness, input string, depth int) tasks.Task {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: input, Depth: depth, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	return h.e.RunTask(ctx, task, TaskOpts{})
}

// startDispatcher lets the engine's dispatcher pick up spawned children for the rest of the test.
func (h *harness) startDispatcher(t *testing.T, maxRuns int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.e.StartDispatcher(ctx, maxRuns)
	t.Cleanup(cancel)
}

// subtaskRuns lists the child tasks under a root, oldest first.
func subtaskRuns(t *testing.T, h *harness, root int64) []tasks.Task {
	t.Helper()
	ts, err := h.e.Tasks.List(context.Background(), tasks.Filter{RootID: root, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []tasks.Task
	for i := len(ts) - 1; i >= 0; i-- { // List is newest first; walk the tree oldest first
		if ts[i].ID != root && ts[i].ParentID != nil {
			out = append(out, ts[i])
		}
	}
	return out
}

// lastMsg returns the role and content of the last message of a raw fake-model request.
func lastMsg(req map[string]any) (role, content string) {
	ms, _ := req["messages"].([]any)
	if len(ms) == 0 {
		return "", ""
	}
	m, _ := ms[len(ms)-1].(map[string]any)
	r, _ := m["role"].(string)
	c, _ := m["content"].(string)
	return r, c
}

// rawToolTexts collects the contents of tool-role messages of a raw fake-model request.
func rawToolTexts(req map[string]any) []string {
	ms, _ := req["messages"].([]any)
	var out []string
	for _, x := range ms {
		m, _ := x.(map[string]any)
		if r, _ := m["role"].(string); r == "tool" {
			c, _ := m["content"].(string)
			out = append(out, c)
		}
	}
	return out
}

// overlaps reports whether two finished tasks ran at the same time.
func overlaps(a, b tasks.Task) bool {
	return a.StartedAt != nil && a.FinishedAt != nil && b.StartedAt != nil && b.FinishedAt != nil &&
		!a.StartedAt.After(*b.FinishedAt) && !b.StartedAt.After(*a.FinishedAt)
}

func TestSubtaskSpawnsChildRun(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 4)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-A"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "subtask",
				Arguments: `{"input":"Oversee nothing. CHILD-A: count the widgets in the shed, then report the number.","title":"Count the widgets"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-A"):
			return testutil.Reply{Content: "the child counted 42 widgets"}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-A-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	parent := runRootTask(t, h, "PARENT-A organise the shed inventory; you may delegate the counting", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("parent should be done, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "the child counted 42 widgets") {
		t.Fatalf("parent's final text should carry the child's answer, got: %q", parent.Result)
	}
	kids := subtaskRuns(t, h, parent.RootID)
	if len(kids) != 1 {
		t.Fatalf("expected exactly one child task, got %d", len(kids))
	}
	k := kids[0]
	if k.Depth != 1 || k.ParentID == nil || *k.ParentID != parent.ID {
		t.Fatalf("child should link to its parent (depth/parent_id), got depth=%d parent=%v", k.Depth, k.ParentID)
	}
	if k.RootID != parent.RootID || k.FromKind != parent.FromKind || k.FromName != parent.FromName || k.ToAgent != parent.ToAgent {
		t.Fatalf("child should inherit root and origin, got root=%d from=%s/%s to=%s", k.RootID, k.FromKind, k.FromName, k.ToAgent)
	}
	if k.Title != "Count the widgets" {
		t.Fatalf("child title should keep the requested label, got %q", k.Title)
	}
	if k.Status != tasks.Done || !strings.Contains(k.Result, "the child counted 42 widgets") {
		t.Fatalf("child should be done with its answer, is %s: %q", k.Status, k.Result)
	}
	// the sub-run preamble reached the child's own model call
	for _, req := range h.fake.Recorded() {
		if len(req.Messages) == 2 && strings.Contains(req.Messages[1].Content, "CHILD-A") {
			if !strings.Contains(req.Messages[0].Content, "You are a sub-run") {
				t.Fatal("the child's system prompt must carry the sub-run preamble")
			}
			return
		}
	}
	t.Fatal("the child's model call was never made")
}

func TestSubtaskFanOutRunsChildrenConcurrently(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 4)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-B"):
			return testutil.Reply{Tools: []llm.ToolCall{
				{ID: "c1", Name: "subtask", Arguments: `{"input":"CHILD-B1: summarise the first book"}`},
				{ID: "c2", Name: "subtask", Arguments: `{"input":"CHILD-B2: summarise the second book"}`},
			}}
		case role == "user" && strings.Contains(content, "CHILD-B1"):
			return testutil.Reply{Content: "CHILD-B1 answered: the first book is about the sea", DelayMS: 300}
		case role == "user" && strings.Contains(content, "CHILD-B2"):
			return testutil.Reply{Content: "CHILD-B2 answered: the second book is about the mountains", DelayMS: 300}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-B-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	parent := runRootTask(t, h, "PARENT-B compare the two books; delegate one summary to each of two children", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("parent should be done, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "the first book is about the sea") || !strings.Contains(parent.Result, "the second book is about the mountains") {
		t.Fatalf("parent's final text should aggregate both answers, got: %q", parent.Result)
	}
	kids := subtaskRuns(t, h, parent.RootID)
	if len(kids) != 2 {
		t.Fatalf("expected two child tasks, got %d", len(kids))
	}
	if !overlaps(kids[0], kids[1]) {
		t.Fatalf("the two children should have run concurrently: %v → %v, %v → %v",
			kids[0].StartedAt, kids[0].FinishedAt, kids[1].StartedAt, kids[1].FinishedAt)
	}
}

func TestSubtaskDisabledGuard(t *testing.T) {
	h := newHarness(t)
	if err := h.st.Set(context.Background(), settings.KeySubtasks, settings.Subtasks{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	h.startDispatcher(t, 2)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-DIS"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "subtask", Arguments: `{"input":"CHILD-DIS: whatever it is"}`}}}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-DIS-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	parent := runRootTask(t, h, "PARENT-DIS try to delegate part of this", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("the refusal must not fail the parent, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "subtasks are disabled") {
		t.Fatalf("the refusal should name the setting, got: %q", parent.Result)
	}
	if kids := subtaskRuns(t, h, parent.RootID); len(kids) != 0 {
		t.Fatalf("no child may be spawned while disabled, got %d", len(kids))
	}
}

func TestSubtaskDepthCapGuard(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 2) // a depth-capped call must spawn nothing, but the queue is up either way
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-DEEP"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "subtask", Arguments: `{"input":"CHILD-DEEP: try to fork again"}`}}}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-DEEP-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	// a depth-1 task is itself a sub-run: with MaxDepth 1 the default, it must not fork further
	parent := runRootTask(t, h, "PARENT-DEEP a sub-run asked to delegate", 1)
	if parent.Status != tasks.Done {
		t.Fatalf("the refusal must not fail the parent, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "may not fork further") {
		t.Fatalf("the refusal should point at the depth cap, got: %q", parent.Result)
	}
	if kids := subtaskRuns(t, h, parent.RootID); len(kids) != 0 {
		t.Fatalf("no child may be spawned past the depth cap, got %d", len(kids))
	}
}

func TestSubtaskPerRunLimitGuard(t *testing.T) {
	h := newHarness(t) // defaults: MaxPerRun 3, MaxDepth 1
	h.startDispatcher(t, 5)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-LIM"):
			return testutil.Reply{Tools: []llm.ToolCall{
				{ID: "c1", Name: "subtask", Arguments: `{"input":"CHILD-Q1: check the first thing"}`},
				{ID: "c2", Name: "subtask", Arguments: `{"input":"CHILD-Q2: check the second thing"}`},
				{ID: "c3", Name: "subtask", Arguments: `{"input":"CHILD-Q3: check the third thing"}`},
				{ID: "c4", Name: "subtask", Arguments: `{"input":"CHILD-Q4: check the fourth thing"}`},
			}}
		case role == "user" && strings.Contains(content, "CHILD-Q"):
			return testutil.Reply{Content: "the child finished: " + content}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-LIM-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	parent := runRootTask(t, h, "PARENT-LIM four independent checks, fork all four", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("the refusal must not fail the parent, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "already used its 3 subtasks") {
		t.Fatalf("the fourth call should be refused by the per-run limit, got: %q", parent.Result)
	}
	kids := subtaskRuns(t, h, parent.RootID)
	if len(kids) != 3 {
		t.Fatalf("exactly three children may be spawned from one run, got %d", len(kids))
	}
	for _, k := range kids {
		if k.Status != tasks.Done {
			t.Fatalf("child %d should be done, is %s (%s)", k.ID, k.Status, k.Error)
		}
	}
}

func TestSubtaskFailedChildDoesNotFailParent(t *testing.T) {
	h := newHarness(t)
	h.startDispatcher(t, 4)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-FAIL"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "subtask",
				Arguments: `{"input":"CHILD-DOOM: a mission the model server will fail on"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-DOOM"):
			return testutil.Reply{Status: 500}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-FAIL-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	parent := runRootTask(t, h, "PARENT-FAIL delegate the doomed part, finish anyway", 0)
	if parent.Status != tasks.Done {
		t.Fatalf("a failed child must not fail the parent, is %s (%s)", parent.Status, parent.Error)
	}
	if !strings.Contains(parent.Result, "[subtask failed:") || !strings.Contains(parent.Result, "500") {
		t.Fatalf("the failure marker with the error should be in the parent's reply, got: %q", parent.Result)
	}
	kids := subtaskRuns(t, h, parent.RootID)
	if len(kids) != 1 {
		t.Fatalf("expected one child task, got %d", len(kids))
	}
	if kids[0].Status != tasks.Failed {
		t.Fatalf("the child should be recorded failed, is %s", kids[0].Status)
	}
}
