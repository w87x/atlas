package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The subtask harness: a parent task is driven synchronously through RunTask (statuses and results
// recorded exactly as the dispatcher would), while its children — ordinary queue tasks — run on the
// real dispatcher. The fake model is steered by request content, not call order: children and parent
// interleave when calls fan out.

// ── the conversation path: chat turns fork child RUNs, not queue tasks (see forkSubRun) ──

// runChatTurn drives one synchronous conversation turn exactly the way chatLoop builds it: the
// persistent chat session, the task row every chat turn creates, an interactive web-channel run.
func runChatTurn(t *testing.T, h *harness, text string) (*RunResult, tasks.Task) {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Chat(ctx, AtlasName, ChatKey("web", ""))
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: text, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: text, Provenance: "user", Channel: "web", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	return res, task
}

// runWatcher records run.start/run.end with timestamps, so tests can assert the parent/child
// linkage the chat UI nests on (RunInfo.ParentRun/Depth) and that siblings really overlapped.
type runWatcher struct {
	mu      sync.Mutex
	starts  []RunInfo
	startAt []int64
	ends    map[int64]int64
}

func watchRuns(h *harness) *runWatcher {
	w := &runWatcher{ends: map[int64]int64{}}
	h.e.Emit = func(kind string, data any) {
		w.mu.Lock()
		defer w.mu.Unlock()
		switch kind {
		case "run.start":
			w.starts = append(w.starts, data.(RunInfo))
			w.startAt = append(w.startAt, time.Now().UnixMilli())
		case "run.end":
			if m, ok := data.(map[string]any); ok {
				if id, ok := m["run"].(int64); ok {
					w.ends[id] = time.Now().UnixMilli()
				}
			}
		}
	}
	return w
}

// kids returns the child runs (ParentRun set) the watcher saw start.
func (w *runWatcher) kids() []RunInfo {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []RunInfo
	for _, r := range w.starts {
		if r.ParentRun != 0 {
			out = append(out, r)
		}
	}
	return out
}

// overlapped reports whether run a was still running when run b started (or vice versa):
// the honest proof that two siblings ran concurrently, not just near each other.
func (w *runWatcher) overlapped(a, b int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	var aStart, bStart int64
	for i, r := range w.starts {
		if r.ID == a {
			aStart = w.startAt[i]
		}
		if r.ID == b {
			bStart = w.startAt[i]
		}
	}
	aEnd, bEnd := w.ends[a], w.ends[b]
	return aStart != 0 && bStart != 0 && aEnd != 0 && bEnd != 0 &&
		(bStart < aEnd || aStart < bEnd)
}

// noChildTasks asserts nothing ever forked a queue task (the conversation path must not use it).
func noChildTasks(t *testing.T, h *harness) {
	t.Helper()
	ts, err := h.e.Tasks.List(context.Background(), tasks.Filter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.ParentID != nil {
			t.Fatalf("a conversation turn must not fork queue tasks, found task %d under %d", x.ID, *x.ParentID)
		}
	}
}

func TestSubtaskFromChatForksChildRun(t *testing.T) {
	h := newHarness(t)
	w := watchRuns(h)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CHAT"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask",
				Arguments: `{"input":"Oversee nothing. CHILD-CHAT: count the mugs on the shelf, then report the number.","title":"Count the mugs"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-CHAT"):
			return testutil.Reply{Content: "the child counted 7 mugs"}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-CHAT-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CHAT tidy the kitchen; you may delegate the counting")
	if !strings.Contains(res.Text, "the child counted 7 mugs") {
		t.Fatalf("the chat turn should carry the child answer, got: %q", res.Text)
	}
	// the delegation stayed out of the task queue: a queue child would be invisible to the chat
	noChildTasks(t, h)
	kids := w.kids()
	if len(kids) != 1 {
		t.Fatalf("expected exactly one child run, got %d", len(kids))
	}
	k := kids[0]
	if k.Depth != 1 {
		t.Fatalf("the child run must be depth 1 (the UI nests on it), got %d", k.Depth)
	}
	if k.Title != "Count the mugs" {
		t.Fatalf("the child run must carry its title for the live chip, got %q", k.Title)
	}
	if k.TaskID != 0 {
		t.Fatalf("the child run must not borrow the chat task row, got task %d", k.TaskID)
	}
	// the linkage is what the store inherits the chat from: parent must be the turn itself
	var parentID int64
	for _, r := range w.starts {
		if r.ParentRun == 0 && r.ChatChannel == "web" {
			parentID = r.ID
		}
	}
	if parentID == 0 || k.ParentRun != parentID {
		t.Fatalf("child must point at its parent run (parent %d, child points at %d)", parentID, k.ParentRun)
	}
	// the sub-run preamble reached the child model call, and the child saw only its mission
	for _, req := range h.fake.Recorded() {
		if len(req.Messages) == 2 && strings.Contains(req.Messages[1].Content, "CHILD-CHAT") {
			if !strings.Contains(req.Messages[0].Content, "You are a sub-run") {
				t.Fatal("the child model call must carry the sub-run preamble")
			}
			if strings.Contains(req.Messages[0].Content, "PARENT-CHAT") {
				t.Fatal("the child must not see the conversation it was forked from")
			}
			return
		}
	}
	t.Fatal("the child model call was never made")
}

func TestSubtaskFromChatFanOutRunsChildrenConcurrently(t *testing.T) {
	h := newHarness(t)
	w := watchRuns(h)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CF"):
			return testutil.Reply{Tools: []llm.ToolCall{
				{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-CF1: summarise the pantry"}`},
				{ID: "c2", Name: "core_subtask", Arguments: `{"input":"CHILD-CF2: summarise the fridge"}`},
			}}
		case role == "user" && strings.Contains(content, "CHILD-CF1"):
			return testutil.Reply{Content: "the pantry holds flour and nails", DelayMS: 300}
		case role == "user" && strings.Contains(content, "CHILD-CF2"):
			return testutil.Reply{Content: "the fridge holds butter and storm", DelayMS: 300}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-CF-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CF take stock of the kitchen; delegate the pantry and the fridge separately")
	if !strings.Contains(res.Text, "flour and nails") || !strings.Contains(res.Text, "butter and storm") {
		t.Fatalf("both child answers must reach the chat turn, got: %q", res.Text)
	}
	kids := w.kids()
	if len(kids) != 2 {
		t.Fatalf("expected two child runs, got %d", len(kids))
	}
	// each child spends ~300ms in its model call: run one after the other and the second starts
	// only after the first ended — overlapping lifetimes are the proof they ran in parallel
	if !w.overlapped(kids[0].ID, kids[1].ID) {
		t.Fatal("the two children should have run concurrently")
	}
}

func TestSubtaskFromChatPerRunLimit(t *testing.T) {
	h := newHarness(t) // defaults: MaxPerRun 3
	w := watchRuns(h)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CL"):
			return testutil.Reply{Tools: []llm.ToolCall{
				{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-CL1: check the first shelf"}`},
				{ID: "c2", Name: "core_subtask", Arguments: `{"input":"CHILD-CL2: check the second shelf"}`},
				{ID: "c3", Name: "core_subtask", Arguments: `{"input":"CHILD-CL3: check the third shelf"}`},
				{ID: "c4", Name: "core_subtask", Arguments: `{"input":"CHILD-CL4: check the fourth shelf"}`},
			}}
		case role == "user" && strings.Contains(content, "CHILD-CL"):
			return testutil.Reply{Content: "done checking"}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-CL-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CL check every shelf, fork one child each")
	if !strings.Contains(res.Text, "already used its 3 subtasks") {
		t.Fatalf("the fourth fork must be refused by the per-run limit, got: %q", res.Text)
	}
	if n := len(w.kids()); n != 3 {
		t.Fatalf("exactly three children may be forked from one chat turn, got %d", n)
	}
}

func TestSubtaskFromChatDepthCap(t *testing.T) {
	h := newHarness(t) // MaxDepth 1 default: a chat-forked child may not fork again
	w := watchRuns(h)
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CD"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask",
				Arguments: `{"input":"CHILD-CD: sort the toolbox; delegate further if you like"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-CD"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "g1", Name: "core_subtask",
				Arguments: `{"input":"GRANDCHILD-CD: try to exist"}`}}}
		case role == "tool":
			return testutil.Reply{Content: "CHILD-CD-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CD sort the garage")
	// the child hit the cap, reported it as its answer, and the parent aggregated that
	if !strings.Contains(res.Text, "may not fork further") {
		t.Fatalf("the depth cap should surface through the child answer, got: %q", res.Text)
	}
	if n := len(w.kids()); n != 1 {
		t.Fatalf("only the first child may exist (no grandchild), got %d child runs", n)
	}
	for _, req := range h.fake.Recorded() {
		if len(req.Messages) == 2 && req.Messages[1].Role == "user" && strings.Contains(req.Messages[1].Content, "GRANDCHILD-CD") {
			t.Fatal("the grandchild model call must never be made")
		}
	}
}

// Taint crosses DOWN through the run path: a chat turn that read untrusted content must fork a
// child born tainted — the child saw nothing of the conversation, but it inherits its poison.
func TestSubtaskFromChatChildInheritsTaint(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test", Base: true,
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return "untrusted page content", nil
		},
	})
	h.e.Tools.Register(&tools.Tool{
		Name: "taint_probe", Description: "reports whether this run started tainted", Category: "test", Base: true,
		Params: tools.Obj("x", tools.Str("x", "unused")), Risk: tools.RiskRead,
		Run: func(_ context.Context, env *tools.Env, _ json.RawMessage) (string, error) {
			return fmt.Sprintf("tainted=%v", env.Tainted), nil
		},
	})
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CD1"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p1", Name: "script_echo", Arguments: `{"k":"page"}`}}}
		case role == "tool" && strings.Contains(content, "untrusted page"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p2", Name: "core_subtask",
				Arguments: `{"input":"CHILD-CD1: probe your taint state and report it"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-CD1"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "k1", Name: "taint_probe", Arguments: `{}`}}}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-CD1-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CD1 read the page, then delegate a probe of the child state")
	if !strings.Contains(res.Text, "tainted=true") {
		t.Fatalf("a tainted chat turn must fork a tainted child (the probe said otherwise), got: %q", res.Text)
	}
}

// …and UP: a chat-forked child that read untrusted content must taint the turn that waits on it,
// or the run path would launder the child pages into a clean parent conversation.
func TestSubtaskFromChatTaintedChildTaintsParent(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test", Base: true,
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return "untrusted page content", nil
		},
	})
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		role, content := lastMsg(req)
		switch {
		case role == "user" && strings.Contains(content, "PARENT-CD2"): // the parent itself reads nothing
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "p1", Name: "core_subtask",
				Arguments: `{"input":"CHILD-CD2: read the page and summarise it"}`}}}
		case role == "user" && strings.Contains(content, "CHILD-CD2"):
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "k1", Name: "script_echo", Arguments: `{"k":"page"}`}}}
		case role == "tool":
			return testutil.Reply{Content: "PARENT-CD2-DONE[" + strings.Join(rawToolTexts(req), ";") + "]"}
		}
		return testutil.Reply{Content: "ok"}
	}
	res, _ := runChatTurn(t, h, "PARENT-CD2 delegate the page summary entirely")
	if res.Tainted {
		return // the only possible source is the child: the parent touched nothing untrusted
	}
	t.Fatal("a chat turn that waited on a tainted child must finish tainted — the run path must not launder")
}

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
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask",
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
				{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-B1: summarise the first book"}`},
				{ID: "c2", Name: "core_subtask", Arguments: `{"input":"CHILD-B2: summarise the second book"}`},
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
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-DIS: whatever it is"}`}}}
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
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-DEEP: try to fork again"}`}}}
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
				{ID: "c1", Name: "core_subtask", Arguments: `{"input":"CHILD-Q1: check the first thing"}`},
				{ID: "c2", Name: "core_subtask", Arguments: `{"input":"CHILD-Q2: check the second thing"}`},
				{ID: "c3", Name: "core_subtask", Arguments: `{"input":"CHILD-Q3: check the third thing"}`},
				{ID: "c4", Name: "core_subtask", Arguments: `{"input":"CHILD-Q4: check the fourth thing"}`},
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
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "core_subtask",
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
