package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// registerProbe adds a read tool that always fails, so a run can end with an unresolved failure on
// the books. The seed counter lets a single handler serve several runs.
func registerProbe(h *harness) *int {
	n := new(int)
	h.e.Tools.Register(&tools.Tool{Name: "test_probe", Description: "probe the widget", Base: true, Risk: tools.RiskRead,
		Params: tools.Obj("q", tools.Str("q", "query")),
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			*n++
			return "", errors.New("probe exploded")
		}})
	return n
}

// runOneTask drives one synchronous task turn and returns the result and the recorded messages.
func runOneTask(t *testing.T, h *harness, text string) (*RunResult, []Msg) {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: text, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: text, Provenance: "user"})
	if err != nil {
		t.Fatal(err)
	}
	ms, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return res, ms
}

func honestyNotes(ms []Msg) []string {
	var out []string
	for _, m := range ms {
		if m.Provenance == "system" && strings.Contains(m.Content, "Before you finish") {
			out = append(out, m.Content)
		}
	}
	return out
}

// A run about to finish over unresolved tool failures is sent back once: the note lists the tool,
// how often it failed and the error it gave, and the corrected answer comes back as the final text.
func TestUnansweredFailureGetsOneCorrectionTurn(t *testing.T) {
	h := newHarness(t)
	registerProbe(h)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		switch call {
		case 0:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "test_probe", Arguments: `{"q":"widget state"}`}}}
		case 1: // the tool result ("Error: probe exploded") is on the table; the model answers anyway
			return testutil.Reply{Content: "Everything is done and verified."}
		default: // the honesty note is on the table; the corrected answer names the failure
			return testutil.Reply{Content: "The test_probe step failed (probe exploded), so the widget state is unverified."}
		}
	}
	res, ms := runOneTask(t, h, "probe the widget and report")
	if !strings.Contains(res.Text, "unverified") {
		t.Fatalf("the corrected answer must be the final text, got: %q", res.Text)
	}
	notes := honestyNotes(ms)
	if len(notes) != 1 {
		t.Fatalf("exactly one honesty note expected, got %d", len(notes))
	}
	for _, want := range []string{"test_probe", "probe exploded", "failed 1 time"} {
		if !strings.Contains(notes[0], want) {
			t.Fatalf("the note must name %q; got:\n%s", want, notes[0])
		}
	}
}

// The pass fires at most once per run: a model that stays silent after the note is allowed to
// finish (the guard cannot keep the run hostage) — but the note went out, and only once.
func TestHonestyPassFiresOncePerRun(t *testing.T) {
	h := newHarness(t)
	registerProbe(h)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "test_probe", Arguments: `{"q":"widget state"}`}}}
		}
		return testutil.Reply{Content: "Everything is done and verified."} // silent through the note and after
	}
	res, ms := runOneTask(t, h, "probe the widget and report")
	if len(honestyNotes(ms)) != 1 {
		t.Fatalf("the pass must fire exactly once however the model answers, got %d notes", len(honestyNotes(ms)))
	}
	if strings.Contains(res.Text, "unverified") {
		t.Fatalf("the model stayed silent; its own answer must stand: %q", res.Text)
	}
}

// A final answer that already names the failing tool has done its own accounting — no note, and the
// run ends on that turn instead of burning a correction pass.
func TestAnswerThatNamesTheFailureSkipsThePass(t *testing.T) {
	h := newHarness(t)
	registerProbe(h)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "test_probe", Arguments: `{"q":"widget state"}`}}}
		}
		return testutil.Reply{Content: "test_probe failed (probe exploded), so I could not verify the widget."}
	}
	res, ms := runOneTask(t, h, "probe the widget and report")
	if len(honestyNotes(ms)) != 0 {
		t.Fatalf("an answer that names the failure needs no correction note: %v", honestyNotes(ms))
	}
	if res.Iterations != 2 {
		t.Fatalf("the run must finish on the naming turn (2 model calls), got %d", res.Iterations)
	}
	if !strings.Contains(res.Text, "could not verify") {
		t.Fatalf("the naming answer must be the final text, got: %q", res.Text)
	}
}

// A tool that fails and is later retried successfully is not an unresolved failure: a run that
// recovers its ground finishes with no note at all.
func TestRecoveredFailureNeedsNoPass(t *testing.T) {
	h := newHarness(t)
	failed := false
	h.e.Tools.Register(&tools.Tool{Name: "test_probe2", Description: "probe the widget", Base: true, Risk: tools.RiskRead,
		Params: tools.Obj("q", tools.Str("q", "query")),
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			if !failed {
				failed = true
				return "", errors.New("probe exploded")
			}
			return "widget state: nominal", nil
		}})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		switch call {
		case 0, 1: // fails once, then succeeds when the model retries it itself
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c", Name: "test_probe2", Arguments: `{"q":"widget state"}`}}}
		default:
			return testutil.Reply{Content: "Everything is done and verified."}
		}
	}
	res, ms := runOneTask(t, h, "probe the widget and report")
	if len(honestyNotes(ms)) != 0 {
		t.Fatalf("a recovered failure must not trigger the pass: %v", honestyNotes(ms))
	}
	if strings.Contains(res.Text, "unverified") {
		t.Fatalf("a recovered run needs no caveat, got: %q", res.Text)
	}
	if !strings.Contains(res.Text, "done and verified") {
		t.Fatalf("the confident answer must stand once the ground was recovered, got: %q", res.Text)
	}
}
