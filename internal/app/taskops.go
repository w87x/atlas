package app

import (
	"context"
	"fmt"
	"strings"

	"atlas/internal/tasks"
)

// AnswerTask answers a background task that stopped to ask the user something (waiting_input): the answer
// is queued as a continuation of the same request, in the same session, so the run carries on with its
// history and the question it asked still in context.
func (a *App) AnswerTask(ctx context.Context, id int64, answer string) (*tasks.Task, error) {
	t, err := a.Tasks.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.Status != tasks.WaitingInput {
		return nil, fmt.Errorf("task #%d is %s, not waiting for an answer", t.ID, t.Status)
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return nil, fmt.Errorf("the answer is empty")
	}
	nt, err := a.Engine.Enqueue(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: t.ToAgent, Title: t.Title,
		Input:     "[The user answers your question]" + strings.TrimSpace(fmt.Sprintf("\n%s", answer)),
		SessionID: t.SessionID})
	if err != nil {
		return nil, err
	}
	_ = a.Tasks.Finish(ctx, t.ID, tasks.Done, fmt.Sprintf("answered — continued as task #%d", nt.ID), "", "", t.Tainted)
	// the continuation must not also ask for the same answer and wait forever; the session history carries it
	// if the run asks again, the ordinary waiting_input flow handles it like any other question.
	out, err := a.Tasks.Get(ctx, nt.ID)
	if err != nil {
		return nil, err
	}
	return &out, nil
}
