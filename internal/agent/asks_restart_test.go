package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/tools"
)

// A sink that records what it was asked to show, the way macOS/Telegram render it.
type recSink struct {
	mu     sync.Mutex
	agents []string
}

func (r *recSink) Notice(ctx context.Context, n Notice) {}

func (r *recSink) AskUser(ctx context.Context, id int64, agent string, q tools.Question) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents = append(r.agents, agent)
}

func (r *recSink) asks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.agents...)
}

// startAsk parks e.ask of q on its own cancellable context and waits until the ask is registered
// and its pending_asks row persisted. The cancel func ends the wait (the test normally parks or
// answers the ask first, and the ask goroutine must not outlive the test's database).
func startAsk(t *testing.T, e *Engine, info RunInfo, q tools.Question) (id int64, cancel context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _, _ = e.ask(ctx, info, q) }()
	waitFor(t, 10*time.Second, func() bool { return len(e.PendingAsks()) > 0 })
	pending := e.PendingAsks()
	pa, _ := pending[0]["id"].(int64)
	waitFor(t, 10*time.Second, func() bool { // the row lands right after registration; settle before asserting it
		var n int
		_ = e.DB.QueryRow(context.Background(), `SELECT count(*) FROM pending_asks WHERE id=$1`, pa).Scan(&n)
		return n == 1
	})
	return pa, cancel
}

// DisplayName is the personality display name when set, the fixed Atlas otherwise — and stays the
// fixed name for an engine with no settings store at all.
func TestDisplayNameFollowsPersonality(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if got := h.e.DisplayName(ctx); got != AtlasName {
		t.Fatalf("no personality set: DisplayName = %q, want %q", got, AtlasName)
	}
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute", Voice: "dry"}); err != nil {
		t.Fatal(err)
	}
	if got := h.e.DisplayName(ctx); got != "Wintermute" {
		t.Fatalf("DisplayName = %q, want Wintermute", got)
	}
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "   "}); err != nil {
		t.Fatal(err)
	}
	if got := h.e.DisplayName(ctx); got != AtlasName {
		t.Fatalf("blank personality must fall back to %q, got %q", AtlasName, got)
	}
	// the raw engine used by other tests has no settings store: no panic, the fixed name
	if got := NewEngine(Deps{}).DisplayName(ctx); got != AtlasName {
		t.Fatalf("engine without settings must say %q, got %q", AtlasName, got)
	}
}

// The ask wire keeps the internal id in "agent" while the display name rides in the new
// "agent_display" — in the ask.request event, the PendingAsks snapshot, and what sinks render.
func TestAskPayloadCarriesDisplayName(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	events := make(chan map[string]any, 4)
	h.e.Emit = func(typ string, data any) {
		if typ == "ask.request" {
			events <- data.(map[string]any)
		}
	}
	sink := &recSink{}
	h.e.Sinks = []NoticeSink{sink}
	_, cancel := startAsk(t, h.e, RunInfo{ID: 42, Agent: AtlasName, ChatChannel: "web", ChatTopic: "c2"}, tools.Question{Kind: "clarify", Text: "Which one?"})
	defer cancel()

	select {
	case ev := <-events:
		if ev["agent"] != AtlasName {
			t.Fatalf("agent field must stay the internal id %q, got %v", AtlasName, ev["agent"])
		}
		if ev["agent_display"] != "Wintermute" {
			t.Fatalf("agent_display = %v, want Wintermute", ev["agent_display"])
		}
	default:
		t.Fatal("ask.request not emitted")
	}
	for _, pa := range h.e.PendingAsks() {
		if pa["agent_display"] != "Wintermute" {
			t.Fatalf("snapshot agent_display = %v", pa["agent_display"])
		}
	}
	// sinks render the name the user chose, so their notifications read "Wintermute …" not "Atlas …"
	waitFor(t, 5*time.Second, func() bool { return len(sink.asks()) > 0 })
	for _, ag := range sink.asks() {
		if ag != "Wintermute" {
			t.Fatalf("sink was handed %q, want the display name Wintermute", ag)
		}
	}
}

// ReconcileOnStop parks a still-pending ask that has a task: the task turns waiting_input
// carrying the question, the pending_asks row is cleared, and the second belt (the boot-time
// reconcile over left-over rows) finds nothing left to convert.
func TestReconcileOnStopParksTaskAsk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "plan the media move", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}

	_, cancel := startAsk(t, h.e, RunInfo{ID: 42, Agent: AtlasName, TaskID: task.ID}, tools.Question{Kind: "clarify", Text: "Which NAS volume should the media land on?"})
	defer cancel()
	if n, err := h.e.ReconcileOnStop(ctx); err != nil || n != 1 {
		t.Fatalf("ReconcileOnStop = %d, %v; want 1, nil", n, err)
	}
	out, err := h.e.Tasks.Get(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != tasks.WaitingInput {
		t.Fatalf("task status = %q, want waiting_input", out.Status)
	}
	if out.Question != "Which NAS volume should the media land on?" {
		t.Fatalf("waiting_input must carry the question, got %q", out.Question)
	}
	var rows int
	_ = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM pending_asks`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("pending_asks must be cleared, got %d row(s)", rows)
	}
	if got := len(h.e.PendingAsks()); got != 0 {
		t.Fatalf("in-memory asks must be unregistered, got %d", got)
	}
	if more, err := h.e.ReconcileOnStop(ctx); err != nil || more != 0 {
		t.Fatalf("a second pass must find nothing: %d, %v", more, err)
	}

	// an ask whose question text was lost still parks, with the display-name fallback
	task2, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "risky op", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, cancel2 := startAsk(t, h.e, RunInfo{ID: 43, Agent: AtlasName, TaskID: task2.ID}, tools.Question{Kind: "confirm", Text: ""})
	defer cancel2()
	if _, err := h.e.ReconcileOnStop(ctx); err != nil {
		t.Fatal(err)
	}
	out2, _ := h.e.Tasks.Get(ctx, task2.ID)
	if out2.Status != tasks.WaitingInput || !strings.Contains(out2.Question, "Wintermute restarted while waiting") {
		t.Fatalf("fallback parking: status=%q question=%q", out2.Status, out2.Question)
	}
}

// A web-chat ask with no task dies visibly: its conversation gains the restart note (with the
// display name and the unanswered question), and its agent context gets the background for the
// next turn there.
func TestReconcileOnStopLeavesRestartNoteInChat(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	_, cancel := startAsk(t, h.e, RunInfo{ID: 7, Agent: AtlasName, ChatChannel: "web", ChatTopic: "c9"},
		tools.Question{Kind: "clarify", Text: "Which release did you mean?"})
	defer cancel()
	if n, err := h.e.ReconcileOnStop(ctx); err != nil || n != 1 {
		t.Fatalf("ReconcileOnStop = %d, %v; want 1, nil", n, err)
	}

	hist, err := h.e.ChatHistory(ctx, "web", "c9", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range hist {
		if m.Role == "system" && strings.Contains(m.Text, "Wintermute restarted before your answer arrived") &&
			strings.Contains(m.Text, "Which release did you mean?") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the conversation must gain the restart note with the question, got: %+v", hist)
	}
	sess, err := h.e.Sessions.Chat(ctx, AtlasName, ChatKey("web", "c9"))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := h.e.Sessions.Messages(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var note bool
	for _, m := range msgs {
		if m.Provenance == "system" && strings.Contains(m.Content, "restarted before your answer arrived") {
			note = true
		}
	}
	if !note {
		t.Fatalf("the chat's agent context must carry the note for the next turn, got: %+v", msgs)
	}
	var rows int
	_ = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM pending_asks`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("pending_asks must be cleared, got %d row(s)", rows)
	}
}

// When a clarify lapses past the hour, the ask ends as needs-input with the question (so the run
// parks its task in waiting_input), ask_history records "timed_out", and the ask.lapsed event
// tells the app which name and task to notify about. A confirm lapse keeps the old behaviour:
// the plain timeout error the tool reports as a denial.
func TestClarifyLapseBecomesNeedsInputAndEmitsLapsed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Wintermute"}); err != nil {
		t.Fatal(err)
	}
	events := make(chan map[string]any, 8)
	h.e.Emit = func(typ string, data any) {
		if typ == "ask.lapsed" || typ == "ask.done" {
			events <- data.(map[string]any)
		}
	}
	oldClarify, oldConfirm := clarifyAskTimeout, confirmAskTimeout
	clarifyAskTimeout, confirmAskTimeout = 40*time.Millisecond, 40*time.Millisecond
	defer func() { clarifyAskTimeout, confirmAskTimeout = oldClarify, oldConfirm }()

	sess, _ := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "interview me", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	type askResult struct{ err error }
	done := make(chan askResult, 2)
	go func() {
		_, err := h.e.ask(ctx, RunInfo{ID: 9, Agent: AtlasName, TaskID: task.ID}, tools.Question{Kind: "clarify", Text: "How is your homelab laid out?"})
		done <- askResult{err}
	}()

	var lapsed map[string]any
	for lapsed == nil {
		select {
		case ev := <-events:
			if _, ok := ev["outcome"]; ok { // ask.done: the history row below is the real assertion
				continue
			}
			lapsed = ev
		case <-time.After(5 * time.Second):
			t.Fatal("ask.lapsed not emitted")
		}
	}
	if lapsed["agent_display"] != "Wintermute" || lapsed["task"] != task.ID || lapsed["text"] != "How is your homelab laid out?" {
		t.Fatalf("ask.lapsed payload: %+v", lapsed)
	}
	select {
	case r := <-done:
		var ni *tools.NeedsInput
		if !errors.As(r.err, &ni) {
			t.Fatalf("a lapsed clarify must return needs-input, got %v", r.err)
		}
		if ni.Question != "How is your homelab laid out?" {
			t.Fatalf("needs-input must carry the question, got %q", ni.Question)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ask did not return after the lapse")
	}

	waitFor(t, 5*time.Second, func() bool { return len(h.e.PendingAsks()) == 0 })
	var outcome string
	_ = h.e.DB.QueryRow(ctx, `SELECT outcome FROM ask_history WHERE question='How is your homelab laid out?'`).Scan(&outcome)
	if outcome != "timed_out" {
		t.Fatalf("ask_history outcome = %q, want timed_out", outcome)
	}
	var rows int
	_ = h.e.DB.QueryRow(ctx, `SELECT count(*) FROM pending_asks`).Scan(&rows)
	if rows != 0 {
		t.Fatalf("pending_asks must be cleared, got %d row(s)", rows)
	}

	// a confirm that lapses is a denial, not a needs-input: the standing behaviour
	go func() {
		_, err := h.e.ask(ctx, RunInfo{ID: 10, Agent: AtlasName, TaskID: task.ID}, tools.Question{Kind: "confirm", Text: "Allow the shell call?"})
		done <- askResult{err}
	}()
	var cerr error
	select {
	case r := <-done:
		cerr = r.err
	case <-time.After(5 * time.Second):
		t.Fatal("confirm ask never returned")
	}
	if cerr == nil || cerr.Error() != "no answer from the user (timed out)" {
		t.Fatalf("confirm lapse = %v, want the plain timeout error", cerr)
	}
}
