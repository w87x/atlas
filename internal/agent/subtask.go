package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/textutil"
	"atlas/internal/tools"
)

// The subtask tool is bounded self-delegation: the ONE agent forking short-lived child
// RUNS of itself (same agent id, same tools and memory, no new soul or worker). A child is
// an ordinary queue task with Depth = parent+1 under its parent — the dormant plumbing
// already treats Depth≠0 as noise the user never sees (Today's belts and failure notices
// skip it) — and the tool call blocks until the child finishes, so the delegation is a
// function call, not a hand-off.

// subtaskWaitMax bounds how long one call may block waiting for its child. Delegated work
// is real work — several model calls, fetches, maybe a build — which routinely outruns both
// the 9-minute default tool timeout and llmCallTimeout's 15 minutes (that one bounds side
// judgements, not runs), so the wait gets its own generous ceiling; the parent run holds its
// slot the whole time, which is the deal: the parent waits for its children.
const subtaskWaitMax = 30 * time.Minute

// subRunPreamble is given to every task with Depth>0 (see RunTask): a child that does not
// need to be told it exists still must not wander — it owes its parent a finished result,
// and it has no way to reach the user.
const subRunPreamble = "## Sub-run rules\n" +
	"You are a sub-run: complete exactly the mission, no questions — you cannot reach the user. " +
	"If something needs the user's choice, return what you found and name the blocker instead of asking. " +
	"Finish with the result summary only."

// toolSubtask mirrors the engine's own tools (ask_user, sleep, escalate): registered with
// the engine's registry, read-only (calls may fan out — each waits on its own child).
func (e *Engine) toolSubtask() *tools.Tool {
	return &tools.Tool{
		Name: "subtask", Category: "work", Base: true, Risk: tools.RiskRead, Timeout: subtaskWaitMax,
		Description: "Run a child of yourself on one self-contained piece of work when a job splits into independent parts. The child has the same tools and memory, cannot ask the user anything, and its final answer comes back to you as the tool result. " +
			"Give the child a crisp, complete instruction — it sees nothing of this conversation. " +
			"An optional one-line role shapes its temperament ('pedantic verifier — question every number', 'fast skimmer — breadth over depth') without making it a separate agent. " +
			"Call several subtasks in one turn to run them in parallel; then aggregate their results in your answer.",
		Params: tools.Obj("input",
			tools.Str("input", "the child's mission: a complete, self-contained instruction — everything it needs, nothing about this conversation"),
			tools.Str("title", "optional short label for the child, for the task list"),
			tools.Str("role", "optional one-line temperament for the child, folded into its mission as a '## Role' header")),
		Run: e.runSubtask,
	}
}

// subtaskConfig loads the bounds, normalising empty fields to the defaults (house style:
// a 0 knob means "unset", and Enabled is the real off switch).
func subtaskConfig(ctx context.Context, e *Engine) settings.Subtasks {
	cfg := settings.Load(ctx, e.Settings, settings.KeySubtasks, settings.DefaultSubtasks())
	def := settings.DefaultSubtasks()
	if cfg.MaxPerRun <= 0 {
		cfg.MaxPerRun = def.MaxPerRun
	}
	if cfg.MaxDepth <= 0 {
		cfg.MaxDepth = def.MaxDepth
	}
	return cfg
}

func (e *Engine) runSubtask(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
	a, err := tools.Decode[struct {
		Input string `json:"input"`
		Title string `json:"title"`
		Role  string `json:"role"`
	}](raw)
	if err != nil {
		return "", err
	}
	mission := strings.TrimSpace(a.Input)
	if mission == "" {
		return "", errors.New("subtask needs the child's complete instruction in input")
	}
	// a role is instructions, not a person: one line of temperament folded into the child's mission
	// ("pedantic verifier — question every number", "fast skimmer — breadth over depth"); the child
	// keeps the same id, tools and memory — no own soul, no channel to the user.
	if role := strings.TrimSpace(a.Role); role != "" {
		mission = "## Role\n" + textutil.Cut(role, 200) + "\n\n" + mission
	}
	if e.Settings == nil || e.Tasks == nil || e.DB == nil {
		return "", errors.New("this engine has no task machinery; do the work yourself")
	}
	cfg := subtaskConfig(ctx, e)
	if !cfg.Enabled {
		return "", errors.New("subtasks are disabled; do the work yourself in this run")
	}
	if env == nil || env.TaskID == 0 {
		return "", errors.New("subtask can only fork inside a task run; from a conversation do the work yourself")
	}
	parent, err := e.Tasks.Get(ctx, env.TaskID)
	if err != nil {
		return "", err
	}
	if parent.Depth >= cfg.MaxDepth {
		return "", fmt.Errorf("sub-runs may not fork further (max depth %d): do this part yourself in this run", cfg.MaxDepth)
	}
	e.mu.Lock()
	ar := e.runs[env.RunID]
	e.mu.Unlock()
	if ar == nil {
		return "", errors.New("the run that called subtask is already gone")
	}
	if n := ar.subtasks.Add(1); n > int64(cfg.MaxPerRun) {
		ar.subtasks.Add(-1)
		return "", fmt.Errorf("this run has already used its %d subtasks: do the rest yourself in this run", cfg.MaxPerRun)
	}
	// the guard is best-effort: between the check and the spawn another run may fill the queue — the
	// child would then simply wait, and the 30-minute ceiling bounds how long the parent holds its slot
	if c := e.Tasks.Counts(ctx); int64(c.Running) >= e.dispatcherSlots() || int64(c.Queued) >= 3*e.dispatcherSlots() {
		ar.subtasks.Add(-1)
		return "", errors.New("the task queue is too busy right now; do this part yourself in this run")
	}
	title := strings.TrimSpace(a.Title)
	if title == "" {
		title = textutil.Brief(mission, 80)
	}
	root := parent.RootID
	if root == 0 {
		root = parent.ID
	}
	pid := parent.ID
	child, err := e.Enqueue(ctx, tasks.Task{
		ParentID: &pid,
		RootID:   root,
		// FromKind/FromName inherited: the child is the same request from the same origin, and
		// Depth≠0 keeps it out of the user-facing belts and failure notices either way
		FromKind: parent.FromKind,
		FromName: parent.FromName,
		ToAgent:  parent.ToAgent,
		Title:    title,
		Input:    mission,
		Depth:    parent.Depth + 1,
		// taint crosses down: a child spawned by a run that read untrusted content would otherwise
		// be born clean and wash it — its Auto-write self-defenses (skill_write, kb_write, …) key on taint
		Tainted: env.Tainted,
	})
	if err != nil {
		ar.subtasks.Add(-1)
		return "", err
	}
	// wait for ITS child; no engine locks are held here, the parent run is registered and
	// touchable, and a cancelled parent takes the child down with it (cancelDescendants)
	wctx, cancel := context.WithTimeout(ctx, subtaskWaitMax)
	defer cancel()
	out, werr := e.Tasks.Wait(wctx, child.ID)
	if werr != nil {
		why := werr.Error()
		if errors.Is(werr, context.DeadlineExceeded) {
			why = "timed out after 30 minutes"
		}
		return fmt.Sprintf("[subtask failed: %s] The child was left in the queue; proceed without it.", why), nil
	}
	// taint crosses up too: the child's answer may carry what it read (its Result is a summary of
	// untrusted pages at its worst), so a tainted child marks this result and the parent's run
	// stays gated — the delegation path must not launder in either direction
	if out.Tainted && env.Taint != nil {
		env.Taint()
	}
	switch out.Status {
	case tasks.Done:
		return strings.TrimSpace(out.Result), nil
	case tasks.WaitingInput:
		msg := fmt.Sprintf("[subtask stopped: it needs an answer only the user can give — %s]", strings.TrimSpace(out.Question))
		if r := strings.TrimSpace(out.Result); r != "" {
			msg += "\nResult so far:\n" + r
		}
		return msg, nil
	case tasks.Partial:
		return fmt.Sprintf("[subtask stopped early (%s)]\n%s", strings.TrimSpace(out.Error), strings.TrimSpace(out.Result)), nil
	}
	// failed or cancelled: a failed delegation is the parent's data, not the parent's failure —
	// the marker must be the tool RESULT so the run carries on and aggregates it
	return fmt.Sprintf("[subtask failed: %s]", firstNonEmptyStr(out.Error, out.Status)), nil
}
