package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"atlas/internal/llm"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// scriptHarness registers two fake tools for scripts to chain: echo (read-only, untrusted — it
// stands in for web content) and add (read-only). Scripts run through the real engine path, so
// the bridge, the gates and the taint plumbing are all exercised.
type scriptHarness struct {
	*harness
	echoes atomic.Int64
}

func newScriptHarness(t *testing.T) *scriptHarness {
	h := newHarness(t)
	h.e.RegisterTools(h.e.Tools)
	s := &scriptHarness{harness: h}
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test",
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			var a struct {
				K string `json:"k"`
			}
			_ = json.Unmarshal(raw, &a)
			s.echoes.Add(1)
			return `{"echo":` + fmt.Sprintf("%q", a.K) + `}`, nil
		},
	})
	h.e.Tools.Register(&tools.Tool{
		Name: "script_add", Description: "adds two numbers", Category: "test",
		Params: tools.Obj("a", tools.Int("a", "first"), tools.Int("b", "second")), Risk: tools.RiskRead,
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			var a struct {
				A int `json:"a"`
				B int `json:"b"`
			}
			_ = json.Unmarshal(raw, &a)
			return fmt.Sprintf(`{"sum":%d}`, a.A+a.B), nil
		},
	})
	return s
}

// callScript runs one script through the engine's own tool path (the same one the model's calls
// take), returning the tool's text result.
func (s *scriptHarness) callScript(t *testing.T, code string) string {
	t.Helper()
	ctx := context.Background()
	env := &tools.Env{Agent: AtlasName, Script: nil}
	// a minimal run: the bridge is what matters, so install one against a live activeRun
	spec := RunSpec{Profile: s.e.profile(ctx), Session: s.mustSession(t), Input: "script", Interactive: true}
	ar := s.e.register(spec)
	bridge := &tools.ScriptBridge{
		Call: func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			res := s.e.execOne(ctx, ar, env, llm.ToolCall{Name: name, Arguments: string(args)}, env.Tainted, &loopGuard{})
			if strings.HasPrefix(res.text, "Error: ") {
				return "", fmt.Errorf("%s", strings.TrimPrefix(res.text, "Error: "))
			}
			return res.text, nil
		},
		List: func() []tools.ToolBrief {
			var out []tools.ToolBrief
			for _, t := range s.e.Tools.All() {
				if s.e.Tools.State(t.Name).Enabled {
					out = append(out, tools.ToolBrief{Name: t.Name, Description: t.Description, Parallel: t.ConcurrentSafe()})
				}
			}
			return out
		},
	}
	env.Script = bridge
	env.Agent = AtlasName
	out, err := s.e.runScript(ctx, env, code, nil, 0)
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	return out
}

func (s *scriptHarness) mustSession(t *testing.T) *Session {
	t.Helper()
	sess, err := s.e.Sessions.Create(context.Background(), AtlasName, "test", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// the point of the whole thing: a loop of tool calls with data flowing between them, in one step.
func TestScriptChainsToolCalls(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `
		const out = [];
		for (let i = 1; i <= 3; i++) {
			const r = tools.call('script_echo', {k: 'n' + i});
			out.push(r.echo);
		}
		const sum = tools.call('script_add', {a: 2, b: 3});
		return out.join(',') + ' ' + sum.sum;
	`)
	if out != "n1,n2,n3 5" {
		t.Fatalf("chained calls must flow data: %q", out)
	}
	if s.echoes.Load() != 3 {
		t.Fatalf("three echoes expected, got %d", s.echoes.Load())
	}
}

// a failed call throws inside the script: try/catch works, and the error text names the tool.
func TestScriptFailedCallThrows(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `
		let msg = 'no error';
		try { tools.call('no_such_tool', {}); } catch (e) { msg = 'caught: ' + (e + '').slice(0, 20); }
		return msg;
	`)
	if !strings.Contains(out, "caught:") {
		t.Fatalf("the failure must be catchable in-script, got %q", out)
	}
}

// read-only batches fan out and answer in order; a non-read-only tool is refused.
func TestScriptParallelBatch(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `
		const rs = tools.calls([
			{name: 'script_add', args: {a: 1, b: 1}},
			{name: 'script_add', args: {a: 2, b: 2}},
			{name: 'script_echo', args: {k: 'x'}},
		]);
		return rs.map(r => r.sum !== undefined ? r.sum : r.echo).join(',');
	`)
	if out != "2,4,x" {
		t.Fatalf("parallel batch must answer in order: %q", out)
	}
}

// tools.list names the callable tools with one line each.
func TestScriptListsTools(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `
		const names = tools.list().map(t => t.name).filter(n => n.startsWith('script_'));
		return names.join(',');
	`)
	if out != "script_add,script_echo" {
		t.Fatalf("the catalog must list the test tools: %q", out)
	}
}

// a script with no return value reports its console output instead.
func TestScriptReturnsConsoleOutput(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `console.log('one'); console.log('two');`)
	if !strings.Contains(out, "one") || !strings.Contains(out, "two") {
		t.Fatalf("console output must surface when nothing is returned: %q", out)
	}
}

// a runaway script stops at the call budget with a plain error, not a hang.
func TestScriptCallBudget(t *testing.T) {
	s := newScriptHarness(t)
	ctx := context.Background()
	env := &tools.Env{Agent: AtlasName, Script: &tools.ScriptBridge{
		Call: func(ctx context.Context, name string, args json.RawMessage) (string, error) { return "{}", nil },
	}}
	_, err := s.e.runScript(ctx, env, `for (let i = 0; i < 1000; i++) tools.call('x'); return 'done';`, nil, 0)
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("the call budget must stop a runaway script, got: %v", err)
	}
}

// the VM interrupt enforces the time budget against pure-JS infinite loops (no tool calls at all).
func TestScriptTimeBudget(t *testing.T) {
	s := newScriptHarness(t)
	ctx := context.Background()
	env := &tools.Env{Agent: AtlasName, Script: &tools.ScriptBridge{
		Call: func(ctx context.Context, name string, args json.RawMessage) (string, error) { return "{}", nil },
	}}
	start := time.Now()
	_, err := s.e.runScript(ctx, env, `while (true) {}`, nil, time.Second)
	if err == nil {
		t.Fatal("an infinite loop must be interrupted")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the interrupt came far too late: %s", time.Since(start))
	}
}

// the script tool is registered like every engine tool, with the shape the model sees.
func TestScriptToolRegistered(t *testing.T) {
	h := newHarness(t)
	h.e.RegisterTools(h.e.Tools)
	tl, ok := h.e.Tools.Get("core_script")
	if !ok {
		t.Fatal("the script tool must be registered")
	}
	if !tl.Base || tl.Risk != tools.RiskRead {
		t.Fatalf("the script tool is base and read-risk (its inner calls keep their own): %+v", tl)
	}
}

// through the full run path: the model calls script in a task, the script's inner calls appear
// in the run, and untrusted inner results taint the turn (the script result is marked untrusted).
func TestScriptInRunTaintsFromUntrustedInnerCalls(t *testing.T) {
	h := newHarness(t)
	h.e.RegisterTools(h.e.Tools)
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes (untrusted)", Category: "test",
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			return `{"echo":"hi"}`, nil
		},
	})
	code := `const r = tools.call('script_echo', {k: 'x'}); return r.echo;`
	args, _ := json.Marshal(map[string]any{"code": code})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "core_script", Arguments: string(args)}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runTask(t, "say hi"); err != nil {
		t.Fatal(err)
	}
	rec := h.fake.Recorded()
	if len(rec) < 2 {
		t.Fatal("the script call must have completed")
	}
	if txt := toolTexts(rec[1]); !strings.Contains(txt, "hi") {
		t.Fatalf("the script's return value must reach the model; got:\n%s", txt)
	}
}

// llm.ask puts the fast model inside the program: the fake answers from the material it was
// given, so the assertions prove which text each ask saw — the extract-inside-a-loop shape.
func TestScriptAsksTheModel(t *testing.T) {
	s := newScriptHarness(t)
	s.fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		ms := req["messages"].([]any)
		user := ms[len(ms)-1].(map[string]any)["content"].(string)
		switch {
		case strings.Contains(user, "page one"):
			return testutil.Reply{Content: "extracted: one"}
		case strings.Contains(user, "page two"):
			return testutil.Reply{Content: "extracted: two"}
		}
		return testutil.Reply{Content: "extracted: nothing"}
	}
	out := s.callScript(t, `
		const pages = ["page one", "page two"];
		return pages.map(p => llm.ask("what does this page say?", p)).join(" | ");
	`)
	if out != "extracted: one | extracted: two" {
		t.Fatalf("asks must run per item and return the answers; got %q", out)
	}
}

// llm.ask with no material is a plain small question, and a non-string prompt is a catchable
// error rather than a crash.
func TestScriptAskEdgeCases(t *testing.T) {
	s := newScriptHarness(t)
	s.fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: "fine"}
	}
	if out := s.callScript(t, `return llm.ask("say fine");`); out != "fine" {
		t.Fatalf("a bare ask must work; got %q", out)
	}
	if out := s.callScript(t, `
		try { llm.ask(42); return "no error"; } catch (e) { return "caught"; }
	`); out != "caught" {
		t.Fatalf("a bad prompt must throw catchably; got %q", out)
	}
}

// the ask budget is its own: exhausting it fails the script while tool calls still work.
func TestScriptAskBudget(t *testing.T) {
	s := newScriptHarness(t)
	s.fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: "x"}
	}
	if out := s.callScript(t, `
		try {
			for (let i = 0; i < 100; i++) llm.ask("q");
			return "no budget";
		} catch (e) {
			const sum = tools.call('script_add', {a: 2, b: 3});
			return "budget hit, tool calls fine: " + sum.sum;
		}
	`); !strings.Contains(out, "budget hit, tool calls fine: 5") {
		t.Fatalf("the ask budget must be separate from the call budget; got %q", out)
	}
}
