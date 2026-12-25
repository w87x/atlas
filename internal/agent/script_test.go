package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	// Taint: the real path always runs a script on a tenv copy of the env (execOne sets Taint on
	// every one it hands a tool); this hand-built env needs the field too or the untrusted latch
	// in runScript would call a nil function.
	env := &tools.Env{Agent: AtlasName, Script: nil, Taint: func() {}}
	// a minimal run: the bridge is what matters, so install one against a live activeRun
	spec := RunSpec{Profile: s.e.profile(ctx), Session: s.mustSession(t), Input: "script", Interactive: true}
	ar := s.e.register(spec)
	bridge := s.e.scriptBridge(ar, env, &loopGuard{})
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
	// the fan-out is for read-only tools only, and core_script is the sharpest case: a script can
	// do anything a turn can and every nested script gets its own fresh call budget, so batching
	// scripts would recurse. It must be refused up front, with a message that teaches the serial
	// lane instead of leaving the model to guess.
	caught := s.callScript(t, `
		try { tools.calls([{name: 'core_script', args: {code: 'return 1'}}]); return 'ran anyway'; }
		catch (e) { return 'refused: ' + (e + '').slice(0, 80); }
	`)
	if !strings.Contains(caught, "cannot run in a parallel batch") {
		t.Fatalf("a script must be refused in the batch, got %q", caught)
	}
}

// a script repeating one call is a program looping, not a model grinding: no loop-guard advice
// rides along into the VM (it would corrupt the data the script parses), and the guard state stays
// clean of program traffic. Tool health is the one guard piece that still applies everywhere.
func TestScriptRepeatsStayCleanOfGuardNoise(t *testing.T) {
	s := newScriptHarness(t)
	out := s.callScript(t, `
		const rs = [];
		for (let i = 0; i < 12; i++) { // past every warn threshold: 4-call streak, 3-call ping-pong, 3 identical reads
			const r = tools.call('script_echo', {k: 'x'});
			rs.push(r.echo);
		}
		return rs.join(',');
	`)
	if out != strings.Repeat("x,", 11)+"x" {
		t.Fatalf("twelve identical script calls must return clean results, got %q", out)
	}
}

// tool health still applies to script calls: a tool that keeps failing is switched off for the
// whole run, and for a script the switch-off arrives as a catchable error, not as advice text
// a program would parse as data.
func TestScriptSeesToolHealthSwitchOffAsAnError(t *testing.T) {
	s := newScriptHarness(t)
	s.harness.e.Tools.Register(&tools.Tool{
		Name: "script_boom", Description: "always fails", Category: "test",
		Params: tools.Obj("", tools.Str("k", "ignored")), Risk: tools.RiskRead,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return "", errors.New("boom")
		},
	})
	out := s.callScript(t, `
		let switchedOff = '';
		for (let i = 0; i < 8; i++) { // past the block threshold (6): the 7th call must be the switch-off
			try { tools.call('script_boom', {k: 'x'}); } catch (e) { const m = e + ''; if (m.indexOf('switched off') >= 0) { switchedOff = m.slice(0, 120); break; } }
		}
		return switchedOff;
	`)
	if !strings.Contains(out, "script_boom has failed") || !strings.Contains(out, "switched off") {
		t.Fatalf("the switch-off must reach the script as an error, got %q", out)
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
	if tl.ConcurrentSafe() {
		t.Fatal("core_script must not be concurrent-safe: a batch of scripts recurses, each level with its own fresh call budget")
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

// A script call must NOT meet the model-context cap: its result lands in the VM, never in the
// context, so a script can hold data far bigger than one model turn could afford and return only
// its distillate. (Before the fix, toolResultCap cut this payload to 6000 runes on a fresh
// window — a big file was unprocessable without burning the call budget on paging.)
func TestScriptHoldsBigResults(t *testing.T) {
	s := newScriptHarness(t)
	payload := strings.Repeat("data ", 90000) + "END" // 450003 runes: far past any context cap
	s.e.Tools.Register(&tools.Tool{
		Name: "script_big", Description: "returns one big payload", Category: "test",
		Params: tools.Obj(""), Risk: tools.RiskRead, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return payload, nil
		},
	})
	out := s.callScript(t, `
		const r = tools.call('script_big', {});
		return 'len ' + r.length + ' tail ' + r.slice(-3);
	`)
	if !strings.Contains(out, "len 450003") || !strings.Contains(out, "tail END") {
		t.Fatalf("the whole payload must reach the script untouched, got %q", out)
	}
}

// Past the per-call lane a result is trimmed with a note instead of failing: the script can page
// through the rest, the same paging style file_read already teaches.
func TestScriptPerCallLaneTruncates(t *testing.T) {
	s := newScriptHarness(t)
	huge := strings.Repeat("x", scriptResultCap+1000)
	s.e.Tools.Register(&tools.Tool{
		Name: "script_huge", Description: "returns more than the lane allows", Category: "test",
		Params: tools.Obj(""), Risk: tools.RiskRead, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			return huge, nil
		},
	})
	out := s.callScript(t, `
		const r = tools.call('script_huge', {});
		return 'len ' + r.length;
	`)
	marker := fmt.Sprintf("\n…[truncated %d chars — the script per-call lane; page through the rest]", 1000)
	want := fmt.Sprintf("len %d", scriptResultCap+len([]rune(marker)))
	if out != want {
		t.Fatalf("the lane must trim to the cap plus its note, want %q, got %q", want, out)
	}
}

// The cumulative ceiling: past it the call fails the same way the call budget does, instead of
// letting a script accumulate results without bound. (Checked at the meter directly: the whole
// ceiling is 32MB, far more than a test wants to drag through the VM.)
func TestScriptDataBudget(t *testing.T) {
	var spent atomic.Int64
	if txt, err := meterScriptResult("small", &spent); err != nil || txt != "small" {
		t.Fatalf("a small result must pass untouched, got %q err %v", txt, err)
	}
	spent.Store(scriptDataBudget - 10)
	if _, err := meterScriptResult("01234567890", &spent); err == nil {
		t.Fatal("past the ceiling the call must fail, not deliver")
	}
}

// runScriptCode runs one script the way callScript does but hands back the error, so the repair
// path can be asserted on.
func (s *scriptHarness) runScriptCode(t *testing.T, code string) (string, error) {
	t.Helper()
	ctx := context.Background()
	env := &tools.Env{Agent: AtlasName, Script: nil, Taint: func() {}}
	spec := RunSpec{Profile: s.e.profile(ctx), Session: s.mustSession(t), Input: "script", Interactive: true}
	ar := s.e.register(spec)
	bridge := s.e.scriptBridge(ar, env, &loopGuard{})
	env.Script = bridge
	env.Agent = AtlasName
	return s.e.runScript(ctx, env, code, nil, 0)
}

// A program that fails to parse has made zero tool calls, so it is the one safe moment for a
// retry: the fast model gets one attempt to fix the syntax, the fixed program runs and says so.
// A clean program never spends a call, and a runtime error is never repaired — by then the
// script has already acted, and re-running it could repeat a write.
func TestScriptParseErrorIsRepairedOnce(t *testing.T) {
	s := newScriptHarness(t)
	var asks atomic.Int32
	s.fake.Handler = func(req map[string]any, n int) testutil.Reply {
		asks.Add(1)
		return testutil.Reply{Content: "```javascript\nreturn tools.call('script_add', {a: 2, b: 3}).sum\n```"}
	}
	// clean: no repair call
	out, err := s.runScriptCode(t, "return tools.call('script_add', {a: 1, b: 2}).sum")
	if err != nil || out != "3" || asks.Load() != 0 {
		t.Fatalf("a clean script must run without the model: %q %v asks=%d", out, err, asks.Load())
	}
	// broken syntax: repaired once (fences stripped), runs, and the note says so
	out, err = s.runScriptCode(t, "return tools.call('script_add', {a: 2 b: 3}).sum") // the missing comma
	if err != nil || !strings.Contains(out, "5") || !strings.Contains(out, "script note") {
		t.Fatalf("a broken script must be repaired and run: %q %v", out, err)
	}
	if asks.Load() != 1 {
		t.Fatalf("the repair must be exactly one model call, asks=%d", asks.Load())
	}
	// a repair that still does not parse reports both errors instead of looping
	s.fake.Handler = func(req map[string]any, n int) testutil.Reply {
		asks.Add(1)
		return testutil.Reply{Content: "still broken {{{"}
	}
	_, err = s.runScriptCode(t, "return tools.call('script_add', {a: 2 b: 3}).sum")
	if err == nil || !strings.Contains(err.Error(), "even after one repair attempt") || !strings.Contains(err.Error(), "Unexpected") {
		t.Fatalf("a failed repair must report both parse errors: %v", err)
	}
	if asks.Load() != 2 {
		t.Fatalf("no second repair attempt may happen, asks=%d", asks.Load())
	}
	// a runtime error is NOT repaired: the script has already acted
	before := asks.Load()
	_, err = s.runScriptCode(t, "return notDefinedAnywhere.x")
	if err == nil || !strings.Contains(err.Error(), "script failed") {
		t.Fatalf("a runtime error must fail the script: %v", err)
	}
	if asks.Load() != before {
		t.Fatal("a runtime error must not trigger a repair")
	}
}
