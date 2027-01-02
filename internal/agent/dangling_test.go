package agent

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// seedSession appends the given messages to a fresh session and returns the session with the
// history as the store reloads it.
func seedSession(t *testing.T, h *harness, ms ...Msg) (*Session, []Msg) {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if _, err := h.e.Sessions.Append(ctx, sess.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	history, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sess, history
}

func assistantCalls(ids ...string) Msg {
	tcs := make([]llm.ToolCall, len(ids))
	for i, id := range ids {
		tcs[i] = llm.ToolCall{ID: id, Name: "web_fetch", Arguments: `{}`}
	}
	return Msg{Message: llm.Message{Role: "assistant", Content: "fetching", ToolCalls: tcs}, Provenance: "agent"}
}

func toolRes(id, text string) Msg {
	return Msg{Message: llm.Message{Role: "tool", Content: text, ToolCallID: id, Name: "web_fetch"}, Provenance: "tool"}
}

func userMsg(text string) Msg {
	return Msg{Message: llm.Message{Role: "user", Content: text}, Provenance: "user"}
}

// A run died between executing its calls and recording their results: one of three answered. The
// other two get a resolved result — in call order, telling the model to check the state before
// repeating — and the pairing is complete both in memory and durably.
func TestResolveDanglingToolCalls(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, history := seedSession(t, h,
		userMsg("fetch three pages"),
		assistantCalls("a", "b", "c"),
		toolRes("a", "page one"))

	var resolved []Msg
	add := func(m Msg) error {
		id, err := h.e.Sessions.Append(ctx, sess.ID, m)
		if err != nil {
			return err
		}
		m.ID = id
		history = append(history, m)
		resolved = append(resolved, m)
		return nil
	}
	n, err := h.e.resolveDangling(history, add)
	if err != nil || n != 2 {
		t.Fatalf("resolveDangling: n=%d err=%v", n, err)
	}
	if len(resolved) != 2 || resolved[0].ToolCallID != "b" || resolved[1].ToolCallID != "c" {
		t.Fatalf("the missing results must be b and c, in call order: %+v", resolved)
	}
	for _, m := range resolved {
		if m.Content != interruptedResult || m.Provenance != "system" {
			t.Fatalf("resolved result wrong: %+v", m)
		}
	}

	// durable: the store's copy of the history carries the complete pairing
	got, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[3].ToolCallID != "b" || got[4].ToolCallID != "c" {
		t.Fatalf("the resolved results are not durable: %+v", got[3:])
	}

	// idempotent: a second pass over the healed history resolves nothing
	n2, err := h.e.resolveDangling(got, func(Msg) error { return nil })
	if err != nil || n2 != 0 {
		t.Fatalf("second pass: n=%d err=%v", n2, err)
	}
}

// The shapes that must NOT resolve: an answered tail, a history with no tool calls at all, and a
// gap with other messages behind it — compaction's surgery, not a dead run's.
func TestResolveDanglingSkipsCleanHistories(t *testing.T) {
	h := newHarness(t)
	noop := func(Msg) error { return nil }

	// answered: every call has its result
	_, history := seedSession(t, h, userMsg("go"), assistantCalls("a", "b"), toolRes("a", "one"), toolRes("b", "two"))
	if n, _ := h.e.resolveDangling(history, noop); n != 0 {
		t.Fatalf("answered tail resolved %d", n)
	}

	// no tool calls anywhere
	_, history = seedSession(t, h, userMsg("hi"), Msg{Message: llm.Message{Role: "assistant", Content: "hello"}, Provenance: "agent"})
	if n, _ := h.e.resolveDangling(history, noop); n != 0 {
		t.Fatalf("call-less history resolved %d", n)
	}

	// a gap with a user message behind it: not a dead run's — leave it to compaction
	_, history = seedSession(t, h, userMsg("go"), assistantCalls("a"), toolRes("a", "one"), userMsg("next"))
	if n, _ := h.e.resolveDangling(history, noop); n != 0 {
		t.Fatalf("compacted gap resolved %d", n)
	}

	// nothing answered: every call resolves
	_, history = seedSession(t, h, userMsg("go"), assistantCalls("a", "b"))
	if n, _ := h.e.resolveDangling(history, noop); n != 2 {
		t.Fatalf("dead tail resolved %d, want 2", n)
	}
}

// End to end: the next run over a dead session sees the resolved result in its first model call —
// the model is told the call happened with an unknown outcome instead of finding dangling tool_use.
func TestDanglingResolvedBeforeTheNextRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []Msg{userMsg("fetch two pages"), assistantCalls("a", "b"), toolRes("a", "page one")} {
		if _, err := h.e.Sessions.Append(ctx, sess.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "continue", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	var asked string
	h.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "interrupted") {
				asked = c
			}
		}
		return testutil.Reply{Content: "Both pages are in."}
	}
	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "continue", Provenance: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Both pages are in." {
		t.Fatalf("res.Text=%q", res.Text)
	}
	if !strings.Contains(asked, "check the state before repeating") {
		t.Fatalf("the model never saw the resolved result: %q", asked)
	}
	// and the resolution is durable: the session's tail carries it, before the new input and the
	// final answer that follows
	got, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 || got[3].ToolCallID != "b" || !strings.Contains(got[3].Content, "interrupted") {
		t.Fatalf("the resolved result is not durable: %+v", got[3:])
	}
}
