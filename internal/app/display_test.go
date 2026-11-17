package app

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/agent"
	"atlas/internal/hub"
	"atlas/internal/notify"
	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/tasksum"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// sink recorder for what the app pushes to macOS/Telegram — the place the display name must land.
type recordingSink struct {
	mu      sync.Mutex
	notices []agent.Notice
}

func (r *recordingSink) Notice(ctx context.Context, n agent.Notice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = append(r.notices, n)
}

func (r *recordingSink) AskUser(ctx context.Context, id int64, ag string, q tools.Question) {}

func (r *recordingSink) recorded() []agent.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.Notice(nil), r.notices...)
}

// setupNotices wires the app far enough that notifications persist and sinks run: the store, a
// ready flag and an engine with a recorder sink (the app is never really connected in tests, so
// nothing else happens in the background).
func setupNotices(t *testing.T) (*App, *recordingSink) {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	ts := tasks.NewStore(d.Pool)
	a := &App{Hub: hub.New(), DB: d, Settings: st, LLM: r, Sessions: agent.NewSessionStore(d.Pool), Tasks: ts,
		Notifs: &notify.Store{DB: d.Pool}, TaskSum: &tasksum.Store{DB: d.Pool}}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: ts, Settings: st})
	sink := &recordingSink{}
	a.Engine.Sinks = []agent.NoticeSink{sink}
	a.ready.Store(true)
	return a, sink
}

// pollNotifs waits for a notification whose title contains `want`, then returns all notifications.
func pollNotifs(t *testing.T, a *App, want string) []notify.Item {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var items []notify.Item
	for time.Now().Before(deadline) {
		var err error
		items, _, err = a.Notifs.List(context.Background(), 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if strings.Contains(it.Title, want) {
				return items
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("notification %q never arrived; have %+v", want, items)
	return nil
}

// DisplayName — the app-side helper the notices, titles and static pages use — follows the
// personality display name, falls back to the fixed Atlas when it is unset or blank, and survives
// setup mode (no settings store yet).
func TestAppDisplayName(t *testing.T) {
	a, _ := setupNotices(t)
	ctx := context.Background()
	if got := a.DisplayName(ctx); got != agent.AtlasName {
		t.Fatalf("unset personality must fall back to %q, got %q", agent.AtlasName, got)
	}
	if err := a.Settings.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	if got := a.DisplayName(ctx); got != "Wintermute" {
		t.Fatalf("DisplayName = %q, want Wintermute", got)
	}
	if err := a.Settings.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "  "}); err != nil {
		t.Fatal(err)
	}
	if got := a.DisplayName(ctx); got != agent.AtlasName {
		t.Fatalf("blank personality must fall back to %q, got %q", agent.AtlasName, got)
	}

	bare := &App{} // setup mode, before any database
	if got := bare.DisplayName(ctx); got != agent.AtlasName {
		t.Fatalf("app without settings must say %q, got %q", agent.AtlasName, got)
	}
}

// The notices the app builds carry the display name end to end: external pushes show
// "Wintermute" as the agent, the ask notification titles read "Wintermute needs you", and a
// lapsed clarify points the user at the waiting_input task it became.
func TestNoticesCarryDisplayName(t *testing.T) {
	a, sink := setupNotices(t)
	ctx := context.Background()
	if err := a.Settings.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}

	a.Notify("error", "warning", "Something needs a look", "the details")
	pollNotifs(t, a, "Something needs a look")
	for _, n := range sink.recorded() {
		if n.Agent != "Wintermute" {
			t.Fatalf("external notices must carry the display name, got %q", n.Agent)
		}
	}

	asked := false
	a.Emit("ask.request", map[string]any{"id": int64(5), "agent": "Atlas", "agent_display": "Wintermute", "kind": "clarify", "text": "Which one?"})
	for _, it := range pollNotifs(t, a, "Wintermute needs you") {
		if it.Kind == "ask" && it.Ref == "ask:5" {
			asked = true
		}
	}
	if !asked {
		t.Fatal("the ask notification must read \"Wintermute needs you\" with ref ask:5")
	}

	var lapsed *notify.Item
	a.Emit("ask.lapsed", map[string]any{"id": int64(5), "agent": "Atlas", "agent_display": "Wintermute", "task": int64(9), "kind": "clarify", "text": "Which one?"})
	for _, it := range pollNotifs(t, a, "Wintermute — the question lapsed") {
		if it.Kind == "ask" && strings.Contains(it.Title, "the question lapsed") {
			l := it
			lapsed = &l
		}
	}
	if lapsed == nil || lapsed.Ref != "task:9" {
		t.Fatalf("the lapsed notification must point at the task it lives in, got %+v", lapsed)
	}
}

// Without a personality the same family falls back to "Atlas": the event did not carry
// agent_display, and the internal id speaks.
func TestNoticesFallBackToAtlas(t *testing.T) {
	a, _ := setupNotices(t)
	a.Emit("ask.request", map[string]any{"id": int64(6), "agent": "Atlas", "kind": "confirm", "text": "Allow the shell call?"})
	for _, it := range pollNotifs(t, a, "Atlas asks for approval") {
		if it.Kind == "ask" && it.Ref == "ask:6" {
			return
		}
	}
	t.Fatal("the confirm notification must fall back to \"Atlas asks for approval\"")
}

// The stop-time parking pass turns a task's still-pending ask into waiting_input before the
// database ever closes, so a restart finds its question where it left it instead of a zombie.
// The row stands in for a live in-memory ask (the agent-package tests drive that path; here a
// leftover pending_asks row is what the pass is handed by the time it runs).
func TestParkAsksParksPendingAskBeforeStop(t *testing.T) {
	a, _ := setupNotices(t)
	ctx := context.Background()
	if err := a.Settings.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	sess, err := a.Sessions.Create(ctx, agent.AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: "Atlas", Input: "interview me", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(ctx, `INSERT INTO pending_asks(id,run_id,task_id,agent,kind,question,options,tool,args)
		VALUES(99,1,$1,'Atlas','clarify','How is your homelab laid out?','{}','','')`, task.ID); err != nil {
		t.Fatal(err)
	}

	a.parkAsks()

	out, err := a.Tasks.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != tasks.WaitingInput || out.Question != "How is your homelab laid out?" {
		t.Fatalf("parkAsks must park the interview: status=%q question=%q", out.Status, out.Question)
	}
	var rows int
	if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM pending_asks`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the pending_asks row must be cleared (rows=%d, err=%v)", rows, err)
	}
}
