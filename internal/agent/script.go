package agent

// The script runtime: the model composes tools into a program instead of unrolling the same work
// across a dozen turns. A "for loop over web_fetch" becomes one call. The language is JavaScript,
// run in goja — a pure-Go VM with no files, network or OS of its own: a script's only powers are
// the tools it calls, and those calls go through env.Script (the runner installs it per run),
// which is the engine's own gated path. Mounting, SAFE-mode confirmation, taint and the loop
// guard all apply to a script's inner calls exactly as they do to the model's own; the run's tool
// timeline even shows them. Toolchains (toolchain.go) are saved scripts on top of this runtime.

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

	"atlas/internal/tools"
)

const (
	scriptMaxCalls   = 128       // tool calls one script may make: a runaway loop stops here
	scriptMaxBatch   = 16        // tools.calls fan-out width
	scriptMaxOutput  = 64 * 1024 // the result handed back to the model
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

	v, err := vm.RunScript("script.js", "(function(){\n"+code+"\n})()") // wrapped so a top-level return is legal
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
	// untrusted content any inner call fetched marks the script's own result: the turn must keep
	// treating what follows (this output included) as untrusted
	if env.Script.SawUntrusted.Load() {
		env.Taint()
	}
	return out, nil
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
	return &tools.Tool{
		Name: "core_script", Category: "core", Base: true, Risk: tools.RiskRead,
		Description: "Chain the other tools into one JavaScript program instead of many turns: loops, conditionals, data flow between calls. " +
			"tools.call(name, args) runs one tool and returns its parsed result (a loop over URLs, a filter, a join — all plain JS); " +
			"tools.calls([{name, args}, …]) runs read-only tools in parallel and answers in order; tools.list() names every callable tool. " +
			"A failed call throws (try/catch works). Example: const r = tools.call('web_search', {query: q}); " +
			"const pages = tools.calls(r.results.map(x => ({name: 'web_fetch', args: {url: x.url}}))); return pages.map(p => p.title). " +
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
