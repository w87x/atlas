package app

import (
	"context"
	"errors"
	"time"

	"assistant/internal/maint"
	"assistant/internal/tasks"
)

// ResetData starts the app over with empty data. scope "data" drops everything the app produced but
// keeps API keys and integrations; "all" drops those too. Running work is cancelled first.
func (a *App) ResetData(ctx context.Context, scope string) error {
	if a.DB == nil {
		return errors.New("not connected to a database")
	}
	for _, st := range []string{tasks.Running, tasks.Queued, tasks.WaitingInput} {
		ts, _ := a.Tasks.List(ctx, tasks.Filter{Status: st, Limit: 500})
		for _, t := range ts {
			_ = a.Engine.CancelTask(ctx, t.ID)
		}
	}
	time.Sleep(300 * time.Millisecond) // let cancelled runs unwind before their tables are emptied
	if err := maint.Reset(ctx, a.DB.Pool, scope, a.Cfg.DataDir); err != nil {
		return err
	}
	a.Settings.Forget() // the reset changed settings behind the store's back
	_ = a.Tools.Load(ctx)
	for _, ev := range []string{"agents.update", "memory.update", "task.update", "briefings.changed", "notifications.changed"} {
		a.Emit(ev, nil)
	}
	a.Emit("status", a.Status(ctx))
	return nil
}
