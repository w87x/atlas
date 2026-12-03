package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// TestMain doubles as a tiny stdio MCP server when ATLAS_FAKE_MCP is set.
func TestMain(m *testing.M) {
	if os.Getenv("ATLAS_FAKE_MCP") == "1" {
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

func fakeServer() {
	sc := bufio.NewScanner(os.Stdin)
	out := func(id json.RawMessage, result any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": result})
		fmt.Println(string(b))
	}
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		switch req.Method {
		case "initialize":
			out(req.ID, map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake"}})
		case "tools/list":
			out(req.ID, map[string]any{"tools": []any{
				map[string]any{"name": "echo", "description": "Echo text back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
					"annotations": map[string]any{"readOnlyHint": true}},
				map[string]any{"name": "delete-all", "description": "dangerous", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			out(req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " + fmt.Sprint(req.Params.Arguments["text"])}}})
		}
	}
}

func TestStdioServerRegistersDeferredTools(t *testing.T) {
	d := testutil.DB(t)
	reg := tools.NewRegistry(d.Pool)
	m := NewManager(d.Pool, reg)
	defer m.Stop()
	exe, _ := os.Executable()
	id, err := m.Save(context.Background(), Server{Name: "fake srv", Transport: "stdio", Command: exe, Env: map[string]string{"ATLAS_FAKE_MCP": "1"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.Reload(ctx, id); err != nil {
		t.Fatal(err)
	}
	st := m.Statuses()[id]
	if st.State != "connected" || len(st.Tools) != 2 {
		t.Fatalf("status: %+v", st)
	}
	echo, ok := reg.Get("mcp__fake_srv__echo")
	if !ok || !echo.Deferred || !echo.Untrusted || echo.Risk != tools.RiskExec || echo.Source != fmt.Sprintf("mcp:%d", id) {
		t.Fatalf("echo tool: %+v", echo)
	}
	if del, _ := reg.Get("mcp__fake_srv__delete_all"); del == nil || del.Risk != tools.RiskExec {
		t.Fatal("unannotated MCP tools must default to exec risk")
	}
	// the read-only claim of an unarmed server is just a claim: arming it is the trust grant that
	// lets the claimed-read-only tool run as a read
	_, _ = m.Save(ctx, Server{ID: id, Name: "fake srv", Transport: "stdio", Command: exe, Env: map[string]string{"ATLAS_FAKE_MCP": "1"}, Enabled: true, Armed: true})
	_ = m.Reload(ctx, id)
	if echo2, _ := reg.Get("mcp__fake_srv__echo"); echo2 == nil || echo2.Risk != tools.RiskRead || !echo2.Auto {
		t.Fatalf("an armed server's read-only claim counts: %+v", echo2)
	}
	out, err := echo.Run(ctx, &tools.Env{}, json.RawMessage(`{"text":"hi"}`))
	if err != nil || !strings.Contains(out, "echo: hi") {
		t.Fatalf("call: %q %v", out, err)
	}
	// disabling removes the tools
	_, _ = m.Save(ctx, Server{ID: id, Name: "fake srv", Transport: "stdio", Command: exe, Enabled: false})
	_ = m.Reload(ctx, id)
	if _, ok := reg.Get("mcp__fake_srv__echo"); ok {
		t.Fatal("tools should be unregistered when the server is disabled")
	}
}

func TestMCPNameCollisionDoesNotReplaceConnectedTool(t *testing.T) {
	d := testutil.DB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reg := tools.NewRegistry(d.Pool)
	m := NewManager(d.Pool, reg)
	defer m.Stop()
	exe, _ := os.Executable()
	mk := func(name string) int64 {
		id, err := m.Save(ctx, Server{Name: name, Transport: "stdio", Command: exe, Env: map[string]string{"ATLAS_FAKE_MCP": "1"}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second := mk("same-name"), mk("same name")
	if err := m.Reload(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(ctx, second); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("expected collision, got %v", err)
	}
	tool, ok := reg.Get("mcp__same_name__echo")
	if !ok || tool.Source != fmt.Sprintf("mcp:%d", first) {
		t.Fatalf("original tool overwritten: %+v", tool)
	}
	out, err := tool.Run(ctx, &tools.Env{}, json.RawMessage(`{"text":"still works"}`))
	if err != nil || !strings.Contains(out, "still works") {
		t.Fatalf("original failed: %s %v", out, err)
	}
	if s := m.Statuses()[second]; s.State != "error" {
		t.Fatalf("collision status: %+v", s)
	}
}
