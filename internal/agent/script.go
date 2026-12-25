package agent

// The script runtime: the model composes tools into a program instead of unrolling the same work
// across a dozen turns. A "for loop over web_fetch" becomes one call. The language is JavaScript,
// run in goja — a pure-Go VM with no files, network or OS of its own: a script's only powers are
// the tools it calls and llm.ask (the fast model, budgeted like the calls), and every tool call
// goes through env.Script (the runner installs it per run), which is the engine's own gated path.
// Mounting, SAFE-mode confirmation, taint and the loop guard all apply to a script's inner calls
// exactly as they do to the model's own; the run's tool timeline even shows them. Toolchains
// (toolchain.go) are saved scripts on top of this runtime.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"

	"atlas/internal/llm"
	"atlas/internal/textutil"
	"atlas/internal/tools"
)

const (
	scriptMaxCalls   = 128       // tool calls one script may make: a runaway loop stops here
	scriptMaxBatch   = 16        // tools.calls fan-out width
	scriptMaxLLM     = 24        // model asks one script may make: its own budget, separate from tool calls
	scriptLLMTextCap = 24000     // runes of material one ask may carry: bigger belongs in chunks, not one prompt
	scriptMaxOutput  = 64 * 1024 // the result handed back to the model
	// Inner tool calls made from a script never enter the model context — their results land in
	// this VM, and only what the script finally RETURNS is capped by scriptMaxOutput above. So
	// the model-context cap (toolResultCap in fold.go) must not apply to them: applied, it made a
	// big file unprocessable, because a script had to window file_read across hundreds of calls
	// just to see one log, burning the whole call budget on reads. Instead a script gets its own
	// data budget: one wide lane per call (a result may carry up to scriptResultCap runes into
	// the VM — read a whole file, aggregate it, return one line), and one cumulative ceiling per
	// run across every inner call (a script that pulls and pulls cannot grow the VM without
	// bound, the same way the 128-call budget bounds its loop).
	scriptResultCap  = 2 * 1024 * 1024  // runes one inner call may hand the script
	scriptDataBudget = 32 * 1024 * 1024 // runes all inner calls of one run may pull into its scripts
	scriptDefaultRun = 120 * time.Second
	scriptMaxRun     = 10 * time.Minute
	scriptLogLines   = 200
)

// runScript executes code in the sandboxed VM and returns its result: the script's return value
// (objects as JSON), or its console output when it returns nothing. A failed tool call throws
// inside the script — try/catch works — and an uncaught error, the budget or a timeout fails the
// script itself. input, when not nil, is the JS value the code sees as `input` (a toolchain's
// bound arguments).
func (e *Engine) runScript(ctx context.Context, env *tools.Env, code string, input any, timeout time.Duration) (string, error) {
	if env.Script == nil {
		return "", errors.New("scripts are not available in this run")
	}
	// Parse before anything runs. A program that does not parse has made zero tool calls, so this
	// is the one moment a retry is side-effect free — and the one place a "script writer" earns
	// its keep without burning a call on every script: a broken program gets ONE repair attempt on
	// the fast model (the error and the code go to it, the fixed program comes back, is parsed
	// again and run), a clean program never spends anything. Runtime errors get no repair: by
	// then the script has already acted, and re-running it could repeat a write.
	wrapped := "(function(){\n" + code + "\n})()" // wrapped so a top-level return is legal
	prog, perr := goja.Parse("script.js", wrapped)
	repaired := ""
	if perr != nil {
		fixed, rerr := e.repairScript(ctx, code, perr)
		if rerr != nil { // no model, or the repair call itself failed: the plain parse error, as before
			return "", fmt.Errorf("script failed: %w", perr)
		}
		fp, ferr := goja.Parse("script.js", "(function(){\n"+fixed+"\n})()")
		if ferr != nil {
			return "", fmt.Errorf("script failed to parse even after one repair attempt — original: %v; repaired: %v", perr, ferr)
		}
		code, prog, repaired = fixed, fp, perr.Error()
	}
	prg, cerr := goja.CompileAST(prog, false) // compile what parsed: no tool call happens before this
	if cerr != nil {                          // cannot really happen (Parse accepted it), but never run a half-compiled program silently
		return "", fmt.Errorf("script failed: %w", cerr)
	}
	vm := goja.New()
	var calls atomic.Int64
	if input != nil {
		vm.Set("input", input)
	}

	// callOne is one gated tool call: JSON in, best-effort parsed value out (a tool's text that
	// is not JSON — rare — comes back as the string it is).
	callOne := func(name string, args map[string]any) (any, error) {
		if calls.Add(1) > scriptMaxCalls {
			return nil, fmt.Errorf("the script's tool-call budget is exhausted (%d calls); narrow the work or split it into steps", scriptMaxCalls)
		}
		b := []byte("{}")
		if args != nil {
			if j, err := json.Marshal(args); err == nil {
				b = j
			}
		}
		out, err := env.Script.Call(ctx, name, b)
		if err != nil {
			return nil, err
		}
		var v any
		if json.Unmarshal([]byte(out), &v) == nil {
			return v, nil
		}
		return out, nil
	}

	toolsObj := vm.NewObject()
	_ = toolsObj.Set("call", func(name string, args goja.Value) (any, error) {
		m, err := jsArgs(vm, args)
		if err != nil {
			return nil, err
		}
		return callOne(name, m)
	})
	// calls fans out a batch of read-only tools in parallel and answers in order; anything with
	// side effects is refused — the runner serializes those for a reason.
	_ = toolsObj.Set("calls", func(list goja.Value) ([]any, error) {
		items, err := jsBatch(vm, list)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return []any{}, nil
		}
		if calls.Add(int64(len(items))) > scriptMaxCalls {
			return nil, fmt.Errorf("the script's tool-call budget is exhausted (%d calls)", scriptMaxCalls)
		}
		names := make([]string, len(items))
		for i, it := range items {
			n, _ := it["name"].(string)
			t, ok := e.Tools.Get(n)
			if n == "" || !ok || !e.Tools.State(n).Enabled || !t.ConcurrentSafe() {
				return nil, fmt.Errorf("%q cannot run in a parallel batch (unknown, disabled or not read-only); use tools.call for it", n)
			}
			names[i] = n
		}
		out := make([]any, len(items))
		errs := make([]error, len(items))
		var wg sync.WaitGroup
		for i := range items {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				b := []byte("{}")
				if a, ok := items[i]["args"].(map[string]any); ok {
					if j, err := json.Marshal(a); err == nil {
						b = j
					}
				}
				s, err := env.Script.Call(ctx, names[i], b)
				if err != nil {
					errs[i] = fmt.Errorf("%s: %w", names[i], err)
					return
				}
				var v any
				if json.Unmarshal([]byte(s), &v) == nil {
					out[i] = v
				} else {
					out[i] = s
				}
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	})
	_ = toolsObj.Set("list", func() []map[string]any {
		var out []map[string]any
		for _, t := range env.Script.List() {
			out = append(out, map[string]any{"name": t.Name, "description": t.Description, "parallel": t.Parallel})
		}
		return out
	})
	vm.Set("tools", toolsObj)

	// llm.ask is the model inside the program: extract from every page a loop fetches,
	// judge which results are worth keeping, summarise inside the loop — the shape that
	// otherwise ships as a new Go tool per variation (web_crawl's what= is the compiled
	// version of exactly this call). It runs on the fast role, is budgeted separately
	// from tool calls, and is action-tracked like every other model call, so routing
	// and accounting see it. A failed ask throws like a failed tool call.
	var llmCalls atomic.Int64
	llmObj := vm.NewObject()
	_ = llmObj.Set("ask", func(prompt, text goja.Value) (string, error) {
		if llmCalls.Add(1) > scriptMaxLLM {
			return "", fmt.Errorf("the script's model-call budget is exhausted (%d asks); narrow the work or split it into steps", scriptMaxLLM)
		}
		if e.LLM == nil {
			return "", errors.New("no model is configured")
		}
		p, err := jsString(prompt, "prompt")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(p) == "" {
			return "", errors.New("llm.ask needs a prompt")
		}
		body, err := jsString(text, "text")
		if err != nil {
			return "", err
		}
		if r := []rune(body); len(r) > scriptLLMTextCap {
			body = string(r[:scriptLLMTextCap]) + "\n…[material truncated]"
		}
		sys := "You answer one small question inside a script that is chaining tools. Be brief and concrete: only the answer, no commentary."
		user := p
		if strings.TrimSpace(body) != "" {
			user = p + "\n\n" + body
		}
		return e.LLM.Complete(ctx, e.LLM.ActionRef(ctx, "script_llm", "fast"), sys, user, false)
	})
	vm.Set("llm", llmObj)

	var logs []string
	console := vm.NewObject()
	_ = console.Set("log", func(args ...goja.Value) {
		if len(logs) < scriptLogLines {
			parts := make([]string, len(args))
			for i, a := range args {
				parts[i] = fmt.Sprint(a.Export())
			}
			logs = append(logs, strings.Join(parts, " "))
		}
	})
	vm.Set("console", console)

	if timeout <= 0 {
		timeout = scriptDefaultRun
	}
	if timeout > scriptMaxRun {
		timeout = scriptMaxRun
	}
	stop := make(chan struct{})
	defer close(stop)
	timer := time.AfterFunc(timeout, func() { vm.Interrupt(fmt.Sprintf("the script exceeded its %s budget", timeout)) })
	defer timer.Stop()
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt("the run was cancelled")
		case <-stop:
		}
	}()

	v, err := vm.RunProgram(prg)
	if err != nil {
		return "", fmt.Errorf("script failed: %w", err)
	}
	var out string
	if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		switch x := v.Export().(type) {
		case string:
			out = x
		default:
			if b, err := json.Marshal(x); err == nil {
				out = string(b)
			} else {
				out = fmt.Sprint(x)
			}
		}
	}
	if strings.TrimSpace(out) == "" {
		// no return value: the script probably logged its findings instead
		out = strings.Join(logs, "\n")
		if strings.TrimSpace(out) == "" {
			out = "script finished (no return value)"
		}
	}
	if r := []rune(out); len(r) > scriptMaxOutput {
		out = string(r[:scriptMaxOutput]) + fmt.Sprintf("\n…[script output truncated at %d chars — return less, or write it to a file]", scriptMaxOutput)
	}
	if repaired != "" {
		// the model must know its program was broken and auto-fixed, or it keeps writing the same
		// broken JS — the note names the original error so the next script is written cleaner
		out += "\n\n[script note: the submitted code failed to parse (" + textutil.Brief(repaired, 160) + ") and was repaired by the fast model before running — review the fix and write cleaner JavaScript]"
	}
	// untrusted content any inner call fetched marks the script's own result: the turn must keep
	// treating what follows (this output included) as untrusted
	if env.Script.SawUntrusted.Load() {
		env.Taint()
	}
	return out, nil
}

// repairScript asks the fast model to fix a program that failed to parse. Error-triggered only:
// a script that parses (the normal case) never spends a call, and a script that does not parse has
// made no tool calls yet, so running the fixed version cannot duplicate side effects. One attempt —
// a fix that still does not parse is reported back to the agent rather than retried in a loop, so
// the repair can never ping-pong.
func (e *Engine) repairScript(ctx context.Context, code string, perr error) (string, error) {
	if e.LLM == nil {
		return "", errors.New("no model is configured")
	}
	sys := "You repair a JavaScript program that failed to parse. The runtime is goja (full ECMAScript 5.1, much of ES6: let/const, arrow functions, template literals, classes; no modules, no async/await, no fetch, XMLHttpRequest, DOM or window — every network read is tools.call). Its only builtins: tools.call(name, args), tools.calls([{name,args}, ...]) for parallel read-only batches, tools.list(), llm.ask(prompt, text?), console.log(...), and the bound input value. Fix ONLY the syntax: keep the logic and every tool call exactly as written; add nothing, remove nothing. Answer with the full corrected program only — no markdown fences, no commentary."
	user := "PARSE ERROR:\n" + perr.Error() + "\n\nPROGRAM:\n" + code
	out, err := e.LLM.Complete(ctx, e.LLM.ActionRef(ctx, "script_repair", "fast"), sys, user, false)
	if err != nil {
		return "", err
	}
	if i := strings.Index(out, "```"); i >= 0 { // models like fencing their code; the VM does not
		rest := out[i:]
		if k := strings.Index(rest, "\n"); k >= 0 {
			rest = rest[k+1:]
		}
		if j := strings.LastIndex(rest, "```"); j >= 0 {
			rest = rest[:j]
		}
		out = rest
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", errors.New("the repair came back empty")
	}
	return out, nil
}

// scriptBridge builds the gated bridge a run installs as env.Script: every tool call a script
// makes goes through execOne like a call of the model itself — mounting, SAFE-mode confirmation,
// taint, the loop guard and the tool timeline all apply — with one deliberate difference: the
// model-context result cap does NOT apply (the result never enters that context; it lands in the
// goja VM), and the script data budget does. The budget is per run, shared by every script the
// run executes (a toolchain called by a model turn, another called from the first): spent counts
// what every inner call delivered.
func (e *Engine) scriptBridge(ar *activeRun, env *tools.Env, guard *loopGuard) *tools.ScriptBridge {
	var spent atomic.Int64
	var bridge *tools.ScriptBridge
	bridge = &tools.ScriptBridge{
		Call: func(ctx context.Context, name string, args json.RawMessage) (string, error) {
			if len(args) == 0 || string(args) == "null" {
				args = []byte("{}")
			}
			res := e.execOne(ctx, ar, env, llm.ToolCall{Name: name, Arguments: string(args)}, env.Tainted, guard, true)
			if res.untrusted != "" {
				bridge.SawUntrusted.Store(true)
				env.Tainted = true
			}
			if res.sleep != nil {
				return "", res.sleep
			}
			if res.needsInput != "" {
				return "", &tools.NeedsInput{Question: res.needsInput}
			}
			if strings.HasPrefix(res.text, "Error: ") {
				return "", errors.New(strings.TrimPrefix(res.text, "Error: "))
			}
			return meterScriptResult(res.text, &spent)
		},
		List: func() []tools.ToolBrief {
			var out []tools.ToolBrief
			for _, t := range e.Tools.All() {
				if e.Tools.State(t.Name).Enabled && t.AllowedFor(env.Agent) {
					out = append(out, tools.ToolBrief{Name: t.Name, Description: textutil.Brief(t.Description, 140), Parallel: t.ConcurrentSafe()})
				}
			}
			return out
		},
	}
	return bridge
}

// meterScriptResult applies the script data budget to one inner-call result: anything past the
// per-call lane is trimmed with a note (the script can page through the rest), and the delivered
// runes are charged against the run-wide ceiling — past it the call fails, the same way the call
// budget does, instead of letting a script accumulate without bound.
func meterScriptResult(text string, spent *atomic.Int64) (string, error) {
	if r := []rune(text); len(r) > scriptResultCap {
		text = string(r[:scriptResultCap]) + fmt.Sprintf("\n…[truncated %d chars — the script per-call lane; page through the rest]", len(r)-scriptResultCap)
	}
	if spent.Add(int64(len([]rune(text)))) > scriptDataBudget {
		return "", fmt.Errorf("the script data budget is exhausted (%d chars pulled into scripts this run)", scriptDataBudget)
	}
	return text, nil
}

// jsString reads one optional string argument of a script builtin.
func jsString(v goja.Value, what string) (string, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return "", nil
	}
	s, ok := v.Export().(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", what)
	}
	return s, nil
}

// jsArgs converts a script's arguments value to the map the engine marshals; a missing or null
// argument means "no parameters".
func jsArgs(vm *goja.Runtime, v goja.Value) (map[string]any, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, nil
	}
	m, ok := v.Export().(map[string]any)
	if !ok {
		return nil, errors.New(`tools.call arguments must be an object, e.g. {url: "…"} — pass {} when the tool takes none`)
	}
	return m, nil
}

// jsBatch converts a tools.calls batch: an array of {name, args} objects.
func jsBatch(vm *goja.Runtime, v goja.Value) ([]map[string]any, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, errors.New("tools.calls takes an array of {name, args} objects")
	}
	l, ok := v.Export().([]any)
	if !ok {
		return nil, errors.New("tools.calls takes an array of {name, args} objects")
	}
	out := make([]map[string]any, 0, len(l))
	for i, it := range l {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tools.calls item %d must be an object {name, args}", i)
		}
		if _, ok := m["args"]; !ok {
			m["args"] = nil
		}
		out = append(out, m)
	}
	if len(out) > scriptMaxBatch {
		return nil, fmt.Errorf("tools.calls takes at most %d calls at once", scriptMaxBatch)
	}
	return out, nil
}

// toolScript is the tool the model calls with code. Its own risk is Read: a script has no powers
// beyond the tools it calls, and each of those keeps its own class — a RiskWrite called from a
// script still asks for confirmation.
func (e *Engine) toolScript() *tools.Tool {
	// Concurrent=false: a script can do anything a model turn can — mount tools, write files — so
	// it must never run inside tools.calls, the fan-out reserved for read-only tools. A batch of
	// scripts would also recurse: every nested script gets its own fresh call budget, so a
	// 16-wide tree of scripts spends budgets exponentially while sharing only the data budget.
	serial := false
	return &tools.Tool{
		Name: "core_script", Category: "core", Base: true, Risk: tools.RiskRead, Concurrent: &serial,
		Description: "Chain the other tools into one JavaScript program instead of many turns: loops, conditionals, data flow between calls. " +
			"tools.call(name, args) runs one tool and returns its parsed result (a loop over URLs, a filter, a join — all plain JS); " +
			"tools.calls([{name, args}, …]) runs read-only tools in parallel and answers in order; tools.list() names every callable tool. " +
			"llm.ask(prompt, text?) asks the fast model one small question mid-program — extract from every page a loop fetches, judge which results to keep (own budget of " + "24 asks). " +
			"A failed call throws (try/catch works). Example: const r = tools.call('web_search', {query: q}); " +
			"const pages = tools.calls(r.results.map(x => ({name: 'web_fetch', args: {url: x.url}}))); return pages.map(p => p.title). " +
			"There is no fetch, XMLHttpRequest, DOM or window in the VM — every network read is tools.call('web_fetch', {url: …}) and every judgment is llm.ask; a script is plain data plumbing around tool results. " +
			"Every inner call obeys the normal rules — confirmations still ask. Return the value you want as the result.",
		Params: tools.Obj("",
			tools.Str("code", "JavaScript source; call tools and return the result"),
			tools.Int("timeout_s", "seconds (default 120, max 600)")),
		Timeout: 12 * time.Minute, // an outer bound; the VM's own interrupt is the real limit
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Code     string `json:"code"`
				TimeoutS int    `json:"timeout_s"`
			}](raw)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(a.Code) == "" {
				return "", errors.New("script needs code")
			}
			return e.runScript(ctx, env, a.Code, nil, time.Duration(a.TimeoutS)*time.Second)
		},
	}
}
