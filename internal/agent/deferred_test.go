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

// deferredHarness wires a harness with the agent toolset (tool_search included) and one fake MCP
// tool registered as deferred, recording every execution and the raw arguments it received.
type deferredHarness struct {
	h      *harness
	mu     sync.Mutex
	calls  map[string][]string // tool name → raw argument batches it received
	names  []string
	script func(call int) testutil.Reply
}

func newDeferredHarness(t *testing.T, on bool) *deferredHarness {
	h := newHarness(t)
	h.e.RegisterTools(h.e.Tools)
	d := &deferredHarness{h: h, calls: map[string][]string{}}
	if on {
		if err := h.st.Set(context.Background(), settings.KeyGeneral, settings.General{DeferredMCP: true}); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func (d *deferredHarness) addTool(t *testing.T, name string, risk tools.Risk) {
	t.Helper()
	d.mu.Lock()
	d.names = append(d.names, name)
	d.mu.Unlock()
	d.h.e.Tools.Register(&tools.Tool{
		Name: name, Description: "[MCP test] " + name, Category: "mcp:test",
		Params: tools.Obj("k", tools.Str("k", "the key")), Risk: risk, Auto: true,
		Deferred: true, Untrusted: true, Source: "mcp:12",
		Run: func(_ context.Context, _ *tools.Env, raw json.RawMessage) (string, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.calls[name] = append(d.calls[name], string(raw))
			return "value of " + name, nil
		},
	})
}

func (d *deferredHarness) execs() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, v := range d.calls {
		n += len(v)
	}
	return n
}

func (d *deferredHarness) run(t *testing.T, handler func(call int) testutil.Reply) {
	t.Helper()
	d.h.fake.Handler = func(_ map[string]any, call int) testutil.Reply { return handler(call) }
	if _, err := d.h.runTask(t, "fetch from the test server"); err != nil {
		t.Fatal(err)
	}
}

func toolNamesIn(specs []llm.ToolSpec) string {
	var names []string
	for _, ts := range specs {
		names = append(names, ts.Name)
	}
	return strings.Join(names, ",")
}

// toolTexts collects what tool-role messages a request carried back to the model.
func toolTexts(req llm.Request) string {
	var out []string
	for _, m := range req.Messages {
		if m.Role == "tool" {
			out = append(out, m.Content)
		}
	}
	return strings.Join(out, "\n--\n")
}

func systemPrompt(req llm.Request) string {
	for _, m := range req.Messages {
		if m.Role == "system" {
			return m.Content
		}
	}
	return ""
}

func TestDeferredMCPHidesSchemaUntilLoaded(t *testing.T) {
	d := newDeferredHarness(t, true)
	d.addTool(t, "mcp__t__get", tools.RiskRead)
	d.run(t, func(call int) testutil.Reply {
		switch call {
		case 0: // the model calls the deferred tool directly, without the tool_search load first:
			// naming an enabled tool exactly mounts it on the spot and runs it — tool_search is
			// for discovery, not a tollbooth the job fails at
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "mcp__t__get", Arguments: `{"k":"a"}`}}}
		case 1:
			return testutil.Reply{Content: "done"}
		}
		return testutil.Reply{Content: "done"}
	})
	rec := d.h.fake.Recorded()
	if len(rec) < 2 {
		t.Fatalf("expected at least 2 model calls, got %d", len(rec))
	}
	if mounted := toolNamesIn(rec[0].Tools); strings.Contains(mounted, "mcp__t__get") {
		t.Fatalf("deferred tool schema must not be mounted in the first request: %s", mounted)
	}
	if mounted := toolNamesIn(rec[0].Tools); !strings.Contains(mounted, "tool_search") {
		t.Fatalf("tool_search must stay mounted: %s", mounted)
	}
	if !strings.Contains(systemPrompt(rec[0]), "Tool catalog") {
		t.Fatal("the deferred-tools prompt hint is missing while deferred mode is on")
	}
	if txt := toolTexts(rec[1]); !strings.Contains(txt, "value of mcp__t__get") {
		t.Fatalf("the direct call must have executed instead of failing at the mount gate; got:\n%s", txt)
	}
	// the auto-mount is real: the tool's schema is in every later request
	if mounted := toolNamesIn(rec[1].Tools); !strings.Contains(mounted, "mcp__t__get") {
		t.Fatalf("the called tool must be mounted in later requests: %s", mounted)
	}
	if d.execs() != 1 {
		t.Fatalf("exactly one execution was expected, got %d", d.execs())
	}
	if got := d.calls["mcp__t__get"][0]; got != `{"k":"a"}` {
		t.Fatalf("tool received wrong arguments after repair: %q", got)
	}
}

func TestDeferredLoadWorksWithDeferredModeOff(t *testing.T) {
	d := newDeferredHarness(t, false)
	d.addTool(t, "mcp__t__get", tools.RiskRead)
	d.run(t, func(call int) testutil.Reply {
		switch call {
		case 0:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "mcp__t__get", Arguments: `{"k":"a"}`}}}
		case 1: // load with deferred mode off must still succeed: the tool is enabled, so
			// refusing the load taught the model a two-step and then failed it at the second step
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "tool_search", Arguments: `{"load":"mcp__t__get"}`}}}
		}
		return testutil.Reply{Content: "done"}
	})
	rec := d.h.fake.Recorded()
	if len(rec) < 3 {
		t.Fatalf("expected at least 3 model calls, got %d", len(rec))
	}
	if mounted := toolNamesIn(rec[0].Tools); !strings.Contains(mounted, "mcp__t__get") {
		t.Fatalf("with DeferredMCP off the full schema must be mounted as before: %s", mounted)
	}
	if strings.Contains(systemPrompt(rec[0]), "Tool catalog") {
		t.Fatal("the deferred-tools hint must not appear while deferred mode is off")
	}
	if n := d.execs(); n != 1 {
		t.Fatalf("the call must run exactly once in default mode, executed %d", n)
	}
	if txt := toolTexts(rec[2]); !strings.Contains(txt, "Mounted for this run") {
		t.Fatalf("loading an already-mounted tool must confirm it, not fail; got:\n%s", txt)
	}
}

func TestDeferredMCPLoadsAreCapped(t *testing.T) {
	d := newDeferredHarness(t, true)
	names := make([]string, 9)
	for i := range names {
		names[i] = fmt.Sprintf("mcp__t__d%d", i)
		d.addTool(t, names[i], tools.RiskRead)
	}
	d.run(t, func(call int) testutil.Reply {
		if call < len(names) {
			return testutil.Reply{Tools: []llm.ToolCall{{ID: fmt.Sprintf("c%d", call), Name: "tool_search",
				Arguments: fmt.Sprintf(`{"load":%q}`, names[call])}}}
		}
		return testutil.Reply{Content: "done"}
	})
	rec := d.h.fake.Recorded()
	if len(rec) <= len(names) {
		t.Fatalf("expected a model call per load plus a final one, got %d", len(rec))
	}
	// the last request carries the full history: each tool result exactly once
	var mounted, capped int
	for _, m := range rec[len(rec)-1].Messages {
		if m.Role != "tool" {
			continue
		}
		switch {
		case strings.Contains(m.Content, "Mounted for this run"):
			mounted++
		case strings.Contains(m.Content, "load limit"):
			capped++
		}
	}
	if mounted != 8 || capped != 1 {
		t.Fatalf("expected exactly 8 successful loads and 1 capped, got %d mounted / %d capped", mounted, capped)
	}
	for _, n := range names {
		if len(d.calls[n]) > 0 {
			t.Fatalf("%s must not have executed: load caps mounting, not execution", n)
		}
	}
}

// Loading is not a side door: every tool it can mount was already callable directly (SAFE-mode
// confirmation still gates each call), so the only true refusals are names this run cannot use.
func TestDeferredLoadRejectsOnlyUnusableNames(t *testing.T) {
	d := newDeferredHarness(t, true)
	d.addTool(t, "mcp__t__get", tools.RiskRead)
	d.run(t, func(call int) testutil.Reply {
		switch call {
		case 0:
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c0", Name: "tool_search", Arguments: `{"load":"no_such_tool"}`}}}
		case 1: // a built-in is enabled and allowed: loading it confirms, it does not refuse
			return testutil.Reply{Tools: []llm.ToolCall{{ID: "c1", Name: "tool_search", Arguments: `{"load":"scratchpad_read"}`}}}
		}
		return testutil.Reply{Content: "done"}
	})
	var rejected, confirmed int
	rec := d.h.fake.Recorded()
	for _, m := range rec[len(rec)-1].Messages {
		if m.Role != "tool" {
			continue
		}
		if strings.Contains(m.Content, "not a known tool") {
			rejected++
		}
		if strings.Contains(m.Content, "Mounted for this run") {
			confirmed++
		}
	}
	if rejected != 1 || confirmed != 1 {
		t.Fatalf("want 1 rejection (unknown name) and 1 confirmation (built-in), got %d and %d", rejected, confirmed)
	}
}
