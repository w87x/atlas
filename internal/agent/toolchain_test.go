package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// toolchainTest is a chain the fake tools make meaningful: it takes a list of keys, echoes each
// through the untrusted echo tool, and returns them joined — params in, tool calls, result out.
const chainEchoCode = `
	const out = [];
	for (const k of input.keys) {
		out.push(tools.call('script_echo', {k: k}).echo);
	}
	return out.join(',');
`

// createChain drives one full run where the model authors a toolchain and then immediately uses it.
func createChain(t *testing.T, h *harness, ch Toolchain, thenUse bool) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{
		"name": ch.Name, "description": ch.Description, "params": ch.Params, "code": ch.Code, "timeout_s": ch.TimeoutS,
	})
	useArgs, _ := json.Marshal(map[string]any{"keys": []string{"a", "b"}})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		switch call {
		case 0:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "toolchain_create", Arguments: string(args)}}}
		case 1:
			if !thenUse {
				return testutil.Reply{Content: "done"}
			}
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: ch.Name, Arguments: string(useArgs)}}}
		}
		return testutil.Reply{Content: "done"}
	}
	if _, err := h.runTask(t, "make me a toolchain"); err != nil {
		t.Fatal(err)
	}
}

func chainHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.e.RegisterTools(h.e.Tools)
	h.e.Tools.Register(&tools.Tool{
		Name: "script_echo", Description: "echoes its argument (untrusted, like web content)", Category: "test",
		Params: tools.Obj("k", tools.Str("k", "what to echo")), Risk: tools.RiskRead, Untrusted: true, Auto: true,
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			var a struct {
				K string `json:"k"`
			}
			_ = json.Unmarshal(raw, &a)
			return `{"echo":` + fmt.Sprintf("%q", a.K) + `}`, nil
		},
	})
	return h
}

// the full flow the feature exists for: the model authors a chain in one call, and the very next
// turn the chain is a real tool — schema mounted, input bound, inner calls gated and tainted.
func TestToolchainCreateThenUseInSameRun(t *testing.T) {
	h := chainHarness(t)
	ch := Toolchain{
		Name: "echo_all", Description: "echoes every key it is given",
		Params: []ChainParam{
			{Name: "keys", Type: "array", Description: "keys to echo", Required: true},
		},
		Code: chainEchoCode,
	}
	createChain(t, h, ch, true)
	rec := h.fake.Recorded()
	if len(rec) < 3 {
		t.Fatalf("the run must have finished, got %d model calls", len(rec))
	}
	if txt := toolTexts(rec[1]); !strings.Contains(txt, "installed and live") {
		t.Fatalf("toolchain_create must confirm the install; got:\n%s", txt)
	}
	// the injected tool's schema is present in the very next request
	if mounted := toolNamesIn(rec[2].Tools); !strings.Contains(mounted, "echo_all") {
		t.Fatalf("the new chain must be mounted after creation: %s", mounted)
	}
	if txt := toolTexts(rec[2]); !strings.Contains(txt, "a,b") {
		t.Fatalf("the chain call must have run the script and returned its result; got:\n%s", txt)
	}
	// it is a real registry tool, read-risk like script
	tl, ok := h.e.Tools.Get("echo_all")
	if !ok || tl.Risk != tools.RiskRead || tl.Category != "toolchain" || tl.Source != "toolchain:echo_all" {
		t.Fatalf("the chain must be registered as a first-class read-risk tool: %+v", tl)
	}
	// and it persists: listing sees it
	chains, err := h.e.Toolchains(context.Background())
	if err != nil || len(chains) != 1 || chains[0].Name != "echo_all" {
		t.Fatalf("the chain must be persisted, got %v (%v)", chains, err)
	}
}

// a fresh engine loading the same database gets the chain as a tool before any model call.
func TestToolchainsLoadAtStartup(t *testing.T) {
	h := chainHarness(t)
	// a row written outside the engine (as if by an earlier run)
	if _, err := h.e.DB.Exec(context.Background(),
		`INSERT INTO toolchains (name, description, params, code, timeout_s, created_by)
		 VALUES ('startup_chain', 'loaded from the table', $1, 'return input.q;', 120, 'atlas')`,
		`[{"name":"q","type":"string","description":"the query","required":true}]`); err != nil {
		t.Fatal(err)
	}
	h.e.registerToolchains() // the same call RegisterTools makes at startup
	tl, ok := h.e.Tools.Get("startup_chain")
	if !ok {
		t.Fatal("registerToolchains must mount saved chains")
	}
	if !strings.Contains(string(tl.Params), `"q"`) || !strings.Contains(string(tl.Params), `"required"`) {
		t.Fatalf("the mounted schema must carry the declared params: %s", tl.Params)
	}
}

// bad input is refused with a reason: name collisions, junk params, code that does not parse.
func TestToolchainCreateValidates(t *testing.T) {
	h := chainHarness(t)
	ctx := context.Background()
	cases := []struct {
		name string
		ch   Toolchain
		want string
	}{
		{"bad name", Toolchain{Name: "Bad-Name", Description: "d", Code: "return 1;"}, "name must match"},
		{"collides with a real tool", Toolchain{Name: "script_echo", Description: "d", Code: "return 1;"}, "already belongs to another tool"},
		{"empty description", Toolchain{Name: "no_desc", Description: " ", Code: "return 1;"}, "description"},
		{"bad param type", Toolchain{Name: "badty", Description: "d", Params: []ChainParam{{Name: "x", Type: "object", Description: "x"}}, Code: "return 1;"}, "type"},
		{"unparseable code", Toolchain{Name: "broken", Description: "d", Code: "return (;"}, "parse"},
	}
	for _, c := range cases {
		err := h.e.SaveToolchain(ctx, c.ch)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: expected an error mentioning %q, got %v", c.name, c.want, err)
		}
		if tl, ok := h.e.Tools.Get(c.ch.Name); ok && tl.Source == chainSource(c.ch.Name) {
			t.Fatalf("%s: a rejected chain must not take the name", c.name)
		}
	}
}

// a required parameter the caller skipped is a plain error, not undefined inside the code.
func TestToolchainRequiredParamEnforced(t *testing.T) {
	h := chainHarness(t)
	if err := h.e.SaveToolchain(context.Background(), Toolchain{
		Name: "need_q", Description: "needs q",
		Params: []ChainParam{{Name: "q", Type: "string", Description: "the query", Required: true}},
		Code:   "return input.q;",
	}); err != nil {
		t.Fatal(err)
	}
	tl, _ := h.e.Tools.Get("need_q")
	_, err := tl.Run(context.Background(), &tools.Env{Agent: AtlasName, Script: &tools.ScriptBridge{
		Call: func(context.Context, string, json.RawMessage) (string, error) { return "{}", nil },
	}}, []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "needs the parameter") {
		t.Fatalf("a missing required param must fail with a clear error, got %v", err)
	}
}

// deleting a chain removes it from the DB, the registry, and any live run's toolset.
func TestToolchainDelete(t *testing.T) {
	h := chainHarness(t)
	ctx := context.Background()
	if err := h.e.SaveToolchain(ctx, Toolchain{Name: "gone_soon", Description: "d", Code: "return 1;"}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.DeleteToolchain(ctx, "gone_soon"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.e.Tools.Get("gone_soon"); ok {
		t.Fatal("a deleted chain must leave the registry")
	}
	if err := h.e.DeleteToolchain(ctx, "gone_soon"); err == nil {
		t.Fatal("deleting a chain that is not there must fail")
	}
}

// revising a chain over the same name replaces the tool in place.
func TestToolchainReviseReplaces(t *testing.T) {
	h := chainHarness(t)
	ctx := context.Background()
	if err := h.e.SaveToolchain(ctx, Toolchain{Name: "revise_me", Description: "first", Code: "return 'one';"}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.SaveToolchain(ctx, Toolchain{Name: "revise_me", Description: "second", Code: "return 'two';"}); err != nil {
		t.Fatal(err)
	}
	chains, err := h.e.Toolchains(ctx)
	if err != nil || len(chains) != 1 || chains[0].Description != "second" {
		t.Fatalf("saving over a name must revise it, got %v (%v)", chains, err)
	}
	tl, _ := h.e.Tools.Get("revise_me")
	if tl.Description != "second" {
		t.Fatalf("the registry must hold the revised chain, got %q", tl.Description)
	}
}
