package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

func fixtureTool(t *testing.T, h *harness, name string) {
	t.Helper()
	h.e.Tools.Register(&tools.Tool{
		Name: name, Category: "test", Risk: tools.RiskRead,
		Description: "test fixture: returns ok",
		Params:      tools.Obj("x", tools.Str("x", "ignored")),
		Run:         func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) { return "ok", nil },
	})
}

// A web-chat run's progress line that rides along with a tool call must land in the chat log once as a
// dimmed interim message, and the final no-tool answer as a regular message.
func TestRunPostsInterimAndFinalInOrder(t *testing.T) {
	h := newHarness(t)
	fixtureTool(t, h, "ping_step")
	h.fake.Script = []testutil.Reply{
		{Content: "Step one: pinging.", Tools: []llm.ToolCall{{ID: "call_1", Name: "ping_step", Arguments: "{}"}}},
		{Content: "The answer is 42."},
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "get 42", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "get 42", Provenance: "user",
		Interactive: true, Channel: "web", Topic: ""}
	res, err := h.e.Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	hist, err := h.e.ChatHistory(ctx, "web", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var interim int
	for _, m := range hist {
		if m.Role != "agent" {
			continue
		}
		if m.Interim {
			if strings.Contains(m.Text, "Step one") {
				interim++
			} else {
				t.Errorf("unexpected interim: %q", m.Text)
			}
		}
	}
	if interim != 1 {
		t.Fatalf("want exactly the tool-call narration as interim, got %d in %+v", interim, hist)
	}
	// the final answer rides back in the RunResult — chatLoop is what posts it as a regular message
	if !strings.Contains(res.Text, "42") {
		t.Fatalf("final answer lost: %q", res.Text)
	}
}

// Non-web runs (no channel — a delegated subtask, a background task) must not post interims anywhere,
// even when the model narrates before its tool call.
func TestInterimSilentOutsideWebChat(t *testing.T) {
	h := newHarness(t)
	fixtureTool(t, h, "ping_step2")
	h.fake.Script = []testutil.Reply{
		{Content: "Working on it.", Tools: []llm.ToolCall{{ID: "call_1", Name: "ping_step2", Arguments: "{}"}}},
		{Content: "Done, 42."},
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "get 42", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "get 42", Provenance: "user"}
	if _, err := h.e.Run(ctx, spec); err != nil {
		t.Fatal(err)
	}
	hist, err := h.e.ChatHistory(ctx, "web", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range hist {
		if m.Role == "agent" && m.Interim {
			t.Fatalf("non-web run must not post interims, got %q", m.Text)
		}
	}
}

// A Telegram chat has no live view: its interims are both logged (the web view of the chat shows the
// same dimmed lines as a web chat's) and pushed through RunSpec.Narrate as they happen — without the
// push, a phone is silence from the typing indicator to the final answer.
func TestTelegramInterimLoggedAndNarrated(t *testing.T) {
	h := newHarness(t)
	fixtureTool(t, h, "ping_step3")
	h.fake.Script = []testutil.Reply{
		{Content: "Step one: pinging.", Tools: []llm.ToolCall{{ID: "call_1", Name: "ping_step3", Arguments: "{}"}}},
		{Content: "The answer is 42."},
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "get 42", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	var narrated []string
	spec := RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "get 42", Provenance: "user",
		Interactive: true, Channel: "telegram", Topic: "",
		Narrate: func(agent, text string) { narrated = append(narrated, agent+"/"+text) }}
	res, err := h.e.Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(narrated) != 1 || narrated[0] != AtlasName+"/Step one: pinging." {
		t.Fatalf("the tool-call narration must be pushed once, got %v", narrated)
	}
	if !strings.Contains(res.Text, "42") {
		t.Fatalf("final answer lost: %q", res.Text)
	}
	hist, err := h.e.ChatHistory(ctx, "telegram", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	interim := 0
	for _, m := range hist {
		if m.Interim && m.Role == "agent" {
			if strings.Contains(m.Text, "Step one") {
				interim++
			} else {
				t.Errorf("unexpected interim: %q", m.Text)
			}
		}
	}
	if interim != 1 {
		t.Fatalf("the telegram chat's log must keep the interim line, got %d", interim)
	}
}

// A Narrate-less telegram run (the user turned interims off) stays silent on the push channel but
// still logs nothing misleading — the chat behaves exactly as before the feature existed.
func TestTelegramInterimOffStaysSilent(t *testing.T) {
	h := newHarness(t)
	fixtureTool(t, h, "ping_step4")
	h.fake.Script = []testutil.Reply{
		{Content: "Step one: pinging.", Tools: []llm.ToolCall{{ID: "call_1", Name: "ping_step4", Arguments: "{}"}}},
		{Content: "The answer is 42."},
	}
	ctx := context.Background()
	sess, _ := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "get 42", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	spec := RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "get 42", Provenance: "user",
		Interactive: true, Channel: "telegram", Topic: ""}
	if _, err := h.e.Run(ctx, spec); err != nil {
		t.Fatal(err)
	}
	hist, err := h.e.ChatHistory(ctx, "telegram", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range hist {
		if m.Interim {
			t.Fatalf("no narrator, no interims — the chat must stay as quiet as before, got %q", m.Text)
		}
	}
}
