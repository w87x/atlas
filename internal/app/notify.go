package app

import (
	"atlas/internal/textutil"
	"atlas/internal/tools/builtin"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"atlas/internal/agent"
	"atlas/internal/maint"
	"atlas/internal/notify"
	"atlas/internal/settings"
	"atlas/internal/tasks"
)

var notifiedTasks sync.Map // task id → struct{}: unrecoverable failures are reported once

// Notify records a notification and, when configured for its kind, pushes it to macOS/Telegram.
func (a *App) Notify(kind, level, title, text string) { a.notifyRef(kind, level, title, text, "") }

// NotifySeen broadcasts a low-noise, routine event (e.g. "a device connected") straight to open tabs —
// gated by the same per-kind settings toggle as Notify, but never written to the notification bell.
// Something like every reconnect from the user's own phone would otherwise pile up in the bell and bury
// things that actually need attention; a live tab can show it as a toast or a hover detail instead.
func (a *App) NotifySeen(kind string, data map[string]any) {
	if !a.Ready() {
		return
	}
	cfg := settings.Load(context.Background(), a.Settings, settings.KeyNotify, settings.DefaultNotify()).Of(kind)
	if !cfg.Show {
		return
	}
	a.Hub.Broadcast(kind+".seen", data)
}

// notifyRef is Notify with an explicit page hint (e.g. "proposal:12" opens that proposal's review).
func (a *App) notifyRef(kind, level, title, text, ref string) {
	a.storeNotification(kind, level, title, text, ref, true)
}

func (a *App) storeNotification(kind, level, title, text, ref string, external bool) {
	if !a.Ready() {
		return
	}
	ctx := context.Background()
	cfg := settings.Load(ctx, a.Settings, settings.KeyNotify, settings.DefaultNotify()).Of(kind)
	if !cfg.Show {
		return
	}
	if ref == "" {
		ref = map[string]string{"cron": "autonomy", "intent": "autonomy", "ask": "chat", "error": "tasks", "connection": "settings"}[kind]
	}
	it, err := a.Notifs.Add(ctx, notify.Item{Kind: kind, Level: level, Title: title, Text: text, Ref: ref})
	if err != nil {
		return
	}
	a.Hub.Broadcast("notification", it)
	if external && cfg.External && kind != "ask" { // asks are already delivered by the sinks themselves
		a.Engine.NotifySinks(ctx, agent.Notice{Agent: a.DisplayName(ctx), Text: title + ": " + text, Level: level})
	}
}

// displayedName picks the user-facing name an engine event carries: "agent_display" when the
// event provides one (see Engine.DisplayName), falling back to the internal "agent" id.
func displayedName(m map[string]any) string {
	if who, _ := m["agent_display"].(string); strings.TrimSpace(who) != "" {
		return strings.TrimSpace(who)
	}
	who, _ := m["agent"].(string)
	return who
}

// observe turns backend events into notifications.
func (a *App) observe(typ string, data any) {
	switch typ {
	case "ask.request":
		if m, ok := data.(map[string]any); ok {
			who := displayedName(m)
			txt, _ := m["text"].(string)
			title := who + " needs you"
			if k, _ := m["kind"].(string); k == "confirm" {
				title = who + " asks for approval"
			}
			id, _ := m["id"].(int64)
			go a.notifyRef("ask", "attention", title, txt, fmt.Sprintf("ask:%d", id))
		}
	case "ask.lapsed": // a clarify's wait ran out: the ask is dead, its question lives on as waiting_input
		if m, ok := data.(map[string]any); ok {
			who := displayedName(m)
			txt, _ := m["text"].(string)
			text, ref := "", ""
			if id, _ := m["task"].(int64); id != 0 {
				ref = fmt.Sprintf("task:%d", id) // the question is answerable there now, so the notice points at the task
				text = fmt.Sprintf("“%s” went unanswered past its hour; it now waits in Today → Needs your attention. Answer it there to pick the work back up.", textutil.Cut(txt, 160))
			} else {
				text = fmt.Sprintf("“%s” went unanswered past its hour; ask again in the chat and we'll pick it up.", textutil.Cut(txt, 160))
			}
			go a.notifyRef("ask", "attention", who+" — the question lapsed", text, ref)
		}
	case "ask.done": // answered (in the UI, Telegram, anywhere) or cancelled: its notification is no longer news
		if m, ok := data.(map[string]any); ok {
			if id, _ := m["id"].(int64); id != 0 && a.Ready() {
				go func() {
					if n, _ := a.Notifs.MarkReadRef(context.Background(), fmt.Sprintf("ask:%d", id)); n > 0 {
						a.Hub.Broadcast("notifications.changed", nil)
					}
				}()
			}
		}
	case "task.update":
		t, ok := data.(tasks.Task)
		if !ok || t.Status != tasks.Failed || t.Depth != 0 {
			return // sub-agent failures are handled by their parent; only top-level ones are final
		}
		if _, dup := notifiedTasks.LoadOrStore(t.ID, struct{}{}); dup {
			return
		}
		go a.Notify("error", "error", a.DisplayName(context.Background())+" failed", textutil.Cut(t.Title+": "+t.Error, 300))
	}
}

// cleanupLoop applies the retention settings hourly.
func (a *App) cleanupLoop(ctx context.Context) {
	run := func() { _, _ = a.Cleanup(ctx) }
	select {
	case <-time.After(30 * time.Second):
		run()
	case <-ctx.Done():
		return
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// Cleanup deletes logs and finished tasks past their TTL and prunes old notifications.
func (a *App) Cleanup(ctx context.Context) (maint.Result, error) {
	rt := settings.Load(ctx, a.Settings, settings.KeyRetention, settings.DefaultRetention())
	res, err := maint.Cleanup(ctx, a.DB.Pool, rt.LogsDays, rt.TasksDays, rt.TaskStatuses...)
	_, _ = a.Notifs.Prune(ctx, 30*24*time.Hour)
	_, _ = builtin.PurgeArtifacts(ctx, a.DB.Pool)
	_, _ = builtin.PruneProcesses(ctx, a.DB.Pool)
	a.Engine.PurgeMergedChats(ctx, 30*24*time.Hour) // merged-away chats stay restorable for a month
	a.Metrics.Prune(ctx)
	_, _, _ = builtin.DecayBookmarks(ctx, a.DB.Pool) // self-gating to once/day; safe on every hourly tick
	return res, err
}
