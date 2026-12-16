package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tools"
)

func TestValidToolArguments(t *testing.T) {
	for _, tc := range []struct {
		input string
		valid bool
	}{
		{`{}`, true}, {`{"path":"/tmp/example","n":2}`, true},
		{`{"path":`, false}, {`[]`, false}, {`null`, false}, {`"text"`, false},
	} {
		if got := validToolArguments(tc.input); got != tc.valid {
			t.Errorf("validToolArguments(%q) = %v", tc.input, got)
		}
	}
}

func TestMalformedToolArgumentsAreRejectedBeforeApprovalOrExecution(t *testing.T) {
	registry := tools.NewRegistry(nil)
	called := false
	registry.Register(&tools.Tool{Name: "write_example", Risk: tools.RiskWrite, Run: func(context.Context, *tools.Env, json.RawMessage) (string, error) {
		called = true
		return "done", nil
	}})
	e := NewEngine(Deps{Tools: registry})
	res := e.execOne(context.Background(), &activeRun{}, &tools.Env{Agent: AtlasName}, llm.ToolCall{Name: "write_example", Arguments: `{"path":`}, false, &loopGuard{}, false)
	if called || !strings.Contains(res.text, "valid JSON object") {
		t.Fatalf("malformed call was not rejected clearly: called=%v result=%q", called, res.text)
	}
}

// pseudoToolCall: code samples are not calls. A fenced block or inline span showing a tool call is
// documentation ("you would call it like this"), and treating it as a pseudo-call hijacks a
// legitimate answer into the nudge loop — which ends as a loop-detection abort when the model
// keeps rewriting the same sample, the exact failure seen in production.
func TestPseudoToolCallIgnoresCode(t *testing.T) {
	reg := tools.NewRegistry(nil)
	reg.Register(&tools.Tool{Name: "web_fetch", Description: "test", Category: "t", Risk: tools.RiskRead, Auto: true,
		Run: func(context.Context, *tools.Env, json.RawMessage) (string, error) { return "", nil }})
	e := &Engine{Deps: Deps{Tools: reg}}

	cases := []struct {
		name, text, want string
	}{
		{"fenced call", "Here is how:\n\n```\nweb_fetch(url=\"https://x\")\n```\n\nThat fetches it.", ""},
		{"fenced with language", "```go\nweb_fetch()\n```", ""},
		{"inline span", "you would run `web_fetch(...)` yourself", ""},
		{"tilde fence", "~~~\nweb_fetch()\n~~~", ""},
		{"bare marker", "[Tool: web_fetch] done", "web_fetch"},
		{"bare line call", "web_fetch(url=\"https://x\")", "web_fetch"},
		{"json body call", `{"name": "web_fetch", "arguments": {"url": "https://x"}}`, "web_fetch"},
		{"json body other tool", `{"name": "nope", "arguments": {}}`, ""},
		{"not json object", "plain prose answer with no calls in it at all", ""},
	}
	for _, tc := range cases {
		if got := e.pseudoToolCall(tc.text); got != tc.want {
			t.Errorf("%s: pseudoToolCall(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}
