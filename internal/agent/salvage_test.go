package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tools"
)

var salvageParams = tools.Obj("path", tools.Str("path", "the path"), tools.Int("limit", "max rows"))

// salvageTool tracks the raw argument batches a registered tool received.
type salvageTool struct {
	reg  *tools.Registry
	name string
	mu   sync.Mutex
	raws []string
}

func newSalvageTool(t *testing.T, name string, risk tools.Risk, params json.RawMessage) *salvageTool {
	t.Helper()
	s := &salvageTool{reg: tools.NewRegistry(nil), name: name}
	s.reg.Register(&tools.Tool{
		Name: name, Description: name, Params: params, Risk: risk, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.raws = append(s.raws, string(raw))
			return "ok:" + name, nil
		},
	})
	return s
}

func (s *salvageTool) executions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.raws)
}

func (s *salvageTool) lastRaw() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.raws) == 0 {
		return ""
	}
	return s.raws[len(s.raws)-1]
}

// execSalvage runs one tool call through the runner's argument path with an event tap.
func execSalvage(t *testing.T, s *salvageTool, args string) (res toolResult, events []map[string]any) {
	t.Helper()
	var evs []map[string]any
	e := NewEngine(Deps{Tools: s.reg, Emit: func(kind string, data any) {
		if kind == "run.tool" {
			evs = append(evs, data.(map[string]any))
		}
	}})
	res = e.execOne(context.Background(), &activeRun{}, &tools.Env{Agent: AtlasName}, llm.ToolCall{Name: s.name, Arguments: args}, false, &loopGuard{}, false)
	return res, evs
}

func repairedEvent(events []map[string]any) bool {
	for _, ev := range events {
		if v, ok := ev["repaired"].(bool); ok && v {
			return true
		}
	}
	return false
}

func TestSalvageRepairsMalformedArguments(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		wantRaw  string
		wantNote string
	}{
		{name: "trailing commas", args: `{"path": "/x",}`, wantRaw: `{"path":"/x"}`},
		{name: "single quotes", args: `{'path': '/x'}`, wantRaw: `{"path":"/x"}`},
		{name: "smart quotes", args: "{\"path\": “/x”}", wantRaw: `{"path":"/x"}`},
		{name: "trailing comma in nested array", args: `{"path": "/x", "limit": [1,2,],}`, wantRaw: `{"limit":[1,2],"path":"/x"}`},
		{name: "fence around the object", args: "```json\n{'path': '/x'}\n```", wantRaw: `{"path":"/x"}`},
		{name: "fuzzy key", args: `{'pth': '/data/a.txt'}`, wantRaw: `{"path":"/data/a.txt"}`, wantNote: "pth→path"},
		{name: "fuzzy key, case only", args: `{"Path": "/x",}`, wantRaw: `{"path":"/x"}`, wantNote: "Path→path"},
		{name: "quoted value kept as-is", args: `{'limit': '3',}`, wantRaw: `{"limit":"3"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSalvageTool(t, "read_tool", tools.RiskRead, salvageParams)
			res, events := execSalvage(t, s, tc.args)
			if n := s.executions(); n != 1 {
				t.Fatalf("expected exactly one execution after repair, got %d (result %q)", n, res.text)
			}
			if s.lastRaw() != tc.wantRaw {
				t.Fatalf("tool received %q, want %q", s.lastRaw(), tc.wantRaw)
			}
			if !repairedEvent(events) {
				t.Fatalf("run.tool events must carry the repaired marker: %+v", events)
			}
			if !strings.Contains(res.text, "ok:read_tool") {
				t.Fatalf("the repaired call must reach the tool: %q", res.text)
			}
			if !strings.Contains(res.text, "note: malformed arguments were repaired automatically") {
				t.Fatalf("the result must explain the repair: %q", res.text)
			}
			if tc.wantNote != "" && !strings.Contains(res.text, tc.wantNote) {
				t.Fatalf("the note must mention %q: %q", tc.wantNote, res.text)
			}
		})
	}
}

// TestRepairNotReplay mirrors the facet discipline: a fuzzy-args call is repaired once, reaches the
// tool with corrected arguments, and executes exactly once — there is no second attempt anywhere.
func TestRepairNotReplay(t *testing.T) {
	s := newSalvageTool(t, "read_tool", tools.RiskRead, salvageParams)
	res, _ := execSalvage(t, s, `{'pth': '/data/a.txt'}`)
	if s.executions() != 1 {
		t.Fatalf("a repaired fuzzy call must execute exactly once, got %d", s.executions())
	}
	if s.lastRaw() != `{"path":"/data/a.txt"}` {
		t.Fatalf("the tool must receive corrected arguments, got %q", s.lastRaw())
	}
	if !strings.Contains(res.text, "renamed pth→path") {
		t.Fatalf("the repair must be reported to the model, got %q", res.text)
	}
}

func TestSalvageRefusedForRiskyToolsWhenSemanticsWouldChange(t *testing.T) {
	refusals := []struct {
		name string
		risk tools.Risk
		args string
	}{
		{name: "write refuses fuzzy rename", risk: tools.RiskWrite, args: `{'pth': '/x'}`},
		{name: "write refuses unknown key", risk: tools.RiskWrite, args: `{'path': '/x', 'forceh': true}`},
		{name: "exec refuses fuzzy rename", risk: tools.RiskExec, args: `{'pth': '/x'}`},
		{name: "exec refuses unknown key", risk: tools.RiskExec, args: `{'path': '/x', 'forceh': true}`},
		{name: "write refuses unrepairable", risk: tools.RiskWrite, args: `{"path":`},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			s := newSalvageTool(t, "risky_tool", tc.risk, salvageParams)
			res, events := execSalvage(t, s, tc.args)
			if s.executions() != 0 {
				t.Fatalf("a refused salvage must never execute, executed %d", s.executions())
			}
			if !strings.Contains(res.text, "arguments must be a valid JSON object") {
				t.Fatalf("refusal must return the original typed error, got %q", res.text)
			}
			if repairedEvent(events) {
				t.Fatal("a refused call must not carry the repaired marker")
			}
		})
	}
}

func TestSalvageAllowsRiskyPureSyntaxFixes(t *testing.T) {
	for _, risk := range []tools.Risk{tools.RiskWrite, tools.RiskExec} {
		for _, args := range []string{`{"path": "/x",}`, `{'path': '/x'}`} {
			s := newSalvageTool(t, "risky_tool", risk, salvageParams)
			res, events := execSalvage(t, s, args)
			if s.executions() != 1 {
				t.Fatalf("pure syntax repair must execute exactly once, got %d (result %q)", s.executions(), res.text)
			}
			if s.lastRaw() != `{"path":"/x"}` {
				t.Fatalf("tool received %q, want {\"path\":\"/x\"}", s.lastRaw())
			}
			if !repairedEvent(events) {
				t.Fatal("the repaired marker must be set")
			}
		}
	}
}

func TestUnsalvageableArgumentsReturnTypedError(t *testing.T) {
	for _, args := range []string{`{"path":`, `not json at all`, `[1,2]`, `null`, `{"path"}`} {
		s := newSalvageTool(t, "read_tool", tools.RiskRead, salvageParams)
		res, events := execSalvage(t, s, args)
		if s.executions() != 0 {
			t.Fatalf("garbage arguments must not execute, did %d times", s.executions())
		}
		if !strings.Contains(res.text, "arguments must be a valid JSON object") {
			t.Fatalf("expected the typed invalid-arguments error for %q, got %q", args, res.text)
		}
		if repairedEvent(events) {
			t.Fatal("unrepaired calls must not carry the marker")
		}
	}
}

func TestUnknownParamsLinterWarnsWithoutFailing(t *testing.T) {
	s := newSalvageTool(t, "read_tool", tools.RiskRead, salvageParams)
	res, events := execSalvage(t, s, `{"path": "/x", "temo": 3}`)
	if s.executions() != 1 {
		t.Fatalf("unknown params must not fail the call, executed %d", s.executions())
	}
	if s.lastRaw() != `{"path": "/x", "temo": 3}` {
		t.Fatalf("the linter must not rewrite the arguments, got %q", s.lastRaw())
	}
	if !strings.Contains(res.text, "note: ignored unknown param(s): temo") {
		t.Fatalf("the result must carry the lint note, got %q", res.text)
	}
	if repairedEvent(events) {
		t.Fatal("a lint-only call is not repaired")
	}
}

func TestSalvageToolArgumentsUnits(t *testing.T) {
	read := &tools.Tool{Name: "r", Risk: tools.RiskRead, Params: salvageParams}
	write := &tools.Tool{Name: "w", Risk: tools.RiskWrite, Params: salvageParams}
	noSchema := &tools.Tool{Name: "n", Risk: tools.RiskRead}

	fixed, note, ok := salvageToolArguments(read, `{'pth': '/x',}`)
	if !ok || fixed != `{"path":"/x"}` || !strings.Contains(note, "pth→path") {
		t.Fatalf("read fuzzy rename: %q %q %v", fixed, note, ok)
	}
	if _, _, ok = salvageToolArguments(write, `{'pth': '/x'}`); ok {
		t.Fatal("write must refuse a fuzzy rename")
	}
	fixed, note, ok = salvageToolArguments(noSchema, `{'a': '1'}`)
	if !ok || fixed != `{"a":"1"}` || strings.Contains(note, "ignored") {
		t.Fatalf("schemaless tools get a pure syntax repair: %q %q %v", fixed, note, ok)
	}
}
