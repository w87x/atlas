package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// The recovery under test: a provider that does not parse its own chat template delivers the
// model tool call as reply text — marker runes around a JSON body, an XML wrapper, a bare JSON
// object. The written call must come back as a real ToolCall (ID unique, name registered, args
// passed through unrepaired for execTools salvage), and the narration that stays behind must be
// free of every marker and wrapper.
func newWrittenEngine(t *testing.T) *Engine {
	t.Helper()
	reg := tools.NewRegistry(nil)
	reg.Register(&tools.Tool{Name: "web_fetch", Description: "test", Category: "t", Risk: tools.RiskRead, Auto: true,
		Run: func(context.Context, *tools.Env, json.RawMessage) (string, error) { return "", nil }})
	reg.Register(&tools.Tool{Name: "web_search", Description: "test", Category: "t", Risk: tools.RiskRead, Auto: true,
		Run: func(context.Context, *tools.Env, json.RawMessage) (string, error) { return "", nil }})
	return &Engine{Deps: Deps{Tools: reg}}
}

func TestWrittenToolCallsRecovered(t *testing.T) {
	e := newWrittenEngine(t)
	open, close := "\uE101", "\uE102" // runes a template leaks when the server renders its special tokens literally

	cases := []struct {
		name         string
		text         string
		wantCalls    []string // expected call names, in order
		wantStripped string   // the narration that stays behind
		wantUnparsed string   // a written call naming an unregistered tool
	}{
		{"marker pair around one call",
			open + "\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n" + close,
			[]string{"web_fetch"}, "", ""},
		{"marker pair with narration around it",
			"Fetching that now.\n" + open + "\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n" + close,
			[]string{"web_fetch"}, "Fetching that now.", ""},
		{"one JSON call per line inside the markers",
			open + "\n" + "{\"name\": \"web_search\", \"arguments\": {\"query\": \"a\"}}\n" + "{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://b\"}}\n" + close,
			[]string{"web_search", "web_fetch"}, "", ""},
		{"cut stream: opening marker, no closing one",
			"Let me check.\n" + open + "\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}",
			[]string{"web_fetch"}, "Let me check.", ""},
		{"XML wrapper, paired",
			"Sure.\n<tool_calls>\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n</tool_calls>",
			[]string{"web_fetch"}, "Sure.", ""},
		{"XML wrapper, unclosed at the end",
			"One moment.\n<tool_calls>\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}",
			[]string{"web_fetch"}, "One moment.", ""},
		{"function_call variant",
			"<function_calls>{\"name\": \"web_search\", \"parameters\": {\"query\": \"a\"}}</function_calls>",
			[]string{"web_search"}, "", ""},
		{"whole-body JSON call",
			"{\"name\": \"web_fetch\", \"input\": {\"url\": \"https://x\"}}",
			[]string{"web_fetch"}, "", ""},
		{"fenced example is documentation, not a call",
			"Here is what a call looks like:\n\n```\n<tool_calls>\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n</tool_calls>\n```\n\nBut I did not run it.",
			nil, "Here is what a call looks like:\n\n```\n<tool_calls>\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n</tool_calls>\n```\n\nBut I did not run it.", ""},
		{"unregistered name comes back as unparsed",
			open + "\n{\"name\": \"not_a_tool\", \"arguments\": {}}\n" + close,
			nil, "", "not_a_tool"},
		{"invoke element with parameter children",
			"Sure.\n<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>\n</invoke>",
			[]string{"web_fetch"}, "Sure.", ""},
		{"invoke inside a wrapper is recovered once, not twice",
			"<tool_calls>\n<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>\n</invoke>\n</tool_calls>",
			[]string{"web_fetch"}, "", ""},
		{"function_name with a parameters block",
			"<function_calls>\n<function_name>web_search</function_name>\n<parameters>{\"query\": \"a\"}</parameters>\n</function_calls>",
			[]string{"web_search"}, "", ""},
		{"unclosed invoke runs to the end",
			"One moment.\n<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>",
			[]string{"web_fetch"}, "One moment.", ""},
		{"unregistered name in an invoke comes back as unparsed",
			"<invoke name=\"not_a_tool\">\n<parameter name=\"x\">1</parameter>\n</invoke>",
			nil, "", "not_a_tool"},
		{"a wrapper around an unrecoverable call-shaped body is not dropped silently",
			"<tool_calls>doing <something strange> here</tool_calls>",
			nil, "", "doing <something strange> here"},
		{"numeric parameter keeps its type",
			"<invoke name=\"web_search\">\n<parameter name=\"limit\">3</parameter>\n</invoke>",
			[]string{"web_search"}, "", ""},
		{"clean prose is untouched",
			"An ordinary answer with no calls in it at all.",
			nil, "An ordinary answer with no calls in it at all.", ""},
		{"stray marker rune is stripped, not swallowed",
			"An answer with one stray rune here" + open + " and the rest of the sentence after it.",
			nil, "An answer with one stray rune here and the rest of the sentence after it.", ""},
	}
	for _, tc := range cases {
		calls, stripped, unparsed := e.writtenToolCalls(tc.text)
		if len(calls) != len(tc.wantCalls) {
			t.Errorf("%s: recovered %d calls, want %d (%+v)", tc.name, len(calls), len(tc.wantCalls), calls)
			continue
		}
		seen := map[string]bool{}
		for i, c := range calls {
			if c.Name != tc.wantCalls[i] {
				t.Errorf("%s: call %d = %q, want %q", tc.name, i, c.Name, tc.wantCalls[i])
			}
			if seen[c.ID] {
				t.Errorf("%s: duplicate call ID %q", tc.name, c.ID)
			}
			seen[c.ID] = true
			if !validToolArguments(c.Arguments) && c.Arguments != "{}" {
				t.Errorf("%s: call %q args not a JSON object: %s", tc.name, c.Name, c.Arguments)
			}
		}
		if stripped != tc.wantStripped {
			t.Errorf("%s: stripped = %q, want %q", tc.name, stripped, tc.wantStripped)
		}
		if unparsed != tc.wantUnparsed {
			t.Errorf("%s: unparsed = %q, want %q", tc.name, unparsed, tc.wantUnparsed)
		}
	}
}

// When real calls ride along, the written echo of them must be scrubbed without being executed —
// recovering it would run every call twice.
func TestScrubWrittenCallsOnlyStrips(t *testing.T) {
	e := newWrittenEngine(t)
	open, close := "\uE101", "\uE102"
	text := "Fetching now.\n" + open + "\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n" + close
	if got := e.scrubWrittenCalls(text); got != "Fetching now." {
		t.Errorf("scrubWrittenCalls = %q, want the narration only", got)
	}
	// The XML family scrubs too: a written echo of a real call is noise, never re-executed.
	xml := "Fetching now.\n<tool_calls>\n<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>\n</invoke>\n</tool_calls>"
	if got := e.scrubWrittenCalls(xml); got != "Fetching now." {
		t.Errorf("scrubWrittenCalls = %q, want the narration only", got)
	}
}

// The bare pseudo shapes stay detected for the nudge path: recovery owns the marker-wrapped and
// XML shapes, pseudoToolCall owns the bare ones, and the two must not double-fire.
func TestPseudoToolCallStillDetectsBareShapes(t *testing.T) {
	e := newWrittenEngine(t)
	if got := e.pseudoToolCall("web_fetch(url=\"https://x\")"); got != "web_fetch" {
		t.Errorf("bare line pseudo shape no longer detected: %q", got)
	}
	if got := e.pseudoToolCall("[Tool: web_search] done"); got != "web_search" {
		t.Errorf("bare marker pseudo shape no longer detected: %q", got)
	}
	if got := e.pseudoToolCall("An ordinary answer with no calls in it at all."); got != "" {
		t.Errorf("clean prose matched as a pseudo call: %q", got)
	}
}

// A recovered call must carry an ID: the tool result pairs with its call by ID in the message
// history, and the narration must not leak the call or its markers.
func TestRecoveredCallHasIDAndCleanNarration(t *testing.T) {
	e := newWrittenEngine(t)
	open, close := "\uE101", "\uE102"
	text := "Fetching that now.\n" + open + "\n{\"name\": \"web_fetch\", \"arguments\": {\"url\": \"https://x\"}}\n" + close
	calls, stripped, unparsed := e.writtenToolCalls(text)
	if len(calls) != 1 || calls[0].Name != "web_fetch" {
		t.Fatalf("expected one web_fetch call, got %+v", calls)
	}
	if calls[0].ID == "" {
		t.Error("recovered call has no ID: the tool result cannot pair with it")
	}
	if strings.Contains(stripped, "web_fetch") || strings.Contains(stripped, open) || strings.Contains(stripped, close) {
		t.Errorf("narration still carries the call: %q", stripped)
	}
	if unparsed != "" {
		t.Errorf("unparsed = %q, want none", unparsed)
	}
}

// XML parameter values must arrive typed — a numeric or boolean parameter quoted as a string
// fails validation downstream — and entity escapes must be decoded so a value round-trips.
func TestXMLCallArgsTypedAndUnescaped(t *testing.T) {
	e := newWrittenEngine(t)
	text := "<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x?a=1&amp;b=2</parameter>\n<parameter name=\"depth\">2</parameter>\n<parameter name=\"follow\">true</parameter>\n</invoke>"
	calls, _, _ := e.writtenToolCalls(text)
	if len(calls) != 1 || calls[0].Name != "web_fetch" {
		t.Fatalf("expected one web_fetch call, got %+v", calls)
	}
	var args struct {
		URL    string `json:"url"`
		Depth  int    `json:"depth"`
		Follow bool   `json:"follow"`
	}
	if err := json.Unmarshal([]byte(calls[0].Arguments), &args); err != nil {
		t.Fatalf("arguments not typed JSON: %v (%s)", err, calls[0].Arguments)
	}
	if args.URL != "https://x?a=1&b=2" {
		t.Errorf("entity escape not decoded: %q", args.URL)
	}
	if args.Depth != 2 {
		t.Errorf("numeric parameter arrived as a string: %s", calls[0].Arguments)
	}
	if !args.Follow {
		t.Errorf("boolean parameter arrived as a string: %s", calls[0].Arguments)
	}
}

// A server that does not parse its chat template can park the whole reply — the tool call
// included — in the reasoning channel: an unclosed think tag the splitter routes there, or a
// reasoning_content field rendered as text. The call living only there must still run, and
// the XML must not come back out as the final answer through the reasoning fallback.
func TestRecoverWrittenFromReasoning(t *testing.T) {
	e := newWrittenEngine(t)

	// the reply lived entirely in the reasoning channel: the call is recovered, and the
	// scrubbed narration becomes the content so the reasoning fallback never shows raw XML
	reasoning := "Let me fetch that.\n<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>\n</invoke>"
	calls, content, outReasoning, unparsed := e.recoverWritten("", reasoning)
	if len(calls) != 1 || calls[0].Name != "web_fetch" {
		t.Fatalf("expected one web_fetch call from the reasoning channel, got %+v", calls)
	}
	if content != "Let me fetch that." {
		t.Errorf("content = %q, want the narration promoted from reasoning", content)
	}
	if outReasoning != "Let me fetch that." {
		t.Errorf("reasoning = %q, want the call scrubbed out of it", outReasoning)
	}
	if unparsed != "" {
		t.Errorf("unparsed = %q, want none", unparsed)
	}

	// the call in reasoning, narration in content: both keep their roles, both scrubbed
	calls, content, outReasoning, _ = e.recoverWritten("Fetching it now.", reasoning)
	if len(calls) != 1 || calls[0].Name != "web_fetch" {
		t.Fatalf("expected one web_fetch call from the reasoning channel, got %+v", calls)
	}
	if content != "Fetching it now." {
		t.Errorf("content = %q, want the original narration untouched", content)
	}

	// the call in content: the reasoning channel is not scanned at all
	calls, content, outReasoning, _ = e.recoverWritten("<invoke name=\"web_fetch\">\n<parameter name=\"url\">https://x</parameter>\n</invoke>", "ordinary thinking about the task")
	if len(calls) != 1 || calls[0].Name != "web_fetch" {
		t.Fatalf("expected one web_fetch call from content, got %+v", calls)
	}
	if outReasoning != "ordinary thinking about the task" {
		t.Errorf("reasoning = %q, want it untouched when content carried the call", outReasoning)
	}

	// nothing written anywhere: both channels come back byte-identical
	calls, content, outReasoning, unparsed = e.recoverWritten("Just an answer.", "Just thinking.")
	if calls != nil || content != "Just an answer." || outReasoning != "Just thinking." || unparsed != "" {
		t.Errorf("clean reply was altered: calls=%+v content=%q reasoning=%q unparsed=%q", calls, content, outReasoning, unparsed)
	}
}
