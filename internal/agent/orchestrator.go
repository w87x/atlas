package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/textutil"
)

// cancelDescendants stops the queued or running tasks under a task — everything below it in the
// tree's parent_id chain, never its siblings or ancestors (legacy task trees can still hold old children).
func (e *Engine) cancelDescendants(taskID int64) {
	if taskID == 0 {
		return
	}
	ctx := context.Background()
	t, err := e.Tasks.Get(ctx, taskID)
	if err != nil {
		return
	}
	root := t.RootID
	if root == 0 {
		root = t.ID
	}
	rows, err := e.DB.Query(ctx, `SELECT id, parent_id, status FROM tasks WHERE root_id=$1`, root)
	if err != nil {
		return
	}
	byParent := map[int64][]int64{}
	live := map[int64]bool{}
	for rows.Next() {
		var id int64
		var parentID *int64
		var status string
		if rows.Scan(&id, &parentID, &status) != nil {
			continue
		}
		if parentID != nil {
			byParent[*parentID] = append(byParent[*parentID], id)
		}
		live[id] = status == "queued" || status == "running"
	}
	rows.Close()
	queue := byParent[taskID]
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		queue = append(queue, byParent[id]...)
		if live[id] {
			_ = e.cancelOne(ctx, id)
		}
	}
}

// ── tasks: dispatcher, execution ───────────────────────────────────────────

var wakeMu sync.Mutex

// Enqueue puts a task on the queue and wakes the dispatcher.
func (e *Engine) Enqueue(ctx context.Context, t tasks.Task) (tasks.Task, error) {
	out, err := e.Tasks.Create(ctx, t, false)
	if err == nil {
		e.wake()
	}
	return out, err
}

var wakeCh = make(chan struct{}, 1)

// Wake nudges the dispatcher to look at the queue now (a task was woken or added).
func (e *Engine) Wake() { e.wake() }

func (e *Engine) wake() {
	select {
	case wakeCh <- struct{}{}:
	default:
	}
}

// StartDispatcher processes the queue until ctx ends. Tasks that were running
// when the process stopped are requeued so nothing is lost across restarts.
func (e *Engine) StartDispatcher(ctx context.Context, maxRuns int) {
	if maxRuns <= 0 {
		maxRuns = 6
	}
	e.dispRuns.Store(int64(maxRuns)) // the core_subtask tool reads this to refuse spawning into a saturated queue
	_, _ = e.ReconcilePendingAsks(ctx)
	_, _ = e.Tasks.CancelOrphanedRunning(ctx)
	_, _ = e.Tasks.RequeueRunning(ctx)
	e.Tasks.CloseOrphans(ctx)
	sem := make(chan struct{}, maxRuns)
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		lastReap := time.Now()
		for {
			if time.Since(lastReap) > time.Minute {
				lastReap = time.Now()
				e.ReapLostTasks(ctx)
			}
			if e.llmDown() {
				// no model to run anything on: leave the queue alone until one answers — a light probe
				// finds out when they are back (health only flips on the outcome of a real call)
				_ = e.LLM.Probe(ctx)
			} else {
				for !e.llmDown() {
					select {
					case sem <- struct{}{}:
					default:
						goto wait
					}
					t, err := e.Tasks.ClaimNext(ctx)
					if err != nil || t == nil {
						<-sem
						break
					}
					go func(t tasks.Task) {
						defer func() { <-sem }()
						e.RunTask(ctx, t, TaskOpts{})
					}(*t)
				}
			}
		wait:
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-wakeCh:
			}
		}
	}()
}

// ReapLostTasks fails tasks the database calls running while nothing in this process is working on them — a run that ended
// without recording its outcome. Called periodically by the dispatcher; the grace period keeps it from touching a task that was
// only just claimed.
func (e *Engine) ReapLostTasks(ctx context.Context) int {
	rows, err := e.DB.Query(ctx, `SELECT id FROM tasks WHERE status='running' AND COALESCE(started_at,created_at) < now()-interval '3 minutes'`)
	if err != nil {
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	n := 0
	for _, id := range ids {
		e.mu.Lock()
		_, working := e.cancels[id]
		for _, ar := range e.runs { // any run registered for it counts: sub-tasks, chat turns, quick asks
			if ar.Info.TaskID == id {
				working = true
			}
		}
		e.mu.Unlock()
		if working {
			continue
		}
		if err := e.Tasks.Finish(ctx, id, tasks.Failed, "", "lost: its run ended without recording a result", "", false); err == nil {
			n++
		}
	}
	return n
}

// TaskOpts carries per-run overrides for enqueued tasks.
type TaskOpts struct{}

// RunTask executes a claimed (running) task to completion and records the outcome.
func (e *Engine) RunTask(ctx context.Context, t tasks.Task, o TaskOpts) tasks.Task {
	tctx, cancel := context.WithCancel(ctx) // the run itself stops when the caller's context does...
	// ...but its outcome must still be recorded: writing the final status with an already-cancelled caller context failed silently
	// and left the task "running" for ever
	ctx = context.WithoutCancel(ctx)
	e.mu.Lock()
	e.cancels[t.ID] = cancel
	e.mu.Unlock()
	defer func() {
		cancel()
		e.mu.Lock()
		delete(e.cancels, t.ID)
		e.mu.Unlock()
	}()
	fail := func(err error) tasks.Task {
		st := tasks.Failed
		if errors.Is(err, context.Canceled) {
			st = tasks.Cancelled
		}
		if st == tasks.Failed && e.retryForModel(ctx, t, err) {
			out, _ := e.Tasks.Get(ctx, t.ID)
			return out
		}
		_ = e.Tasks.Finish(ctx, t.ID, st, "", err.Error(), "", t.Tainted)
		out, _ := e.Tasks.Get(ctx, t.ID)
		return out
	}
	p := e.profile(ctx)
	var sess *Session
	var err error
	if t.SessionID != nil {
		sess, err = e.Sessions.Get(tctx, *t.SessionID, "", "", "")
	} else {
		sess, err = e.Sessions.Create(tctx, p.Name, "task", "", t.ID)
		if err == nil {
			_ = e.Tasks.SetSession(tctx, t.ID, sess.ID)
			sid := sess.ID
			t.SessionID = &sid
		}
	}
	if err != nil {
		return fail(err)
	}
	// A restart-requeued task (restarts > 0, RequeueRunning) resumes the same session it had before, tool
	// calls and all — it must not treat whatever it was doing as unstarted. A note in the session, not a
	// rewritten instruction, tells it to reconcile before repeating anything with a real effect.
	if t.Restarts > 0 {
		if hist, herr := e.Sessions.Messages(tctx, sess.ID); herr == nil && len(hist) > 0 {
			note := e.reconcileNote(tctx, t, p.Name, hist)
			_, _ = e.Sessions.Append(tctx, sess.ID, Msg{Message: llm.Message{Role: "user", Content: note}, Provenance: "system"})
		}
	}
	input := t.Input
	skillCovered := false
	{
		base := input // the skill is matched on what was asked, not on extra notes appended to it
		var sn string
		sn, skillCovered = e.skillNote(tctx, base, t.ID)
		input += sn
	}
	if routineTask(t) {
		if settings.Load(tctx, e.Settings, settings.KeyAutonomy, settings.DefaultAutonomy()).QuietNotices() {
			input += reportingRule
		}
		if p.Model == "" && e.routineModelRef(tctx, t) == "role:fast" {
			input += escalationHint
		}
	}
	if (t.WakeAt != nil || t.WakeNote != "") && !strings.HasPrefix(t.WakeNote, modelRetryNote) { // it went to sleep earlier: this run is its wake-up, in the same session
		input = fmt.Sprintf("[system] You went to sleep (%s) and are awake again — it is now %s. Continue the task from where you stopped: check what you were waiting for, then carry on, sleep again if it is not ready yet, or finish.", firstNonEmptyStr(t.WakeNote, "waiting"), time.Now().Format("2 Jan 15:04"))
		e.Tasks.ClearWake(tctx, t.ID)
	}
	prov := "agent"
	if t.FromKind == "cron" || t.FromKind == "intent" || t.FromKind == "system" {
		prov = "system"
	}
	spec := RunSpec{Profile: p, Session: sess, Task: &t, Input: input, Provenance: prov,
		Channel: "task", Depth: t.Depth,
		Interactive: t.Depth == 0 && (t.FromKind == "user" || t.FromKind == "telegram"),
		// a task born tainted (a tracker event fired a cron, a tainted parent forked a subtask)
		// starts its run that way, so its own gates arm — taint must not reset at the task boundary
		Tainted: t.Tainted}
	if t.Depth > 0 {
		// a spawned sub-run (see subtask.go): it owes its parent one finished answer and cannot
		// reach the user; the preamble is derived from the task tree, so a restarted or woken
		// child picks it up again the same way
		spec.Preamble = subRunPreamble
	}
	res, err := e.Run(tctx, spec)
	if err != nil {
		return fail(err)
	}
	if res.Sleep != nil { // the agent chose to wait: the task goes back to the queue with a wake-up time, session kept
		if serr := e.Tasks.Sleep(ctx, t.ID, res.Sleep.Until, res.Sleep.Reason); serr != nil {
			return fail(serr)
		}
		out, _ := e.Tasks.Get(ctx, t.ID)
		return out
	}
	if res.Aborted != "" && res.NeedsInput == "" && tctx.Err() == nil && e.autoRetryOn(tctx) && !strings.HasPrefix(res.Aborted, "token budget") { // a retry would only spend it again
		res, _ = e.recoverRun(tctx, t, p, sess, res, spec)
	}
	switch {
	case res.NeedsInput != "":
		_ = e.Tasks.Finish(ctx, t.ID, tasks.WaitingInput, res.Text, "", res.NeedsInput, res.Tainted)
	case res.Aborted != "": // budget exhausted or stopped by the loop guard: a partial result, not a real answer
		_ = e.Tasks.Finish(ctx, t.ID, tasks.Partial, res.Text, res.Aborted, "", res.Tainted)
		e.maybeReviseSkill(ctx, t, res, skillCovered) // a skill this run was given gets a chance to learn from it
		if t.Depth == 0 && (t.FromKind == "user" || t.FromKind == "telegram") {
			e.NotifyHousekeeping(ctx, "error", p.Name+": stopped before finishing", Notice{Agent: p.Name, Level: "attention", Text: fmt.Sprintf("“%s” stopped before finishing (%s). Open Today → Needs your attention to review what happened and choose how to proceed.", textutil.Brief(t.Title, 60), res.Aborted)}, false)
		}
	default:
		_ = e.Tasks.Finish(ctx, t.ID, tasks.Done, res.Text, "", "", res.Tainted)
		e.maybeLearnSkill(ctx, t, res, skillCovered)
		e.maybeReviseSkill(ctx, t, res, skillCovered) // only when the answer itself says the skill did not work (skillrevise.go)
	}
	out, _ := e.Tasks.Get(ctx, t.ID)
	if e.OnTaskDone != nil && out.Status == tasks.Done {
		e.OnTaskDone(ctx, out)
	}
	// autonomous top-level tasks report back to the user unless the agent stays silent
	if t.Depth == 0 && (t.FromKind == "cron" || t.FromKind == "intent" || t.FromKind == "system") && res.NeedsInput == "" {
		txt := strings.TrimSpace(res.Text)
		if txt != "" && !strings.HasPrefix(txt, "[partial") && e.worthTelling(ctx, t, txt) {
			e.Notify(ctx, Notice{Agent: p.Name, Text: txt, Level: "info", Topic: t.NotifyTopic, Kind: t.FromKind, Title: t.Title, Ref: fmt.Sprintf("task:%d", t.ID)})
		}
	}
	return out
}

// CancelTask stops one task, then (via cancelDescendants) anything still queued or running under it,
// so stopping a top-level user request takes its whole tree down with it.
func (e *Engine) CancelTask(ctx context.Context, id int64) error {
	err := e.cancelOne(ctx, id)
	e.cancelDescendants(id)
	return err
}

// cancelOne stops a single task's own context and marks it cancelled, without touching its children.
func (e *Engine) cancelOne(ctx context.Context, id int64) error {
	e.mu.Lock()
	c := e.cancels[id]
	e.mu.Unlock()
	if c != nil {
		c()
	}
	t, err := e.Tasks.Get(ctx, id)
	if err != nil {
		return err
	}
	if !t.Terminal() {
		return e.Tasks.Cancel(ctx, id)
	}
	return nil
}

// routineTask reports whether a task is a routine autonomous job: a cron or a standing intent run (top level).
func routineTask(t tasks.Task) bool {
	return t.Depth == 0 && (t.FromKind == "cron" || t.FromKind == "intent")
}

// routineBaseRef is the model a routine job runs on by the user's settings alone (see settings.Autonomy.RoutineModel), ""
// meaning the agent's default.
func (e *Engine) routineBaseRef(ctx context.Context, t tasks.Task) string {
	if !routineTask(t) || e.LLM == nil {
		return ""
	}
	ref := settings.Load(ctx, e.Settings, settings.KeyAutonomy, settings.DefaultAutonomy()).RoutineModelRef()
	switch settings.Load(ctx, e.Settings, settings.KeyModelActions, settings.ModelActions{}).Choice["routine"] { // the per-action list wins when it says something
	case "main":
		return ""
	case "aux":
		ref = "role:fast"
	}
	if ref == "role:fast" && e.LLM.RoleRef(ctx, "fast") == "" {
		return "" // no fast model configured: nothing cheaper to use
	}
	return ref
}

// routineModelRef is the model a routine job runs on now.
func (e *Engine) routineModelRef(ctx context.Context, t tasks.Task) string {
	return e.routineBaseRef(ctx, t)
}

// reportingRule is added to what a cron or standing intent is asked to do: the reply is delivered to the user as a notification,
// so a run that found nothing must say nothing.
const reportingRule = "\n\n[Reporting rule] Your final reply is sent to the user as a notification. Follow the user's requested reporting schedule, including periodic updates when explicitly requested. Otherwise, if the thing the user wants to hear about did not happen (the condition is not met, nothing new, nothing changed, nothing found), reply with exactly NO_REPLY and nothing else. Report failures needing attention and meaningful changes concisely."

// escalationHint is added to routine jobs that run on the small model: it may ask the main model, but only when it needs to.
const escalationHint = "\n\n[Small model] You are running on a small, cheap model because this is routine checking. Do the routine steps yourself. When you are genuinely unsure — how to read an odd page, whether a listing really matches, what to conclude — call core_escalate(question, details) once to ask the stronger model, instead of guessing; do not escalate for ordinary steps."

var noReplyRe = regexp.MustCompile(`(?i)\bNO_REPLY\b`)

// silentReply: the agent chose silence — NO_REPLY anywhere in its reply, not only as the whole reply (models often write a
// sentence about finding nothing and then add NO_REPLY).
func silentReply(txt string) bool { return noReplyRe.MatchString(txt) }

const worthTellingPrompt = `A background agent (a scheduled job or a watch the user set up) produced the message below for the user. Decide whether it deserves to interrupt them.
tell = false for: nothing found, nothing changed, the condition the user cares about is not met, "checked, all fine", status-only reports, apologies or restatements of the task.
tell = true for: something the user asked to hear about actually happened (a price dropped under the threshold, a release appeared, a new item matched), a failure that needs the user, a periodic digest or report the user asked for, the outcome of an action that was taken.
Answer JSON only: {"tell":true|false}`

// worthTelling decides whether an autonomous run's reply is delivered. It fails open: if anything is unclear or the check cannot
// run, the user is told.
func (e *Engine) worthTelling(ctx context.Context, t tasks.Task, txt string) bool {
	if silentReply(txt) {
		return false
	}
	if !settings.Load(ctx, e.Settings, settings.KeyAutonomy, settings.DefaultAutonomy()).QuietNotices() || e.LLM == nil || e.LLM.RoleRef(ctx, "fast") == "" {
		return true
	}
	var out struct {
		Tell *bool `json:"tell"`
	}
	cctx, cancel := context.WithTimeout(ctx, llmCallTimeout)
	defer cancel()
	if err := e.LLM.CompleteJSON(cctx, e.LLM.ActionRef(cctx, "notice_filter", "fast"), worthTellingPrompt, "WHAT THE JOB WAS ASKED:\n"+textutil.Brief(t.Input, 700)+"\n\nMESSAGE:\n"+textutil.Brief(txt, 1500), &out); err != nil || out.Tell == nil {
		return true
	}
	return *out.Tell
}

// autonomousRoot returns the root task of a task tree when that root is a cron or standing-intent run.
func (e *Engine) autonomousRoot(ctx context.Context, taskID int64) (tasks.Task, bool) {
	t, err := e.Tasks.Get(ctx, taskID)
	if err != nil {
		return tasks.Task{}, false
	}
	if t.RootID != 0 && t.RootID != t.ID {
		if r, rerr := e.Tasks.Get(ctx, t.RootID); rerr == nil {
			t = r
		}
	}
	if t.FromKind == "cron" || t.FromKind == "intent" {
		return t, true
	}
	return tasks.Task{}, false
}

// A scheduled or automatic job that fails because the model is not there (LM Studio has unloaded it, the server is restarting) did not
// get a chance to run, so it waits and tries again instead of being lost until its next day. The wake-up note carries the count; after
// the last attempt the user is told once, and the failure stands.
const (
	modelRetryNote = "model unavailable"
	modelRetries   = 3
)

func modelUnavailable(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "no models loaded") || strings.Contains(m, "connection refused") || strings.Contains(m, "model is unloaded") || strings.Contains(m, "failed to load model")
}

func (e *Engine) retryForModel(ctx context.Context, t tasks.Task, err error) bool {
	if t.Depth != 0 || (t.FromKind != "cron" && t.FromKind != "intent" && t.FromKind != "system") || !modelUnavailable(err) {
		return false
	}
	n := 0
	if rest, ok := strings.CutPrefix(t.WakeNote, modelRetryNote+" (retry "); ok {
		n, _ = strconv.Atoi(strings.SplitN(rest, "/", 2)[0])
	}
	if n >= modelRetries {
		e.NotifyHousekeeping(ctx, "error", t.ToAgent+": the model was not available", Notice{Agent: t.ToAgent, Level: "attention",
			Text: fmt.Sprintf("“%s” could not run: the model is not loaded (tried %d times over about an hour). Load it in LM Studio; it runs again at its next time, or start it by hand.", textutil.Brief(t.Title, 60), n+1)}, false)
		return false
	}
	note := fmt.Sprintf("%s (retry %d/%d)", modelRetryNote, n+1, modelRetries)
	return e.Tasks.Sleep(ctx, t.ID, time.Now().Add(time.Duration(n+1)*10*time.Minute), note) == nil
}
