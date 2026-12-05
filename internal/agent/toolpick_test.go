package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// newPickEngine builds an engine whose toolset was registered with the tool_pick experiment on
// or off, plus one fake deferred MCP tool to be picked — the same shape tool_search tests use
// (see deferred_test.go), but driven by calling tools directly so the fast model is the only
// model in the loop.
func newPickEngine(t *testing.T, on bool) (*Engine, *testutil.FakeLLM, *settings.Store) {
	t.Helper()
	ctx := context.Background()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	if err := st.Set(ctx, settings.KeyGeneral, settings.General{ToolPick: on}); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(nil)
	e := NewEngine(Deps{DB: d.Pool, LLM: r, Tools: reg, Settings: st})
	e.RegisterTools(reg)
	return e, fake, st
}

// addPickTarget registers a deferred MCP tool that records nothing — tool_pick must never run it,
// only pick and mount it.
func addPickTarget(t *testing.T, e *Engine) {
	t.Helper()
	e.Tools.Register(&tools.Tool{
		Name: "mcp__t__get", Description: "[MCP test] fetch from the test server", Category: "mcp:test",
		Params: tools.Obj("k", tools.Str("k", "the key")), Risk: tools.RiskRead, Auto: true,
		Deferred: true, Untrusted: true, Source: "mcp:12",
		Run: func(_ context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
			t.Error("tool_pick must not execute the picked tool")
			return "must not happen", nil
		},
	})
}

// pickEnv is a tools.Env whose run mounts deferred tools by exact name, recording each mount.
func pickEnv() (*tools.Env, func() []string) {
	var mu sync.Mutex
	var mounted []string
	env := &tools.Env{
		Agent: AtlasName,
		LoadAssignedTool: func(name string) error {
			if name != "mcp__t__get" {
				return fmt.Errorf("%q is not an available deferred tool; find exact tool names with tool_search", name)
			}
			mu.Lock()
			mounted = append(mounted, name)
			mu.Unlock()
			return nil
		},
		ToolIsDeferred: func(name string) bool { return name == "mcp__t__get" },
	}
	return env, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), mounted...) }
}

// TestToolPickOffByDefault: the experiment is opt-in — with the flag unset, tool_pick is not part
// of the toolset at all, so no schema, catalog or fast-model call exists for anyone else.
func TestToolPickOffByDefault(t *testing.T) {
	e, _, _ := newPickEngine(t, false)
	if _, ok := e.Tools.Get("tool_pick"); ok {
		t.Fatal("tool_pick must not be registered while the flag is off")
	}
}

// TestToolPickMountsPickedTool: a valid pick mounts the deferred tool through the same path
// tool_search's load uses, and answers with the schema and the suggested arguments — but never
// runs the tool. The catalog the fast model saw must be byte-identical across calls (that is
// what makes the prefix prompt-cacheable) and must cover the whole registry, deferred included.
func TestToolPickMountsPickedTool(t *testing.T) {
	e, fake, _ := newPickEngine(t, true)
	addPickTarget(t, e)
	tp, ok := e.Tools.Get("tool_pick")
	if !ok {
		t.Fatal("tool_pick must be registered when the flag is on")
	}
	fake.Script = []testutil.Reply{{Content: `{"tool":"mcp__t__get","args":{"k":"a"}}`}}
	env, mounts := pickEnv()

	ctx := context.Background()
	out1, err := tp.Run(ctx, env, []byte(`{"task":"fetch from the test server"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := mounts(); len(got) != 1 || got[0] != "mcp__t__get" {
		t.Fatalf("the picked deferred tool must be mounted exactly once, got %v", got)
	}
	for _, want := range []string{
		"Picked tool: mcp__t__get",
		"params:", // the full schema is returned
		`Suggested arguments: {"k":"a"}`,
		"Mounted for this run: call it by its exact name.",
		"validate the arguments against the schema",
	} {
		if !strings.Contains(out1, want) {
			t.Fatalf("pick answer must contain %q; got:\n%s", want, out1)
		}
	}

	// the second pick answers with different arguments: the constant catalog must stay put while
	// only the suggestion follows the model's reply
	fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		if call == 0 {
			return testutil.Reply{Content: `{"tool":"mcp__t__get","args":{"k":"a"}}`}
		}
		return testutil.Reply{Content: `{"tool":"mcp__t__get","args":{"k":"b"}}`}
	}
	out2, err := tp.Run(ctx, env, []byte(`{"task":"get the value of the key a"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2, `Suggested arguments: {"k":"b"}`) {
		t.Fatalf("the second pick must carry its own suggestion; got:\n%s", out2)
	}
	if got := mounts(); len(got) != 2 {
		t.Fatalf("each pick mounts once, expected 2 mounts, got %v", got)
	}
	rec := fake.Recorded()
	if len(rec) != 2 {
		t.Fatalf("one fast-model call per pick expected, got %d", len(rec))
	}
	sys0, sys1 := rec[0].Messages[0], rec[1].Messages[0]
	if sys0.Role != "system" || sys1.Role != "system" {
		t.Fatalf("the catalog must travel as the system prompt, got roles %q/%q", sys0.Role, sys1.Role)
	}
	if sys0.Content != sys1.Content {
		t.Fatal("the catalog system prompt must be byte-stable across calls so providers can cache it")
	}
	for _, want := range []string{"mcp__t__get", "tool_search", "params"} { // full registry, not just base tools
		if !strings.Contains(sys0.Content, want) {
			t.Fatalf("catalog must list %q; got:\n%.300s", want, sys0.Content)
		}
	}
	if u := rec[0].Messages[len(rec[0].Messages)-1]; !strings.Contains(u.Content, "fetch from the test server") {
		t.Fatalf("the task must be the user message; got:\n%s", u.Content)
	}
}

// TestToolPickInvalidNameFallsBack: a pick the registry cannot honour (an invented tool name)
// must not error or mount anything — it returns the tool_search-style listing for the task.
func TestToolPickInvalidNameFallsBack(t *testing.T) {
	e, fake, _ := newPickEngine(t, true)
	addPickTarget(t, e)
	tp, _ := e.Tools.Get("tool_pick")
	fake.Script = []testutil.Reply{{Content: `{"tool":"no_such_tool","args":{"x":1}}`}}
	env, mounts := pickEnv()

	out, err := tp.Run(context.Background(), env, []byte(`{"task":"fetch from the test server"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := mounts(); len(got) != 0 {
		t.Fatalf("nothing may be mounted for an invalid pick, got %v", got)
	}
	for _, want := range []string{
		`"no_such_tool" is not an available tool here`,
		"mcp__t__get", // the fallback listing still finds the tool that fits
		"deferred: not mounted yet — call tool_search again with load:mcp__t__get",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("fallback must contain %q; got:\n%s", want, out)
		}
	}
}

// TestToolPickNoFastModel: with no fast model configured the tool steps aside with a pointer at
// tool_search instead of erroring (and without a single model call).
func TestToolPickNoFastModel(t *testing.T) {
	// a second, empty database: the shared one already has models and role defaults, which would
	// make the router resolve a fast model no matter what this test wants to prove
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	if err := st.Set(context.Background(), settings.KeyGeneral, settings.General{ToolPick: true}); err != nil {
		t.Fatal(err)
	}
	r := llm.NewRouter(d.Pool, st)
	if ref := r.RoleRef(context.Background(), "fast"); ref != "" {
		t.Fatalf("precondition: the router must have no fast model, got %q", ref)
	}
	reg := tools.NewRegistry(nil)
	e := NewEngine(Deps{DB: d.Pool, LLM: r, Tools: reg, Settings: st})
	e.RegisterTools(reg)
	addPickTarget(t, e)
	tp, ok := e.Tools.Get("tool_pick")
	if !ok {
		t.Fatal("tool_pick must be registered when the flag is on")
	}
	env, mounts := pickEnv()
	out, err := tp.Run(context.Background(), env, []byte(`{"task":"fetch from the test server"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tool_search") {
		t.Fatalf("without a fast model the answer must point at tool_search; got:\n%s", out)
	}
	if got := mounts(); len(got) != 0 {
		t.Fatalf("nothing may be mounted without a model pick, got %v", got)
	}
}
