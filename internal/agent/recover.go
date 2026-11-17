package agent

import (
	"context"
	"fmt"
	"strings"

	"assistant/internal/llm"
	"assistant/internal/settings"
	"assistant/internal/tasks"
	"assistant/internal/textutil"
)

// When a run ends because it used its whole iteration budget (or the loop guard cut it off), simply marking
// the task partial and waiting for a human wastes the work done so far. The engine first analyses the run —
// what was achieved, why it stalled — and rewrites the instruction into a tighter one that carries the results
// so far and steers around the dead end, then runs it once more in a fresh session (the old transcript is what
// filled the context). If that also fails, the task stays partial for the user's review.
const recoverPrompt = `An AI agent ran out of its iteration budget (or was stopped for repeating itself) before finishing a task. You get the task, how it ended and the tail of its transcript.
Decide whether ONE more attempt with a better instruction can plausibly finish it ("retry"), or whether it cannot ("fail": it lacks a tool or access, the job is impossible or far too large, or the same blocker will recur).
For "retry", write "prompt": a complete replacement instruction for a fresh attempt that (1) restates the goal, (2) states concisely everything already achieved and found, so nothing is redone, (3) names what failed or looped and what to do instead, (4) asks for a focused plan of at most 8 tool calls and a final answer that reports plainly what could not be done rather than continuing forever.
Always give "lesson" (one or two sentences: why it stalled) and "achieved" (what was accomplished, one short paragraph).
Answer JSON only: {"decision":"retry|fail","lesson":"...","achieved":"...","prompt":"..."}`

type recovery struct {
	Decision string `json:"decision"`
	Lesson   string `json:"lesson"`
	Achieved string `json:"achieved"`
	Prompt   string `json:"prompt"`
	Retried  bool   `json:"-"`
}

func (e *Engine) autoRetryOn(ctx context.Context) bool {
	return !settings.Load(ctx, e.Settings, settings.KeyGuardrails, settings.DefaultGuardrails()).AutoRetryOff
}

func (e *Engine) planRecovery(ctx context.Context, t tasks.Task, sess *Session, res *RunResult) recovery {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Task: %s\nInstruction: %s\nEnded: %s\n\nLAST WORDS OF THE AGENT:\n%s\n\nTRANSCRIPT (tail):\n", t.Title, textutil.Brief(t.Input, 800), res.Aborted, textutil.Brief(res.Text, 800))
	if ms, err := e.Sessions.Messages(ctx, sess.ID); err == nil {
		if len(ms) > 20 {
			ms = ms[len(ms)-20:]
		}
		for _, m := range ms {
			line := m.Content
			for _, c := range m.ToolCalls {
				line += " [call " + c.Name + " " + textutil.Brief(string(c.Arguments), 120) + "]"
			}
			fmt.Fprintf(&sb, "%s: %s\n", m.Role, textutil.Brief(line, 400))
		}
	}
	plan := recovery{Decision: "retry", Lesson: "It used its whole budget (" + res.Aborted + ") before finishing.", Achieved: textutil.Brief(res.Text, 600)}
	fallback := fmt.Sprintf("%s\n\n(An earlier attempt stopped early: %s. What it had reached:\n%s\nContinue from there without redoing it, take the shortest path, and if something blocks you, say exactly what instead of retrying it again and again.)", t.Input, res.Aborted, textutil.Brief(res.Text, 1500))
	if e.LLM == nil || e.LLM.RoleRef(ctx, "fast") == "" {
		plan.Prompt = fallback
		return plan
	}
	var p recovery
	if err := e.LLM.CompleteJSON(ctx, e.LLM.ActionRef(ctx, "recover", "fast"), recoverPrompt, sb.String(), &p); err != nil {
		plan.Prompt = fallback
		return plan
	}
	if strings.TrimSpace(p.Lesson) != "" {
		plan.Lesson = strings.TrimSpace(p.Lesson)
	}
	if strings.TrimSpace(p.Achieved) != "" {
		plan.Achieved = strings.TrimSpace(p.Achieved)
	}
	if strings.EqualFold(strings.TrimSpace(p.Decision), "fail") {
		plan.Decision = "fail"
		return plan
	}
	plan.Prompt = strings.TrimSpace(p.Prompt)
	if plan.Prompt == "" {
		plan.Prompt = fallback
	}
	return plan
}

// recoverRun analyses an aborted run and, when a retry looks worthwhile, runs it once more in a fresh
// session with the rewritten instruction. It returns the result to record and the analysis.
func (e *Engine) recoverRun(ctx context.Context, t tasks.Task, p *Profile, sess *Session, res *RunResult, spec RunSpec) (*RunResult, recovery) {
	plan := e.planRecovery(ctx, t, sess, res)
	note := "[system] Automatic recovery: " + plan.Lesson
	if plan.Decision == "fail" {
		note += " Not retried."
	} else {
		note += " Retrying once in a fresh session with a rewritten instruction."
	}
	_, _ = e.Sessions.Append(ctx, sess.ID, Msg{Message: llm.Message{Role: "user", Content: note}, Provenance: "system"})
	if plan.Decision == "fail" {
		return res, plan
	}
	ns, err := e.Sessions.Create(ctx, p.Name, "task", "", t.ID)
	if err != nil {
		return res, plan
	}
	_ = e.Tasks.SetSession(ctx, t.ID, ns.ID)
	spec.Session, spec.Input, spec.Provenance = ns, plan.Prompt, "system"
	spec.Tainted = spec.Tainted || res.Tainted
	res2, err := e.Run(ctx, spec)
	if err != nil || res2 == nil {
		return res, plan
	}
	plan.Retried = true
	return res2, plan
}
