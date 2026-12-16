package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/tools"
)

// The plan gate (plan.go is the planner it feeds on). Interactive turns show their plan card and
// just run — the user is right there watching. Unattended roots (a cron firing, a standing intent
// waking its owner) have nobody watching, so before such a run executes step one it borrows the
// coding agents' move: the plan goes to the user as ONE ask — run it, run it without asking again
// for this task, cancel, or answer with a revised numbered list — and the run waits. The ask is the
// ordinary ask machinery, not a new channel: ask.request lands on every surface that already knows
// how to answer a task's question, the pending_asks row survives a restart, and an ask nobody
// answers in time parks the task in waiting_input carrying the question, exactly like a core_ask
// clarify. A run with no plan (or fewer than three steps) never asks — routine checking must not
// turn the task list into a queue of questions.

// planGateMinSteps is how substantial a plan must be before an unattended run is worth
// interrupting the user for its approval.
const planGateMinSteps = 3

// planGateOptions are the ask's choices. A button answers with its label up to " — ", so the
// strings the gate must recognise are exactly these three, plus whatever the user types instead.
var planGateOptions = []string{
	"Run it (Recommended) — go ahead with the steps above",
	"Run it, don't ask again — this task's plans run without asking from now on",
	"Cancel — drop this task without running it",
}

// planGateQuestionText is the one question an unattended run asks before it starts work.
func planGateQuestionText(p Plan) string {
	return "I'm about to run this on my own:\n" + numberedSteps(p.Steps) +
		"\n\nRun it as planned? (Answer with a revised numbered list to change the steps.)"
}

// gatedRun reports whether the plan gate applies to this run: an autonomous root — a cron or a
// standing intent — on its first attempt. Everything the user fired themselves is interactive
// (somebody is watching; the plan card suffices), a sub-run cannot reach the user, and a task
// resuming from sleep or a restart is not a fresh start.
func gatedRun(spec RunSpec) bool {
	t := spec.Task
	return t != nil && !spec.Interactive && t.Depth == 0 &&
		(t.FromKind == "cron" || t.FromKind == "intent") &&
		t.Restarts == 0 && t.WakeAt == nil && t.WakeNote == ""
}

// gatePlan runs the approval gate for an unattended run. It reports:
//   - (nil, nil): proceed with the run;
//   - (needs, nil): the ask lapsed unanswered — end the run needing input, so the task parks in
//     waiting_input carrying the question (the user answers it later, in the Tasks UI);
//   - (nil, err): stop the run (the user declined, or the run was cancelled).
//
// On approval it appends the agreed plan to the session, so the model works through the numbered
// steps the user actually saw — including the user's own revised list, if they answered with one.
func (e *Engine) gatePlan(ctx context.Context, spec RunSpec, ar *activeRun, add func(Msg) error) (*tools.NeedsInput, error) {
	t := spec.Task
	if !gatedRun(spec) || e.planWasSettled(t.ID) {
		return nil, nil
	}
	if settings.Load(ctx, e.Settings, settings.KeyGeneral, settings.General{}).PlannerOff {
		return nil, nil // the planner is off: no plan, no gate, the run proceeds
	}
	plan, ok := e.classify(ctx, spec.Input)
	if !ok || plan.Kind != "task" || len(plan.Steps) < planGateMinSteps {
		return nil, nil // no plan or a thin one: advisory only, the run proceeds as before
	}
	e.Emit("run.plan", map[string]any{"run": ar.Info.ID, "kind": plan.Kind, "title": plan.Title, "steps": plan.Steps})
	ans, err := e.ask(ctx, ar.Info, tools.Question{Kind: "clarify", Text: planGateQuestionText(plan), Options: planGateOptions})
	if err != nil {
		var needs *tools.NeedsInput
		if errors.As(err, &needs) {
			// nobody answered in time: leave the question in the session, so the task's
			// waiting_input resume — which answers into this same session — makes sense
			_ = add(Msg{Message: llm.Message{Role: "user", Content: "[system] Before starting, this plan was sent to the user for approval:\n" +
				numberedSteps(plan.Steps) + "\nThe run is waiting for the answer; when it arrives, continue accordingly."}, Provenance: "system"})
			return needs, nil
		}
		return nil, err
	}
	steps, guidance, verdict := planGateVerdict(ans, plan.Steps)
	if verdict == gateDeclined {
		return nil, fmt.Errorf("plan declined by the user before the run started: %w", context.Canceled)
	}
	if verdict == gateApprovedAlways {
		e.settlePlan(t.ID) // a recovery rerun of this task must not ask again
	}
	// the approved outline also seeds the step ledger (ledger.go): the user-endorsed steps are
	// the ones whose results deserve to outlive compaction
	e.seedLedger(ctx, spec.Session, plan.Title, steps)
	note := "[system] The user approved this plan before you started — work through these numbered steps:\n" + numberedSteps(steps)
	if guidance != "" {
		note += "\nThe user added: " + guidance
	}
	_ = add(Msg{Message: llm.Message{Role: "user", Content: note}, Provenance: "system"})
	return nil, nil
}

// What the user's answer to the gate means.
type planGateVerdictT int

const (
	gateApproved       planGateVerdictT = iota // run the (possibly revised) plan
	gateApprovedAlways                         // run it, and stop asking for this task
	gateDeclined                               // cancel the run before it starts
)

// planGateVerdict reads the answer — a button label or free text. A numbered list replaces the
// steps; "don't ask again" (however phrased) settles the task; a clear refusal cancels; anything
// else approves, and non-trivial text rides along as guidance ("run it, but skip the email").
func planGateVerdict(ans string, steps []string) (out []string, guidance string, verdict planGateVerdictT) {
	ans = strings.TrimSpace(ans)
	low := strings.ToLower(ans)
	low = strings.TrimSuffix(low, " (recommended)")
	revised, isList := parseStepList(ans)
	if isList {
		steps = planSteps(revised) // the user's own outline, cleaned by the same rules as the planner's
	}
	switch {
	case strings.Contains(low, "don't ask again") || strings.Contains(low, "dont ask again") || strings.Contains(low, "without asking"):
		verdict = gateApprovedAlways // the phrase itself is the whole instruction: no guidance
	case declinedAnswer(low):
		verdict = gateDeclined
	case !isList && !bareApproval(low):
		verdict, guidance = gateApproved, ans
	default:
		verdict = gateApproved
	}
	return steps, guidance, verdict
}

// bareApproval is the set of answers that mean nothing more than "yes, go".
func bareApproval(low string) bool {
	switch low {
	case "", "run", "run it", "run the plan", "yes", "y", "ok", "okay", "go", "go ahead", "sure", "please do", "do it", "approved", "approve", "proceed":
		return true
	}
	return false
}

// declinedAnswer recognises a refusal however the user phrased it: one of the plain no-words, a
// short "cancel…" answer, or a sentence that says not to run it. A longer sentence starting with
// "cancel" ("cancel step 3 but run the rest") is an edit that reaches the model as guidance, not
// a refusal.
func declinedAnswer(low string) bool {
	switch low {
	case "no", "nope", "nah", "stop", "cancel", "cancelled", "canceled", "don't", "dont", "don't run", "dont run",
		"don't run it", "dont run it", "do not run", "do not run it", "don't do it", "dont do it", "don't start",
		"dont start", "not now", "not yet", "skip it", "skip this", "drop it", "drop the task", "never mind", "nevermind",
		"abort", "abort it", "veto":
		return true
	}
	// "cancel" leading a SHORT answer is a refusal; leading a sentence it is more likely an edit
	// ("cancel step 3 but run the rest") that must reach the model as guidance, not kill the run.
	if strings.HasPrefix(low, "cancel") && strings.Count(low, " ") <= 3 {
		return true
	}
	return strings.Contains(low, "don't run") || strings.Contains(low, "dont run") || strings.Contains(low, "do not run")
}

var stepLineRe = regexp.MustCompile(`^\s*\d+[.):]\s*(.*)$`)

// parseStepList reads a revised plan: every non-empty line explicitly numbered ("1. …", "2) …").
// Anything else — a stray sentence, a half-numbered reply, bare digits — is not a list; the caller
// treats it as guidance instead.
func parseStepList(ans string) ([]string, bool) {
	var steps []string
	for _, ln := range strings.Split(ans, "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		m := stepLineRe.FindStringSubmatch(ln)
		if m == nil {
			return nil, false
		}
		if s := strings.TrimSpace(m[1]); s != "" {
			steps = append(steps, s)
		}
	}
	return steps, len(steps) > 0
}

// numberedSteps renders a plan's steps as the numbered lines the ask, the session note and the
// task's parked question all show.
func numberedSteps(steps []string) string {
	var sb strings.Builder
	for i, s := range steps {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, s)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// planWasSettled reports whether the user already settled this task's plan ("run without asking
// again"): a recovery rerun of the same task must not re-ask.
func (e *Engine) planWasSettled(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.planSettled[id]
}

// settlePlan records the user's "don't ask again" for one task.
func (e *Engine) settlePlan(id int64) {
	e.mu.Lock()
	e.planSettled[id] = true
	e.mu.Unlock()
}
