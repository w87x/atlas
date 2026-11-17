package agent

import (
	"context"
	"errors"
	"time"

	"assistant/internal/llm"
	"assistant/internal/tasks"
	"assistant/internal/tools"
)

// ── asks (clarifications & confirmations) ──────────────────────────────────

type pendingAsk struct {
	ID    int64          `json:"id"`
	Q     tools.Question `json:"q"`
	Run   RunInfo        `json:"run"`
	ch    chan string
	Since time.Time `json:"since"`
}

func (e *Engine) ask(ctx context.Context, info RunInfo, q tools.Question) (answer string, resultErr error) {
	resume := llm.SuspendInteractive(ctx)
	defer resume()
	pa := &pendingAsk{ID: e.askSeq.Add(1), Q: q, Run: info, ch: make(chan string, 1), Since: time.Now()}
	e.mu.Lock()
	e.asks[pa.ID] = pa
	e.mu.Unlock()
	e.Emit("ask.request", map[string]any{"id": pa.ID, "run": info.ID, "agent": info.Agent, "kind": q.Kind, "text": q.Text,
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
		_, _ = e.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO pending_asks(id,run_id,task_id,agent,kind,question,options,tool,args) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			pa.ID, info.ID, taskID, info.Agent, q.Kind, q.Text, q.Options, q.Tool, q.Args)
	}
	for _, s := range e.Sinks {
		go s.AskUser(context.WithoutCancel(ctx), pa.ID, info.Agent, q)
	}
	timeout := 60 * time.Minute
	if q.Kind == "confirm" {
		timeout = 10 * time.Minute
	}
	defer func() {
		e.mu.Lock()
		delete(e.asks, pa.ID)
		e.mu.Unlock()
		if e.DB != nil {
			outcome := "answered"
			if resultErr != nil {
				outcome = "cancelled"
				if resultErr.Error() == "no answer from the user (timed out)" {
					outcome = "timed_out"
				}
			}
			var taskID *int64
			if info.TaskID != 0 {
				taskID = &info.TaskID
			}
			_, _ = e.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO ask_history(run_id,task_id,agent,kind,question,answer,outcome,channel,topic,asked_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				info.ID, taskID, info.Agent, q.Kind, q.Text, answer, outcome, info.ChatChannel, info.ChatTopic, pa.Since)
			_, _ = e.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM pending_asks WHERE id=$1`, pa.ID)
		}
		e.Emit("ask.done", map[string]any{"id": pa.ID})
	}()
	select {
	case a := <-pa.ch:
		return a, nil
	case <-time.After(timeout):
		return "", errors.New("no answer from the user (timed out)")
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
// restarting from its original input as if nothing had happened. A task with no ask.Task has nothing to
// reconcile into; its row is just cleared.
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
			q := r.question
			if q == "" {
				q = "Atlas restarted while waiting for your confirmation on a risky action; review before continuing."
			}
			_ = e.Tasks.Finish(ctx, *r.taskID, tasks.WaitingInput, "", "", q)
		}
		if _, err := e.DB.Exec(ctx, `DELETE FROM pending_asks WHERE id=$1`, r.id); err == nil {
			n++
		}
	}
	return n, nil
}

func (e *Engine) PendingAsks() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []map[string]any
	for _, pa := range e.asks {
		out = append(out, map[string]any{"id": pa.ID, "run": pa.Run.ID, "agent": pa.Run.Agent, "kind": pa.Q.Kind, "text": pa.Q.Text,
			"options": pa.Q.Options, "items": pa.Q.Items, "tool": pa.Q.Tool, "args": pa.Q.Args, "since": pa.Since.UnixMilli(),
			"is_chat": pa.Run.ChatChannel != "", "chat_topic": pa.Run.ChatTopic, "chat_channel": pa.Run.ChatChannel})
	}
	return out
}
