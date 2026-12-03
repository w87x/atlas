package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/tools"
)

// ── asks (clarifications & confirmations) ──────────────────────────────────

type pendingAsk struct {
	ID    int64          `json:"id"`
	Q     tools.Question `json:"q"`
	Run   RunInfo        `json:"run"`
	ch    chan string
	Since time.Time `json:"since"`
}

// How long an ask waits for the user before it lapses. A clarify that lapses is converted, not
// lost: the run ends needing input, the task parks in waiting_input carrying the question, and the
// ask.lapsed event tells the user where it lives (see app/notify.go). A confirm that lapses counts
// as a denial — that is the answer the tool reports. Vars, so tests can make the wait short.
var (
	clarifyAskTimeout = 60 * time.Minute
	confirmAskTimeout = 10 * time.Minute
)

// parkedQuestion is what a task records as the waiting_input question for an ask that never got
// answered: the pending question itself, or the standing fallback when its row lost the text.
// name is the display name the fallback speaks with.
func parkedQuestion(name, q string) string {
	if q = strings.TrimSpace(q); q != "" {
		return q
	}
	return name + " restarted while waiting for your confirmation on a risky action; review before continuing."
}

func (e *Engine) ask(ctx context.Context, info RunInfo, q tools.Question) (answer string, resultErr error) {
	resume := llm.SuspendInteractive(ctx)
	defer resume()
	pa := &pendingAsk{ID: e.askSeq.Add(1), Q: q, Run: info, ch: make(chan string, 1), Since: time.Now()}
	e.mu.Lock()
	e.asks[pa.ID] = pa
	e.mu.Unlock()
	display := e.DisplayName(ctx)
	// "agent" is the internal id (always Atlas); "agent_display" is the user-facing name the UI shows.
	// "is_chat" means the ask was born on any chat channel — the web chat, a Telegram conversation, or
	// "task" for a task-born question like the onboarding interview — not that the web chat owns it:
	// a task-channel ask renders pinned above the chat composer too (see web's chatAsks.js).
	e.Emit("ask.request", map[string]any{"id": pa.ID, "run": info.ID, "agent": info.Agent, "agent_display": display, "kind": q.Kind, "text": q.Text,
		"options": q.Options, "items": q.Items, "tool": q.Tool, "args": q.Args, "since": pa.Since.UnixMilli(),
		"is_chat": info.ChatChannel != "", "chat_topic": info.ChatTopic, "chat_channel": info.ChatChannel})
	// persisted so a restart while this is outstanding is reconciled on the next start instead of silently
	// vanishing (see ReconcilePendingAsks); best-effort — losing this row only means a worse restart
	// experience, never a lost answer channel, so a DB hiccup here must not fail the ask itself.
	if e.DB != nil {
		var taskID *int64
		if info.TaskID != 0 {
			taskID = &info.TaskID
		}
		// a form (or any ask without top-level choices) carries nil options: pgx sends that as NULL,
		// the NOT NULL column would reject it and the rescue row would silently never exist — the
		// empty slice is what the schema means (imgs in session.go is the same class of fix)
		opts := q.Options
		if opts == nil {
			opts = []string{}
		}
		_, _ = e.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO pending_asks(id,run_id,task_id,agent,kind,question,options,tool,args) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			pa.ID, info.ID, taskID, info.Agent, q.Kind, q.Text, opts, q.Tool, q.Args)
	}
	for _, s := range e.Sinks {
		// the display name, not the internal id: sinks render this string (macOS's "… needs you", Telegram's "… asks")
		go s.AskUser(context.WithoutCancel(ctx), pa.ID, display, q)
	}
	timedOut := false
	outcome := "answered"
	defer func() {
		e.mu.Lock()
		delete(e.asks, pa.ID)
		e.mu.Unlock()
		if resultErr != nil {
			outcome = "cancelled"
			if timedOut {
				outcome = "timed_out"
			}
		}
		if e.DB != nil {
			var taskID *int64
			if info.TaskID != 0 {
				taskID = &info.TaskID
			}
			_, _ = e.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO ask_history(run_id,task_id,agent,kind,question,answer,outcome,channel,topic,asked_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				info.ID, taskID, info.Agent, q.Kind, q.Text, answer, outcome, info.ChatChannel, info.ChatTopic, pa.Since)
			_, _ = e.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM pending_asks WHERE id=$1`, pa.ID)
		}
		e.Emit("ask.done", map[string]any{"id": pa.ID, "outcome": outcome})
	}()
	timeout := clarifyAskTimeout
	if q.Kind == "confirm" {
		timeout = confirmAskTimeout
	}
	select {
	case a := <-pa.ch:
		return a, nil
	case <-time.After(timeout):
		timedOut = true
		if q.Kind == "confirm" {
			return "", errors.New("no answer from the user (timed out)")
		}
		// a clarify lapsed: end the run needing input so the task parks in waiting_input carrying the
		// question, and tell the user where it went instead of letting it vanish from every surface
		e.Emit("ask.lapsed", map[string]any{"id": pa.ID, "run": info.ID, "agent": info.Agent, "agent_display": display, "task": info.TaskID,
			"kind": q.Kind, "text": q.Text, "since": pa.Since.UnixMilli(),
			"is_chat": info.ChatChannel != "", "chat_topic": info.ChatTopic, "chat_channel": info.ChatChannel})
		return "", &tools.NeedsInput{Question: parkedQuestion(display, q.Text)}
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// AnswerAsk resolves a pending ask; it reports whether the ask existed.
func (e *Engine) AnswerAsk(id int64, answer string) bool {
	e.mu.Lock()
	pa := e.asks[id]
	e.mu.Unlock()
	if pa == nil {
		return false
	}
	select {
	case pa.ch <- answer:
	default:
	}
	return true
}

// ReconcilePendingAsks runs once at startup, before RequeueRunning. Any row still in pending_asks at this
// point is necessarily orphaned — the in-memory channel it was waiting on died with the previous process —
// so it cannot simply be "answered". Its task (if any) is moved to waiting_input carrying the actual
// question that was pending, so the user sees precisely what Atlas was asking instead of the task silently
// restarting from its original input as if nothing had happened. A row with no task has nothing to
// reconcile into; it is just cleared (ReconcileOnStop, which knows the ask's chat channel, is the pass
// that leaves a visible note in a conversation — at boot the row no longer says which one it was).
func (e *Engine) ReconcilePendingAsks(ctx context.Context) (int, error) {
	if e.DB == nil {
		return 0, nil
	}
	rows, err := e.DB.Query(ctx, `SELECT id, task_id, question FROM pending_asks`)
	if err != nil {
		return 0, err
	}
	type row struct {
		id       int64
		taskID   *int64
		question string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.taskID, &r.question); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, r)
	}
	rows.Close()
	n := 0
	for _, r := range pending {
		if r.taskID != nil {
			tk, _ := e.Tasks.Get(ctx, *r.taskID) // parking a question must not launder the run's taint away
			_ = e.Tasks.Finish(ctx, *r.taskID, tasks.WaitingInput, "", "", parkedQuestion(e.DisplayName(ctx), r.question), tk.Tainted)
		}
		if _, err := e.DB.Exec(ctx, `DELETE FROM pending_asks WHERE id=$1`, r.id); err == nil {
			n++
		}
	}
	return n, nil
}

// ReconcileOnStop is the stop-time companion of ReconcilePendingAsks: it runs during the graceful-stop
// sequence, before the database closes, while the asks still in memory only live until the process exits.
// Each becomes durable state the next boot can serve — one with a task parks in waiting_input carrying
// its question (the same conversion the boot-time reconcile applies later, as a second belt for rows
// this pass cannot see); a chat-born one with no task gets a visible farewell in its conversation
// instead of vanishing from every surface. Converted asks are dropped from the registry and their
// pending_asks rows cleared, so nothing double-parks on the next start. It returns how many asks (and
// stray rows) were converted, for logging.
func (e *Engine) ReconcileOnStop(ctx context.Context) (int, error) {
	if e.DB == nil {
		return 0, nil
	}
	e.mu.Lock()
	pending := make([]*pendingAsk, 0, len(e.asks))
	for _, pa := range e.asks {
		pending = append(pending, pa)
		delete(e.asks, pa.ID) // no surface can answer them any more; the process exits with their waits
	}
	e.mu.Unlock()
	n := 0
	for _, pa := range pending {
		if e.parkAsk(ctx, pa) {
			n++
		}
	}
	// rows left in the table without a live ask (an insert whose row outlived its goroutine, a previous
	// hard crash's leftovers) get the boot-time conversion now rather than after the next start
	rest, err := e.ReconcilePendingAsks(ctx)
	return n + rest, err
}

// parkAsk converts one still-live ask into state the next boot can serve and clears its pending_asks
// row so the boot reconcile does not convert it twice. It reports whether it found anywhere durable
// to park it.
func (e *Engine) parkAsk(ctx context.Context, pa *pendingAsk) bool {
	name := e.DisplayName(ctx)
	switch {
	case e.Tasks != nil && pa.Run.TaskID != 0:
		tk, _ := e.Tasks.Get(ctx, pa.Run.TaskID) // parking a question must not launder the run's taint away
		if err := e.Tasks.Finish(ctx, pa.Run.TaskID, tasks.WaitingInput, "", "", parkedQuestion(name, pa.Q.Text), tk.Tainted); err != nil {
			return false
		}
	case pa.Run.ChatChannel != "":
		e.parkChatAsk(ctx, pa, name)
	default:
		return false // nothing durable to park it in (a background confirm with no task); its row falls to the sweep below
	}
	_, _ = e.DB.Exec(ctx, `DELETE FROM pending_asks WHERE id=$1`, pa.ID)
	return true
}

// PendingAsks snapshots the asks waiting for the user. "agent" is the internal id (always Atlas);
// "agent_display" is the user-facing name the UI shows. "is_chat" means the ask was born on any chat
// channel — web, a Telegram conversation, or "task" for a task-born question — not that the web chat
// owns it: a task-channel ask renders pinned above the chat composer too (see web's chatAsks.js).
func (e *Engine) PendingAsks() []map[string]any {
	display := e.DisplayName(context.Background()) // once, not per ask — the settings read is cached anyway
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []map[string]any
	for _, pa := range e.asks {
		out = append(out, map[string]any{"id": pa.ID, "run": pa.Run.ID, "agent": pa.Run.Agent, "agent_display": display, "kind": pa.Q.Kind, "text": pa.Q.Text,
			"options": pa.Q.Options, "items": pa.Q.Items, "tool": pa.Q.Tool, "args": pa.Q.Args, "since": pa.Since.UnixMilli(),
			"is_chat": pa.Run.ChatChannel != "", "chat_topic": pa.Run.ChatTopic, "chat_channel": pa.Run.ChatChannel})
	}
	return out
}
