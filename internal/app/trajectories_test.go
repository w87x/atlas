package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"atlas/internal/agent"
	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// trajLine is the wire shape the export must keep: one JSON object per line, chat-format
// messages underneath. Decoded separately from the writer's types so the test proves the
// round-trip, not a tautology.
type trajLine struct {
	Messages []struct {
		Role       string `json:"role"`
		Content    string `json:"content"`
		ToolCallID string `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
}

// fixtureTask creates a finished task whose session holds the given messages, and returns it.
func fixtureTask(t *testing.T, a *App, status, input, result string, msgs []agent.Msg) tasks.Task {
	t.Helper()
	ctx := context.Background()
	sess, err := a.Sessions.Create(ctx, "Atlas", "task", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: "Atlas",
		Title: "fixture", Input: input, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if _, err := a.Sessions.Append(ctx, sess.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Tasks.Finish(ctx, task.ID, status, result, "", "", false); err != nil {
		t.Fatal(err)
	}
	task, err = a.Tasks.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestTrajectoriesJSONL(t *testing.T) {
	d := testutil.DB(t)
	a := &App{DB: d, Sessions: agent.NewSessionStore(d.Pool), Tasks: tasks.NewStore(d.Pool)}

	// a real run: input, one tool round-trip, and the final answer (which is also the task's
	// result, so it must not be emitted twice)
	fixtureTask(t, a, tasks.Done, "What is the weather in Lisbon?", "It is sunny and 24 degrees.",
		[]agent.Msg{
			{Message: llm.Message{Role: "user", Content: "What is the weather in Lisbon?"}, Provenance: "user"},
			{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "call_1", Name: "web_search", Arguments: `{"query":"weather Lisbon"}`},
			}}, Provenance: "agent"},
			{Message: llm.Message{Role: "tool", Content: `{"forecast":"sunny","high":24}`, ToolCallID: "call_1", Name: "web_search"}, Provenance: "web", Tainted: true},
			{Message: llm.Message{Role: "assistant", Content: "It is sunny and 24 degrees."}, Provenance: "agent"},
		})
	// a failed run whose answer differs from its result: the result becomes the final message
	fixtureTask(t, a, tasks.Failed, "Fix the printer", "The printer stayed offline.",
		[]agent.Msg{
			{Message: llm.Message{Role: "user", Content: "Fix the printer"}, Provenance: "user"},
			{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "call_9", Name: "code_shell", Arguments: `{"cmd":"lpstat -p"}`},
			}}, Provenance: "agent"},
			{Message: llm.Message{Role: "tool", Content: "printer is idle", ToolCallID: "call_9", Name: "code_shell"}, Provenance: "tool"},
			{Message: llm.Message{Role: "assistant", Content: "Trying again."}, Provenance: "agent"},
		})
	// no session messages: an empty transcript is skipped
	fixtureTask(t, a, tasks.Done, "Say hi", "hi", nil)
	// every message tainted: nothing trusted anchors the run, so it is skipped
	fixtureTask(t, a, tasks.Done, "Summarize this mail", " summarized",
		[]agent.Msg{
			{Message: llm.Message{Role: "user", Content: "Summarize this mail"}, Provenance: "telegram", Tainted: true},
			{Message: llm.Message{Role: "assistant", Content: " summarized"}, Provenance: "agent", Tainted: true},
		})

	parse := func(out string) []trajLine {
		var lines []trajLine
		dec := json.NewDecoder(strings.NewReader(out))
		for {
			var l trajLine
			if err := dec.Decode(&l); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("each line must be one JSON object: %v", err)
			}
			lines = append(lines, l)
		}
		return lines
	}

	// default filter: done tasks only, so only the first fixture survives
	out, err := a.Trajectories(context.Background(), TrajectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	lines := parse(out)
	if len(lines) != 1 {
		t.Fatalf("want 1 trajectory (done, non-empty, untainted), got %d", len(lines))
	}
	m := lines[0].Messages
	if len(m) != 4 {
		t.Fatalf("want user / assistant(tool_calls) / tool / assistant, got %d messages: %+v", len(m), m)
	}
	if m[0].Role != "user" || m[0].Content != "What is the weather in Lisbon?" {
		t.Fatalf("the task input must be the first user message: %+v", m[0])
	}
	if m[1].Role != "assistant" || len(m[1].ToolCalls) != 1 {
		t.Fatalf("assistant turn must carry its tool call: %+v", m[1])
	}
	tc := m[1].ToolCalls[0]
	if tc.ID != "call_1" || tc.Type != "function" || tc.Function.Name != "web_search" || tc.Function.Arguments != `{"query":"weather Lisbon"}` {
		t.Fatalf("tool_calls must round-trip in OpenAI shape: %+v", tc)
	}
	if m[2].Role != "tool" || m[2].ToolCallID != "call_1" || m[2].Content != `{"forecast":"sunny","high":24}` {
		t.Fatalf("tool result must be a tool message bound by tool_call_id: %+v", m[2])
	}
	if m[3].Role != "assistant" || m[3].Content != "It is sunny and 24 degrees." {
		t.Fatalf("final answer must close the trajectory once (not duplicated by the task result): %+v", m[3])
	}

	// status all: done + failed; the failed run's result is appended because the session's last
	// answer differs
	out, err = a.Trajectories(context.Background(), TrajectoryFilter{Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if lines = parse(out); len(lines) != 2 {
		t.Fatalf("want 2 trajectories with status all, got %d", len(lines))
	}
	m = lines[1].Messages
	if m[0].Content != "Fix the printer" || m[len(m)-1].Role != "assistant" || m[len(m)-1].Content != "The printer stayed offline." {
		t.Fatalf("failed run: input first, task result last: %+v", m)
	}
	if m[2].Role != "tool" || m[2].ToolCallID != "call_9" {
		t.Fatalf("failed run tool result must round-trip: %+v", m[2])
	}

	// unknown status is refused, not silently treated as done
	if _, err := a.Trajectories(context.Background(), TrajectoryFilter{Status: "queued"}); err == nil {
		t.Fatal("an unknown status must be an error")
	}
}

func TestTrajectoriesStripsSecrets(t *testing.T) {
	d := testutil.DB(t)
	a := &App{DB: d, Sessions: agent.NewSessionStore(d.Pool), Tasks: tasks.NewStore(d.Pool)}
	ctx := context.Background()

	fixtureTask(t, a, tasks.Done, "Check my account", "Done.",
		[]agent.Msg{
			{Message: llm.Message{Role: "user", Content: "Check my account"}, Provenance: "user"},
			{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "call_s", Name: "http_get", Arguments: fmt.Sprintf(`{"url":"https://x.dev?a=%s"}`, strings.Repeat("sk-abcdefghij", 3))},
			}}, Provenance: "agent"},
			{Message: llm.Message{Role: "tool", Content: "password: supersecret99", ToolCallID: "call_s", Name: "http_get"}, Provenance: "web"},
			{Message: llm.Message{Role: "assistant", Content: "Done."}, Provenance: "agent"},
		})

	out, err := a.Trajectories(ctx, TrajectoryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "sk-abcdefghij") || strings.Contains(out, "supersecret99") {
		t.Fatalf("credentials must be scrubbed from the export:\n%s", out)
	}
	if !strings.Contains(out, "[removed: an API key]") || !strings.Contains(out, "[removed: a credential]") {
		t.Fatalf("redaction markers must appear instead:\n%s", out)
	}
}
