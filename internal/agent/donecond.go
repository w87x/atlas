package agent

import (
	"context"

	"atlas/internal/textutil"
)

// The done-condition: a task can carry one line saying when it counts as done — "done when the
// tests pass", "when the PR is up" — set by the user from the task page or recorded by the agent
// with task_done_when. It lives in task_meta.criteria, the acceptance-criteria column the
// promise reviews used to fill (the same era, the same question: did the run do what it said).
//
// The runner checks the final answer against it before accepting, the way the unanswered-failure
// pass checks the answer against the failure book: a cheap model judges (the promise_review
// action — orphaned since the promise reviews were dropped, so it carries the verdict now), an
// unmet condition sends the answer back to work — twice — and a verdict that stays unmet through
// both sends finishes the task with the gap noted in the answer and badged on the task.
const doneCheckPrompt = `You are the done-condition reviewer of a personal AI assistant. A task carried a condition the user set — the line that says when the task counts as done. The agent is about to finish, and you get its final answer. Judge: does the answer establish that the condition is met?

- The answer is the agent's report of what it did and found. Judge that report: a condition the report establishes is met; one the report never addresses or contradicts is not.
- Hold the answer to the condition's own words: a condition about a specific artifact, value or state is met only when the answer shows that artifact, value or state — not a different one.
- Do not invent requirements the condition does not state, and do not demand proof beyond what the condition asks.
- A promise to do it next is not the condition being met; the report must show the work happened.

Answer JSON only: {"met": true or false, "why": "one sentence — what establishes the condition, or what is still owed"}`

// checkDoneCondition asks the cheap model whether the final answer meets the done-condition. The
// second return says whether a verdict came back at all: with no model reachable — or an
// unparsable answer — the condition must not block the answer, it simply stays unchecked.
func (e *Engine) checkDoneCondition(ctx context.Context, doneWhen, answer string) (met, ok bool, why string) {
	ref := e.LLM.ActionRef(ctx, "promise_review", "fast")
	var v struct {
		Met bool   `json:"met"`
		Why string `json:"why"`
	}
	if err := e.LLM.CompleteJSON(ctx, ref, doneCheckPrompt, "Done-condition: "+doneWhen+"\n\nFinal answer:\n"+textutil.Cut(answer, 8000), &v); err != nil {
		return false, false, ""
	}
	return v.Met, true, v.Why
}
