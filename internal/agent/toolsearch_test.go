package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// A capability that exists but is switched off is a different answer from one that does not exist.
// tool_search used to collapse both into "No matching tools" — true, and useless: the model kept
// rephrasing the search for a thing it could never find (the torrent_search loop). These tests pin
// both discovery paths to name the disabled tool instead.

// dbHarness is a harness whose registry is DB-backed, so SetState (disable a tool) works.
func dbHarness(t *testing.T) *harness {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	reg := tools.NewRegistry(d.Pool)
	mem := memory.New(d.Pool, r, st)
	e := NewEngine(Deps{DB: d.Pool, LLM: r, Tools: reg, Sessions: NewSessionStore(d.Pool), Tasks: tasks.NewStore(d.Pool),
		Memory: mem, Settings: st})
	e.RegisterTools(reg)
	return &harness{t: t, e: e, fake: fake, st: st}
}

// addTorrentTool registers a stand-in for the jackett tool and switches it off.
func addTorrentTool(t *testing.T, h *harness) {
	t.Helper()
	h.e.Tools.Register(&tools.Tool{
		Name: "torrent_search", Category: "jackett", Risk: tools.RiskRead,
		Description: "Search torrent trackers through the local Jackett instance and return the healthiest torrents.",
		Run:         func(context.Context, *tools.Env, json.RawMessage) (string, error) { return "", nil },
	})
	off := false
	if err := h.e.Tools.SetState(context.Background(), "torrent_search", &off, nil); err != nil {
		t.Fatal(err)
	}
}

// runChat runs one synchronous INTERACTIVE chat turn of Atlas — the mode where every non-base tool
// is deferred behind tool_search, which is the path whose honest-error behavior is under test.
func (h *harness) runChat(t *testing.T, text string) (*RunResult, error) {
	t.Helper()
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: text, SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	return h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: text, Provenance: "user", Interactive: true})
}

func TestToolSearchNamesDisabledMatches(t *testing.T) {
	h := dbHarness(t)
	addTorrentTool(t, h)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "tool_search", Arguments: `{"query":"torrent"}`}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runTask(t, "find me a torrent"); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, req := range h.fake.Recorded() {
		got += toolTexts(req) + "\n"
	}
	if !strings.Contains(got, "torrent_search") || !strings.Contains(got, "DISABLED") {
		t.Fatalf("tool_search must name the disabled tool, got tool replies: %s", got)
	}
}

// Loading a tool that is already mounted is a confirmation, never a failure. The taught flow
// ("search, then load") must not break when the model loads a Base tool that every run starts
// with — that refusal is what the model relays to the user as "the tool was not mounted".
func TestDeferredLoadOfAMountedToolIsIdempotent(t *testing.T) {
	h := dbHarness(t)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "tool_search", Arguments: `{"load":"scratchpad_read"}`}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runChat(t, "mount the scratchpad tool"); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, req := range h.fake.Recorded() {
		got += toolTexts(req) + "\n"
	}
	if strings.Contains(got, "not an available") || !strings.Contains(got, "Mounted for this run") {
		t.Fatalf("loading an already-mounted tool must confirm it, got tool replies: %s", got)
	}
}

func TestDeferredLoadOfDisabledToolSaysSo(t *testing.T) {
	h := dbHarness(t)
	addTorrentTool(t, h)
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "tool_search", Arguments: `{"load":"torrent_search"}`}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runChat(t, "find me a torrent"); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, req := range h.fake.Recorded() {
		got += toolTexts(req) + "\n"
	}
	if !strings.Contains(got, "exists but is disabled") {
		t.Fatalf("loading a disabled tool must say it is disabled, got tool replies: %s", got)
	}
}
