package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/llm"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

func TestInteractiveTurnUsesFixedShortBudget(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{Name: "test_step", Description: "test step", Base: true, Risk: tools.RiskRead,
		Params: tools.Obj("n", tools.Int("n", "step number")), Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			return string(raw), nil
		}})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		return testutil.Reply{Tools: []llm.ToolCall{{ID: fmt.Sprintf("c%d", call), Name: "test_step", Arguments: fmt.Sprintf(`{"n":%d}`, call)}}}
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "keep going", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "keep going", Provenance: "user", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Iterations != 8 || res.Extensions != 0 || !strings.Contains(res.Aborted, "iteration budget") {
		t.Fatalf("interactive turn must stop at its fixed short budget; got iterations=%d extensions=%d aborted=%q", res.Iterations, res.Extensions, res.Aborted)
	}
}

func TestInteractiveToolCatalogLoadsOnlyRequestedSchemas(t *testing.T) {
	h := newHarness(t)
	h.e.Tools.Register(&tools.Tool{Name: "test_catalog_tool", Description: "catalog-only test tool", Risk: tools.RiskRead,
		Params: tools.Obj("value", tools.Str("value", "test value")), Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) { return string(raw), nil }})
	h.fake.Handler = func(_ map[string]any, call int) testutil.Reply {
		switch call {
		case 0:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "load", Name: "tool_search", Arguments: `{"load":"test_catalog_tool"}`}}}
		case 1:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "use", Name: "test_catalog_tool", Arguments: `{"value":"ok"}`}}}
		default:
			return testutil.Reply{Content: "done"}
		}
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "chat", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "use a catalog tool", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "use a catalog tool", Provenance: "user", Interactive: true}); err != nil {
		t.Fatal(err)
	}
	rec := h.fake.Recorded()
	if strings.Contains(toolNamesIn(rec[0].Tools), "test_catalog_tool") {
		t.Fatalf("catalog tool leaked into initial schemas: %s", toolNamesIn(rec[0].Tools))
	}
	if !strings.Contains(toolNamesIn(rec[1].Tools), "test_catalog_tool") {
		t.Fatalf("catalog tool was not mounted after explicit load: %s", toolNamesIn(rec[1].Tools))
	}
}
