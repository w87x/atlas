package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"assistant/internal/memory"
	"assistant/internal/settings"
	"assistant/internal/tasks"
	"assistant/internal/testutil"
	"assistant/internal/tools"
)

// harness is a throwaway engine on a fresh database with a scriptable fake model.
type harness struct {
	t    *testing.T
	e    *Engine
	fake *testutil.FakeLLM
	st   *settings.Store
}

func newHarness(t *testing.T) *harness {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	reg := tools.NewRegistry(nil)
	mem := memory.New(d.Pool, r, st)
	e := NewEngine(Deps{DB: d.Pool, LLM: r, Tools: reg, Sessions: NewSessionStore(d.Pool), Tasks: tasks.NewStore(d.Pool),
		Memory: mem, Settings: st})
	e.RegisterTools(reg)
	return &harness{t: t, e: e, fake: fake, st: st}
}

// runTask runs one synchronous task turn of Atlas and returns its result.
func (h *harness) runTask(t *testing.T, text string) (*RunResult, error) {
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: text, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	return h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: text, Provenance: "user"})
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

// msgAt returns the message at index i of a chat request the fake model received; index 0 is the
// system prompt, so tests usually want its content.
func msgAt(req map[string]any, i int) (role, content string, ok bool) {
	ms, _ := req["messages"].([]any)
	if len(ms) <= i {
		return "", "", false
	}
	m, _ := ms[i].(map[string]any)
	r, _ := m["role"].(string)
	c, _ := m["content"].(string)
	return r, c, r != "" && strings.TrimSpace(c) != ""
}
