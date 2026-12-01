package server

import (
	"context"
	"fmt"
	"strings"

	"atlas/internal/app"
	"atlas/internal/maint"
	"atlas/internal/settings"
)

// registerMaint exposes the maintenance the Settings page's Maintenance and Reset cards drive:
// the retention cleanup the app already runs hourly (App.Cleanup), here on demand and optionally
// with one-off day overrides, and the whole-database reset — the destructive one. A reset needs
// no moderation beyond scope validation here: what a wipe means, and the typed confirmation, are
// the UI's business, where the user can see what each scope keeps.
func (s *Server) registerMaint() {
	a := s.App
	// 0 in a field means "the configured retention" — exactly what App.Cleanup reads; anything
	// above zero overrides it for this one run only.
	rpc(s, "maint.cleanup", func(ctx context.Context, r struct {
		LogsDays  int      `json:"logs_days"`  // logs older than this; 0 = the configured logs retention
		TasksDays int      `json:"tasks_days"` // finished tasks older than this; 0 = the configured task retention
		Statuses  []string `json:"statuses"`   // finished-task statuses to remove; empty = the configured ones
	}) (cleanupReply, error) {
		if r.LogsDays <= 0 && r.TasksDays <= 0 && len(r.Statuses) == 0 {
			// the plain button: the full hourly pass, the pruning around it included
			res, err := a.Cleanup(ctx)
			return cleanupReply{Result: res, Summary: cleanupSummary(res)}, err
		}
		// App.Cleanup takes no overrides, so the one-off sweep runs maint.Cleanup itself over the
		// same settings, leaving the extra pruning (notifications, artifacts…) to the hourly tick.
		rt := settings.Load(ctx, a.Settings, settings.KeyRetention, settings.DefaultRetention())
		if r.LogsDays > 0 {
			rt.LogsDays = r.LogsDays
		}
		if r.TasksDays > 0 {
			rt.TasksDays = r.TasksDays
		}
		if len(r.Statuses) > 0 {
			rt.TaskStatuses = r.Statuses
		}
		res, err := maint.Cleanup(ctx, a.DB.Pool, rt.LogsDays, rt.TasksDays, rt.TaskStatuses...)
		return cleanupReply{Result: res, Summary: cleanupSummary(res)}, err
	})
	rpc(s, "maint.reset", func(ctx context.Context, r struct {
		Scope string `json:"scope"` // maint's "data" (keep the wiring) or "all" (fresh install)
	}) (bool, error) {
		scope, err := resetScope(r.Scope)
		if err != nil {
			return false, err
		}
		return true, a.ResetData(ctx, scope)
	})
	// ops.doctor runs the one-shot self-diagnostic (App.Doctor): every subsystem checked, each
	// failure reported as data instead of an error — the UI's Diagnostics panel renders it. The
	// report cannot fail to arrive; a broken check is itself a finding.
	rpc(s, "ops.doctor", func(ctx context.Context, _ none) (app.DoctorReport, error) {
		return a.Doctor(ctx), nil
	})
}

// cleanupReply is what maint.cleanup hands back: the removal counts, plus the sentence the UI toasts.
type cleanupReply struct {
	maint.Result
	Summary string `json:"summary"`
}

// cleanupSummary says what a cleanup removed, leaving the zero counts out: a toast reading
// "0 log entries, 0 tasks" tells the user nothing that "nothing to remove" does not.
func cleanupSummary(r maint.Result) string {
	var parts []string
	for _, c := range []struct {
		n         int
		one, many string
	}{
		{r.Logs, "log entry", "log entries"},
		{r.Tasks, "task", "tasks"},
		{r.Sessions, "session", "sessions"},
	} {
		if c.n > 0 {
			word := c.many
			if c.n == 1 {
				word = c.one
			}
			parts = append(parts, fmt.Sprintf("%d %s", c.n, word))
		}
	}
	if len(parts) == 0 {
		return "Nothing past the retention yet"
	}
	return "Removed " + strings.Join(parts, ", ")
}

// resetScope checks the one thing the server moderates about a reset: that the scope names a
// wipe maint knows how to do.
func resetScope(scope string) (string, error) {
	if scope != maint.ScopeData && scope != maint.ScopeAll {
		return "", fmt.Errorf("scope must be %q or %q", maint.ScopeData, maint.ScopeAll)
	}
	return scope, nil
}
