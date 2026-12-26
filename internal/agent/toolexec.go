package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"atlas/internal/llm"
	"atlas/internal/redact"
	"atlas/internal/textutil"
	"atlas/internal/tools"
	"encoding/json"
)

// ── tools ───────────────────────────────────────────────────────────────────

// initialTools starts an interactive chat with only the stable base tools. The
// registry can be large; sending every schema on every model call both wastes
// context and encourages an agent to keep wandering. tool_search exposes the
// rest on demand. Background runs retain the complete set unless DeferredMCP is
// explicitly enabled for them.
func (e *Engine) initialTools(ctx context.Context, p *Profile, spec RunSpec) map[string]bool {
	active := map[string]bool{}
	for _, t := range e.Tools.All() {
		if !e.Tools.State(t.Name).Enabled || !t.AllowedFor(p.Name) {
			continue
		}
		if spec.Interactive && !t.Base {
			continue
		}
		active[t.Name] = true
	}
	return active
}

func (e *Engine) toolSpecs(active map[string]bool) []llm.ToolSpec {
	var out []llm.ToolSpec
	for _, t := range e.Tools.All() { // sorted → stable prompt prefix
		if active[t.Name] && e.Tools.State(t.Name).Enabled {
			out = append(out, t.Spec())
		}
	}
	return out
}

type toolResult struct {
	text       string
	untrusted  string // provenance label when output is untrusted
	needsInput string
	sleep      *tools.Sleep
	attach     []int64 // image artifacts the tool queued for the model to SEE (image_zoom crops)
}

func (e *Engine) execTools(ctx context.Context, ar *activeRun, env *tools.Env, calls []llm.ToolCall, tainted *bool, guard *loopGuard, steer chan string) []toolResult {
	results := make([]toolResult, len(calls))
	skip := "Skipped: the user sent a new message while you were working. Re-read it and decide how to proceed."
	i := 0
	for i < len(calls) {
		if drainPeek(steer) { // steering: synthesize skipped results so tool_use/tool_result pairing stays valid
			for j := i; j < len(calls); j++ {
				results[j] = toolResult{text: skip}
				e.Emit("run.tool", map[string]any{"run": ar.Info.ID, "agent": env.Agent, "tool": calls[j].Name, "phase": "skipped"})
			}
			return results
		}
		tool, ok := e.Tools.Get(calls[i].Name)
		if ok && tool.ConcurrentSafe() && e.Tools.State(tool.Name).Enabled {
			// fan out the contiguous run of concurrent-safe calls
			j := i
			for j < len(calls) {
				t2, ok2 := e.Tools.Get(calls[j].Name)
				if !ok2 || !t2.ConcurrentSafe() || !e.Tools.State(t2.Name).Enabled {
					break
				}
				j++
			}
			var wg sync.WaitGroup
			for k := i; k < j; k++ {
				wg.Add(1)
				go func(k int) {
					defer wg.Done()
					results[k] = e.execOne(ctx, ar, env, calls[k], *tainted, guard, false)
				}(k)
			}
			wg.Wait()
			i = j
		} else {
			results[i] = e.execOne(ctx, ar, env, calls[i], *tainted, guard, false)
			i++
		}
		for k := 0; k < i; k++ {
			if results[k].untrusted != "" {
				*tainted = true
				env.Tainted = true
			}
		}
		if guard.abort {
			for j := i; j < len(calls); j++ {
				results[j] = toolResult{text: "Skipped: run stopped by loop detection."}
			}
			return results
		}
	}
	return results
}

// execOne runs one tool call through the engine gates. fromScript marks a call made from inside
// a script through the bridge (script.go): its result never enters the model context, so the
// model-context result cap below must not touch it — the bridge meters it against the script
// data budget instead.
func (e *Engine) execOne(ctx context.Context, ar *activeRun, env *tools.Env, tc llm.ToolCall, tainted bool, guard *loopGuard, fromScript bool) (res toolResult) {
	start := time.Now()
	ar.touch()
	defer ar.touch()
	ar.calls.Add(1)
	callID := e.toolSeq.Add(1)
	var resultPreview string
	var repaired bool // arguments were auto-repaired before execution: run.tool events carry the marker
	emit := func(phase string, ok bool, why ...string) {
		view, truncated := toolPreview(tc.Name, tc.Arguments)
		safeArgs := "[arguments unavailable]"
		if view != nil {
			if b, err := json.Marshal(view); err == nil {
				safeArgs = string(b)
			}
		}
		ev := map[string]any{"run": ar.Info.ID, "agent": env.Agent, "tool": tc.Name, "call_id": callID, "args": textutil.Brief(safeArgs, 140),
			"phase": phase, "ok": ok, "ms": time.Since(start).Milliseconds()}
		if phase == "start" {
			if view != nil {
				ev["args_view"] = view
				if truncated {
					ev["args_truncated"] = true
				}
			}
		}
		if repaired {
			ev["repaired"] = true
		}
		if phase == "end" && resultPreview != "" {
			ev["result_preview"] = resultPreview
		}
		if len(why) > 0 && why[0] != "" {
			safeError, _ := redact.Secrets(why[0])
			ev["error"] = textutil.Brief(safeError, 200)
		}
		e.Emit("run.tool", ev)
	}
	tool, ok := e.Tools.Get(tc.Name)
	if !ok {
		emit("end", false)
		return toolResult{text: fmt.Sprintf("Error: unknown tool %q. Use tool_search to find which tools exist and their exact names.", tc.Name)}
	}
	if !tool.AllowedFor(env.Agent) { // defence in depth: however the tool got activated
		emit("denied", false)
		return toolResult{text: fmt.Sprintf("Error: %s is reserved and not available in this run.", tc.Name)}
	}
	if ar.tools != nil && !ar.tools[tc.Name] { // a tool outside this run's mounted toolset
		if env.ToolIsDeferred != nil && env.ToolIsDeferred(tc.Name) && e.Tools.State(tc.Name).Enabled {
			// the model named an enabled tool exactly: mount it on the spot and run it. tool_search
			// is for discovery — its schemas stay hidden until a tool is actually used — not a
			// tollbooth the run fails at when a job forgets the two-step.
			if err := env.LoadAssignedTool(tc.Name); err != nil {
				emit("denied", false, err.Error())
				return toolResult{text: "Error: " + err.Error()}
			}
		} else {
			emit("denied", false)
			return toolResult{text: fmt.Sprintf("Error: %s is not available in this run (disabled or not registered).", tc.Name)}
		}
	}
	if !ar.verification.allow(tc.Name) {
		emit("denied", false, "memory verification budget exhausted")
		return toolResult{text: "Error: the shared memory verification budget is exhausted. Stop searching; record unresolved claims as unclear and report what was actually verified."}
	}
	if strings.TrimSpace(tc.Arguments) == "" {
		tc.Arguments = "{}"
	}
	if e.Tools.IgnoreTaint() { // master arm + "don't ask after web content": untrusted content no longer gates tools
		tainted = false
	}
	st := e.Tools.State(tc.Name)
	if !st.Enabled {
		emit("denied", false)
		return toolResult{text: fmt.Sprintf("Error: tool %q is disabled by the user.", tc.Name)}
	}
	// The loop guard corrects a MODEL stuck repeating itself across turns — rephrasing searches,
	// grinding one source, retrying a dead tool. A script-made call is a deterministic program
	// instruction instead: a loop over fifty URLs is supposed to call web_fetch fifty times, the
	// script has its own hard budgets (calls, data, time), and the guard notes would both pollute
	// the data the script parses and feed its model-behavior windows with program traffic — a
	// script looping reads would leave the NEXT model call falsely streak-flagged, and the advice
	// "compose it as one core_script call" is nonsense inside a script. So script calls skip the
	// advisory notes (note, noteReadResult) and never feed their state; the one guard piece that
	// still applies is tool health (failed/blocked): a tool that keeps failing is dead for the
	// whole run, whoever asks.
	if msg := guard.blocked(tc.Name); msg != "" {
		emit("denied", false, msg)
		if fromScript {
			// the switch-off is a catchable error for a script, like any failed call
			return toolResult{text: "Error: " + msg}
		}
		return toolResult{text: msg}
	}
	warn := ""
	if !fromScript {
		warn = guard.note(tc.Name, sig(tc), tool.Risk == tools.RiskRead)
	}
	if !validToolArguments(tc.Arguments) {
		fixed, note, salvaged := salvageToolArguments(tool, tc.Arguments)
		if !salvaged {
			emit("end", false, "invalid JSON arguments")
			return toolResult{text: fmt.Sprintf("Error: %s arguments must be a valid JSON object. Retry with the tool's parameter names, for example {} if it takes no arguments. %s", tc.Name, warn)}
		}
		tc.Arguments = fixed
		repaired = true
		warn = strings.TrimSpace(warn + "\n" + note)
	} else if note := lintUnknownParams(tool, tc.Arguments); note != "" {
		warn = strings.TrimSpace(warn + "\n" + note)
	}
	if tool.Risk != tools.RiskRead {
		needConfirm := !st.Armed || (tainted && !tool.Auto)
		// "allow for this task" was given before untrusted content showed up: it does not carry over once tainted
		if _, ok := ar.approved.Load(tc.Name); ok && !tainted {
			needConfirm = false
		}
		if needConfirm {
			why := "tool is in SAFE mode"
			if tainted && st.Armed {
				why = "untrusted content (web/mcp/file) is in this turn's context"
			}
			ans, err := e.ask(ctx, ar.Info, tools.Question{Kind: "confirm", Tool: tc.Name, Args: textutil.Brief(tc.Arguments, 600),
				Text: fmt.Sprintf("%s wants to run %s [%s] — %s.", env.Agent, tc.Name, tool.Risk, why), Options: []string{"allow", "allow for this task", "deny"}})
			if strings.EqualFold(strings.TrimSpace(ans), "allow for this task") {
				ar.approved.Store(tc.Name, true)
			}
			if err == nil {
				e.noteApproval(ctx, tc.Name, env.Agent, env.TaskID, isYes(ans))
			}
			if err != nil || !isYes(ans) {
				emit("denied", false)
				return toolResult{text: "Error: the user did not approve running " + tc.Name + ". Do not retry it; find another way or explain."}
			}
		}
	}
	emit("start", true)
	tenv := *env
	tenv.Tainted = tainted
	tenv.RunID = ar.Info.ID
	marked := false
	tenv.Taint = func() { marked = true }
	// A picture a tool produces for the model (an image_zoom crop) must arrive on a user-role
	// message, not the tool result: OpenAI-style servers reject image parts on tool-role
	// messages, so the runner collects the ids here and appends its own note after the batch.
	// Script-internal calls get no hook — their result lands in the goja VM, never in model
	// context, and there is no next model turn to show a crop to.
	var attached []int64
	if !fromScript {
		tenv.AttachImage = func(id int64) { attached = append(attached, id) }
	}
	runCtx := ctx
	var cancel context.CancelFunc
	// core_ask waits for the user, which has no business eating a fixed tool timeout
	if tool.Name != "core_ask" {
		limit := tool.Timeout
		if limit <= 0 {
			limit = defaultToolTimeout * 3
		}
		runCtx, cancel = context.WithTimeout(runCtx, limit)
		defer cancel()
	}
	var out string
	var err error
	type toolReturn struct {
		out string
		err error
	}
	done := make(chan toolReturn, 1)
	go func() {
		var r toolReturn
		defer func() {
			if rec := recover(); rec != nil {
				r.err = fmt.Errorf("tool panicked: %v", rec)
			}
			done <- r
		}()
		r.out, r.err = tool.Run(runCtx, &tenv, []byte(tc.Arguments))
	}()
	// Steering waits for the running tool: an interrupted write may already have changed state, and discarding
	// its result would make the next model turn unsafe.
	{
		r := <-done
		out, err = r.out, r.err
	}
	if e.OnTool != nil {
		var ni0 *tools.NeedsInput
		var sl0 *tools.Sleep
		if !errors.As(err, &ni0) && !errors.As(err, &sl0) { // a question relayed to the user, or going to sleep, is not a tool failure
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			e.OnTool(env.Agent, tc.Name, time.Since(start).Milliseconds(), err == nil, msg, env.TaskID, ar.Info.ID)
		}
	}
	var ni *tools.NeedsInput
	var sl *tools.Sleep
	switch {
	case errors.As(err, &sl):
		emit("end", true)
		return toolResult{text: fmt.Sprintf("Going to sleep until %s (%s). You will be woken then and continue with everything you know.", sl.Until.Format("2 Jan 15:04"), sl.Reason), sleep: sl}
	case errors.As(err, &ni):
		emit("end", true)
		return toolResult{text: "Your question was relayed to the user: " + ni.Question, needsInput: ni.Question}
	case err != nil:
		out = "Error: " + err.Error()
		emit("end", false, err.Error())
		if w := guard.failed(tc.Name, err.Error()); w != "" && !fromScript { // failures still COUNT for script calls; the advisory text does not reach the VM
			warn = strings.TrimSpace(warn + "\n" + w)
		}
	default:
		resultPreview = toolOutputPreview(out)
		emit("end", true)
		guard.succeeded(tc.Name)
	}
	out = textutil.Clean(out)
	if err == nil && tool.Risk == tools.RiskRead && !fromScript { // identical-evidence advice is for the model; a script repeats reads by design (its own cache)
		if w := guard.noteReadResult(tc.Name, out); w != "" {
			warn = strings.TrimSpace(warn + "\n" + w)
		}
	}
	// The cap is per-tool: a BigResult tool (whole-page fetch, snapshot) is allowed a wider
	// allowance than an ordinary one, so the runner does not silently shrink the payload the
	// tool itself was told to produce. It protects the MODEL context — one result must not
	// crowd out the conversation around it — so it is skipped for a script-internal call: that
	// result lands in the goja VM where the script works on it, and the bridge charges it
	// against the script data budget (script.go).
	if !fromScript {
		if cp := toolResultCap(tool.BigResult, ar.ctxTokens.Load(), ar.window.Load()); len([]rune(out)) > cp {
			r := []rune(out)
			out = string(r[:cp]) + fmt.Sprintf("\n…[truncated %d chars — narrow the request or page through it]", len(r)-cp)
		}
	}
	if warn != "" {
		out += "\n" + warn
	}
	res = toolResult{text: out}
	if (tool.Untrusted || marked) && err == nil { // marked: an output that rests on untrusted content
		env.Sources.Note(tc.Arguments, out) // which sites this turn has really seen
		env.Sources.NoteResult(out)         // and which exact addresses
	}
	if marked {
		res.untrusted = "agent"
	}
	if tool.Untrusted && err == nil {
		res.untrusted = "web"
		if strings.HasPrefix(tool.Source, "mcp:") {
			res.untrusted = "mcp"
		}
	}
	res.attach = attached
	return res
}

func isYes(a string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	return a == "allow" || a == "allow for this task" || a == "yes" || a == "y" || a == "ok" || a == "approve" || a == "true"
}

var (
	pseudoMarkerRe = regexp.MustCompile(`(?i)\[\s*tool(?:\s*call)?\s*:\s*([a-z][a-z0-9_]*)`)
	pseudoLineRe   = regexp.MustCompile(`(?m)^[\s>*\-•]*([a-z][a-z0-9_]{3,})\(`)
	// code is stripped before the pseudo patterns run — see pseudoToolCall
	pseudoFenceRe = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
	pseudoSpanRe  = regexp.MustCompile("`[^`\n]*`")
)

// pseudoToolCall returns the name of a registered tool that text calls as if it were a tool call —
// a "[Tool: name]" marker, a line that starts with "name(", or a JSON body naming the tool — or ""
// when there is none.
//
// Code is stripped first, because a call inside a code fence or span is documentation ("you would
// call it like this"), not a call the model is trying to make. Without that, an ordinary answer
// that shows a tool-using code sample is hijacked into the nudge loop: the model is told to "make
// the real call", rewrites its answer with the same sample in it, and the run dies as a loop
// detection abort while the user sees raw call syntax posted as a message.
func (e *Engine) pseudoToolCall(text string) string {
	if strings.TrimSpace(text) == "" || e.Tools == nil {
		return ""
	}
	text = pseudoFenceRe.ReplaceAllString(text, " ")
	text = pseudoSpanRe.ReplaceAllString(text, " ")
	if m := pseudoMarkerRe.FindStringSubmatch(text); m != nil {
		if _, ok := e.Tools.Get(m[1]); ok {
			return m[1]
		}
	}
	// a whole-body JSON call — the shape a model emits when it writes the request out as text
	// instead of using the tool-calling interface ({"name": "web_fetch", "arguments": {...}})
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		var c struct {
			Name string `json:"name"`
			Tool string `json:"tool"`
		}
		if json.Unmarshal([]byte(t), &c) == nil {
			for _, n := range []string{c.Name, c.Tool} {
				if n != "" {
					if _, ok := e.Tools.Get(n); ok {
						return n
					}
				}
			}
		}
	}
	for _, m := range pseudoLineRe.FindAllStringSubmatch(text, -1) {
		if _, ok := e.Tools.Get(m[1]); ok {
			return m[1]
		}
	}
	return ""
}
