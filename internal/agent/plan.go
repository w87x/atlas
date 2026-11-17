package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"atlas/internal/llm"
)

// The planner pre-step. Every interactive message gets one cheap classification IN FRONT of the
// main run: is this turn conversation, or work, and for work what is the short route? The result
// is advisory — the main run still decides everything on its own — but the user sees a small
// "working plan" card the moment a task starts instead of silent thinking, and the activity feeds
// get a real title instead of the raw input's first line. The whole step is one fast-model call
// under a tight budget: whatever is not back in time simply never happened.

// Plan is the front-door classification of one incoming message.
type Plan struct {
	Kind  string   `json:"kind"`            // convo | task
	Title string   `json:"title,omitempty"` // short title of the work (a task only)
	Steps []string `json:"steps,omitempty"` // at most 6 short imperative lines (a task only)
}

// planPrompt is the whole system prompt of the classification call. It stays tight on purpose:
// the call sits in the reply path, and small local models answer short prompts far more reliably.
const planPrompt = `You are the front door of a personal assistant: you look at one new message and say what it is.
Conversation — a greeting, small talk, thanks, a reply like "ok, go ahead", or a simple question the assistant can just answer — is kind "convo".
Work for the assistant to DO — look something up, check, compare, produce, run, or several things at once, however small — is kind "task".
Answer JSON only, in this exact shape: {"kind":"convo","title":"","steps":[]}
For a task: {"kind":"task","title":"2-6 word title of the work","steps":["short imperative step","..."]}
At most 6 steps, each one short line in the user's language; a task that needs no outline gets empty steps. No commentary, JSON only.`

// planBudget bounds the classification: the fast role is local or a fast hosted model, so a healthy
// call answers in a second or two — but a stalled or cold model must never hold the turn's reply
// hostage. Whatever came back when the budget ends is all there is; nothing came back means no
// plan. (A variable, not a const, only so tests can tighten it.)
var planBudget = 4 * time.Second

// classify runs the pre-step for one message and reports whether it produced a plan at all.
// Obvious conversation is caught by the cheap gate below and never spends a model call; everything
// else costs exactly one fast-model call in JSON mode. On any error, timeout or answer that does
// not decode there is no plan — the caller proceeds as if none existed; the planner is advisory
// and never blocks the reply path.
func (e *Engine) classify(ctx context.Context, text string) (Plan, bool) {
	text = strings.TrimSpace(text)
	if e.LLM == nil || text == "" || !e.LLM.HasChat(ctx) {
		return Plan{}, false
	}
	if obviouslyConvo(text) {
		return Plan{Kind: "convo", Steps: []string{}}, true
	}
	cctx, cancel := context.WithTimeout(ctx, planBudget)
	defer cancel()
	out, err := e.LLM.Complete(cctx, e.LLM.ActionRef(cctx, "plan", "fast"), planPrompt, text, true)
	if err != nil {
		return Plan{}, false
	}
	var p Plan
	if json.Unmarshal([]byte(llm.ExtractJSON(out)), &p) != nil {
		return Plan{}, false
	}
	switch p.Kind {
	case "convo":
		return Plan{Kind: "convo", Steps: []string{}}, true
	case "task":
		p.Title = briefText(p.Title, 80)
		p.Steps = planSteps(p.Steps)
		return p, true
	}
	return Plan{}, false // a kind outside the contract counts as unparsable
}

// planSteps cleans the model's outline: whitespace trimmed, empty lines dropped, anything past the
// sixth step cut — a plan card is a glance, not a document. Empty is allowed and means "a task, no outline".
func planSteps(in []string) []string {
	out := []string{}
	for _, s := range in {
		if s = briefText(strings.TrimSpace(s), 100); s != "" && len(out) < 6 {
			out = append(out, s)
		}
	}
	return out
}

// obviouslyConvo is the cheap gate in front of the model call. Greetings, thanks and other very
// short notes with no question mark and no doing-word in them are conversation for certain — a model
// call would only ever confirm it. Anything longer, anything that asks, anything that sounds like
// work goes to the model, which classifies far better than any word list. False negatives are
// harmless (the model just says "convo"); a false positive would silently lose a task's plan card,
// so the gate stays narrow and the cue list greedy.
func obviouslyConvo(text string) bool {
	if r := []rune(text); len(r) > 80 {
		return false
	}
	low := strings.ToLower(text)
	for _, cue := range [...]string{"?", "can you", "could you", "would you", "check", "find", "look",
		"search", "compare", "write", "make", "list", "send", "remind", "book", "get ", "open ", "show",
		"plan", "create", "build", "fix", "run", "call ", "pay", "order", "buy", "clean", "set up",
		"summar", "analy", "watch", "track"} {
		if strings.Contains(low, cue) {
			return false
		}
	}
	return true
}
