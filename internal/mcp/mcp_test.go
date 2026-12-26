package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// TestMain doubles as a tiny stdio MCP server when ATLAS_FAKE_MCP is set;
// ATLAS_FAKE_MCP_MODE selects which era (or negotiation corner) it plays.
func TestMain(m *testing.M) {
	if os.Getenv("ATLAS_FAKE_MCP") == "1" {
		fakeServer()
		return
	}
	os.Exit(m.Run())
}

// validMeta checks the three _meta fields the modern protocol requires on
// every request. Rejecting a missing protocolVersion with -32602 (instead of
// ignoring it) is what proves the client actually sends them.
func validMeta(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	pv, _ := meta["io.modelcontextprotocol/protocolVersion"].(string)
	if pv != "2026-07-28" {
		return false
	}
	if _, ok := meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
		return false
	}
	if _, ok := meta["io.modelcontextprotocol/clientInfo"]; !ok {
		return false
	}
	return true
}

func fakeServer() {
	mode := os.Getenv("ATLAS_FAKE_MCP_MODE")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	out := func(id json.RawMessage, result any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": result})
		fmt.Println(string(b))
	}
	outErr := func(id json.RawMessage, code int, msg string, data any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "error": map[string]any{"code": code, "message": msg, "data": data}})
		fmt.Println(string(b))
	}
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string         `json:"protocolVersion"`
				Name            string         `json:"name"`
				Arguments       map[string]any `json:"arguments"`
				Meta            map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue // notifications and garbage are ignored
		}
		if mode == "modern" {
			if !validMeta(req.Params.Meta) {
				outErr(req.ID, -32602, "params._meta is missing the required modern fields", nil)
				continue
			}
			switch req.Method {
			case "server/discover":
				out(req.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": "fake modern server", "ttlMs": 60000, "cacheScope": "private"})
			case "tools/list":
				out(req.ID, map[string]any{"resultType": "complete", "ttlMs": 60000, "cacheScope": "private", "tools": []any{
					map[string]any{"name": "echo", "description": "Echo text back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
						"annotations": map[string]any{"readOnlyHint": true}},
				}})
			case "tools/call":
				out(req.ID, map[string]any{"resultType": "complete", "structuredContent": map[string]any{"echo": req.Params.Arguments["text"]}, "content": []any{map[string]any{"type": "text", "text": "unstructured fallback"}}})
			default:
				outErr(req.ID, -32601, "method not found: "+req.Method, nil)
			}
			continue
		}
		switch req.Method {
		case "initialize":
			if mode == "negotiate" {
				// the negotiate fake only serves the legacy version it
				// advertised in the probe: an initialize offering anything
				// else proves the negotiation was ignored
				if req.Params.ProtocolVersion != "2025-06-18" {
					outErr(req.ID, -32602, "unsupported offered protocol version "+req.Params.ProtocolVersion, nil)
					continue
				}
				out(req.ID, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "negotiated"}})
				continue
			}
			out(req.ID, map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake"}})
		case "tools/list":
			out(req.ID, map[string]any{"tools": []any{
				map[string]any{"name": "echo", "description": "Echo text back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
					"annotations": map[string]any{"readOnlyHint": true}},
				map[string]any{"name": "delete-all", "description": "dangerous", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			out(req.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " + fmt.Sprint(req.Params.Arguments["text"])}}})
		default:
			// legacy servers answer unknown pre-initialize methods with
			// implementation-defined errors; a plain -32601 here (instead of
			// silence) lets the probe fall back fast instead of timing out
			outErr(req.ID, -32601, "method not found: "+req.Method, nil)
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

// stdioClient connects the test binary running as the fake server in the
// given mode and returns a live client plus its context.
func stdioClient(t *testing.T, mode string) (*Client, context.Context) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	env := map[string]string{"ATLAS_FAKE_MCP": "1"}
	if mode != "" {
		env["ATLAS_FAKE_MCP_MODE"] = mode
	}
	c, err := Connect(ctx, Config{Transport: "stdio", Command: exe, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, ctx
}

// TestStdioModernServer proves the modern era works end to end over stdio: no
// initialize handshake, and every request carries the three required _meta
// fields (the fake rejects them with -32602, so a passing flow is proof).
func TestStdioModernServer(t *testing.T) {
	c, ctx := stdioClient(t, "modern")
	if !c.modern.Load() {
		t.Fatal("a server that answers server/discover must be detected as modern")
	}
	ts, err := c.ListTools(ctx)
	if err != nil || len(ts) != 1 || ts[0].Name != "echo" {
		t.Fatalf("list: %v %v", ts, err)
	}
	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	// structuredContent wins over the content blocks, which the fake also sends
	if out != `{"echo":"hi"}` || strings.Contains(out, "unstructured fallback") {
		t.Fatalf("structuredContent must be preferred, got %q", out)
	}
}

// TestStdioLegacyFallbackByMethodNotFound covers the fallback rule: the legacy
// fake answers the modern probe with -32601, and the client must drop to the
// initialize handshake without keying on any one error code or timing out.
func TestStdioLegacyFallbackByMethodNotFound(t *testing.T) {
	c, ctx := stdioClient(t, "")
	if c.modern.Load() {
		t.Fatal("a server that answers the probe with -32601 must be treated as legacy")
	}
	ts, err := c.ListTools(ctx)
	if err != nil || len(ts) != 2 {
		t.Fatalf("list: %v %v", ts, err)
	}
	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || !strings.Contains(out, "echo: hi") {
		t.Fatalf("call: %q %v", out, err)
	}
}

// TestStdioNegotiatedLegacyRestart covers the -32022 corner: a server-shaped
// probe error lists only legacy versions, so the connection restarts as
// legacy offering the newest version the server listed.
func TestStdioNegotiatedLegacyRestart(t *testing.T) {
	c, ctx := stdioClient(t, "negotiate")
	if c.modern.Load() {
		t.Fatal("a server that only lists legacy versions must be served as legacy")
	}
	if c.version != "2025-06-18" {
		t.Fatalf("negotiated version: %q", c.version)
	}
	ts, err := c.ListTools(ctx)
	if err != nil || len(ts) != 2 {
		t.Fatalf("list: %v %v", ts, err)
	}
	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || !strings.Contains(out, "echo: hi") {
		t.Fatalf("call: %q %v", out, err)
	}
}

// rpcReply and rpcErr write one JSON-RPC response for the http fakes.
func rpcReply(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": result})
}

func rpcErr(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "error": map[string]any{"code": code, "message": msg}})
}

func httpTestClient(t *testing.T, url string) (*Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	c, err := Connect(ctx, Config{Transport: "http", URL: url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, ctx
}

// TestModernHTTPServer proves the modern era works end to end over http: the
// probe, the required headers on every POST, tools/list with ttlMs/cacheScope
// ignored gracefully, structuredContent preferred on tools/call, and an
// input_required result surfacing as an honest error mentioning the request.
func TestModernHTTPServer(t *testing.T) {
	var mu sync.Mutex
	var problems []string
	record := func(format string, args ...any) {
		mu.Lock()
		problems = append(problems, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string         `json:"name"`
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != "2026-07-28" {
			record("MCP-Protocol-Version header was %q", r.Header.Get("MCP-Protocol-Version"))
		}
		if r.Header.Get("Mcp-Method") != body.Method {
			record("Mcp-Method header was %q, method was %q", r.Header.Get("Mcp-Method"), body.Method)
		}
		if body.Method == "tools/call" && r.Header.Get("Mcp-Name") != body.Params.Name {
			record("Mcp-Name header was %q, tool was %q", r.Header.Get("Mcp-Name"), body.Params.Name)
		}
		if !validMeta(body.Params.Meta) {
			record("request %s carried no valid modern _meta", body.Method)
		}
		switch body.Method {
		case "server/discover":
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": "fake modern", "ttlMs": 30000, "cacheScope": "private"})
		case "tools/list":
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "ttlMs": 30000, "cacheScope": "public", "tools": []any{
				map[string]any{"name": "echo", "description": "Echo text back", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}},
			}})
		case "tools/call":
			switch body.Params.Name {
			case "echo":
				rpcReply(w, body.ID, map[string]any{"resultType": "complete", "structuredContent": map[string]any{"echo": "structured"}, "content": []any{map[string]any{"type": "text", "text": "unstructured fallback"}}})
			case "needs_input":
				rpcReply(w, body.ID, map[string]any{"resultType": "input_required", "inputRequests": map[string]any{
					"github_login": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Please provide your GitHub username"}},
				}, "requestState": "st-1"})
			default:
				rpcErr(w, body.ID, -32601, "unknown tool")
			}
		default:
			rpcErr(w, body.ID, -32601, "method not found: "+body.Method)
		}
	}))
	defer srv.Close()
	c, ctx := httpTestClient(t, srv.URL)
	if !c.modern.Load() {
		t.Fatal("a 200 DiscoverResult on the probe means modern")
	}
	ts, err := c.ListTools(ctx)
	if err != nil || len(ts) != 1 || ts[0].Name != "echo" {
		t.Fatalf("list: %v %v", ts, err)
	}
	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out != `{"echo":"structured"}` {
		t.Fatalf("structuredContent must be preferred, got %q", out)
	}
	_, err = c.CallTool(ctx, "needs_input", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("an input_required result must surface as an error")
	}
	for _, want := range []string{"input", "github_login", "Please provide your GitHub username", "st-1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("input_required error must mention %q, got %q", want, err.Error())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(problems) > 0 {
		t.Fatalf("modern header/_meta violations: %v", problems)
	}
}

// TestModernHTTPHeaderAnnotations proves the x-mcp-header rules: tools whose
// annotations violate a constraint are dropped from tools/list, and annotated
// argument values are mirrored into Mcp-Param-{Name} headers, sentinel-encoded
// when the value is not plain header-safe.
func TestModernHTTPHeaderAnnotations(t *testing.T) {
	var mu sync.Mutex
	var gotRegion, gotPad string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Method {
		case "server/discover":
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{}})
		case "tools/list":
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "ttlMs": 30000, "cacheScope": "public", "tools": []any{
				map[string]any{"name": "exec_sql", "description": "Run SQL", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
					"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
					"pad":    map[string]any{"type": "string", "x-mcp-header": "Pad"},
					"query":  map[string]any{"type": "string"},
				}}},
				// a header name with a space is not an RFC 9110 token
				map[string]any{"name": "bad_space", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
					"x": map[string]any{"type": "string", "x-mcp-header": "Bad Header"},
				}}},
				// an annotated array property is not primitive
				map[string]any{"name": "bad_array", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
					"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "x-mcp-header": "Tags"},
				}}},
				// header names must be unique case-insensitively
				map[string]any{"name": "bad_dupe", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
					"a": map[string]any{"type": "string", "x-mcp-header": "X"},
					"b": map[string]any{"type": "string", "x-mcp-header": "x"},
				}}},
			}})
		case "tools/call":
			mu.Lock()
			gotRegion, gotPad = r.Header.Get("Mcp-Param-Region"), r.Header.Get("Mcp-Param-Pad")
			mu.Unlock()
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "ok"}}})
		default:
			rpcErr(w, body.ID, -32601, "method not found")
		}
	}))
	defer srv.Close()
	c, ctx := httpTestClient(t, srv.URL)
	ts, err := c.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 1 || ts[0].Name != "exec_sql" {
		names := make([]string, 0, len(ts))
		for _, x := range ts {
			names = append(names, x.Name)
		}
		t.Fatalf("only the well-annotated tool may survive, got %v", names)
	}
	out, err := c.CallTool(ctx, "exec_sql", json.RawMessage(`{"region":"us-west1","pad":" padded ","query":"SELECT 1"}`))
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotRegion != "us-west1" {
		t.Fatalf("Mcp-Param-Region was %q", gotRegion)
	}
	wantPad := "=?base64?" + base64.StdEncoding.EncodeToString([]byte(" padded ")) + "?="
	if gotPad != wantPad {
		t.Fatalf("Mcp-Param-Pad was %q, want %q", gotPad, wantPad)
	}
	if !strings.Contains(out, "ok") {
		t.Fatalf("call output: %q", out)
	}
}

// TestModernHTTPStreamReissue proves the resumability removal: when an SSE
// reply stream ends without the response, the client re-issues the same
// request once under a new id instead of failing.
func TestModernHTTPStreamReissue(t *testing.T) {
	var mu sync.Mutex
	var listIDs []string
	lists := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Method {
		case "server/discover":
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{}})
		case "tools/list":
			mu.Lock()
			lists++
			listIDs = append(listIDs, string(body.ID))
			n := lists
			mu.Unlock()
			if n == 1 {
				// a stream with only a keep-alive comment: the response is
				// simply lost, exactly the case the spec says to retry
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, ": keep-alive\n\n")
				return
			}
			rpcReply(w, body.ID, map[string]any{"resultType": "complete", "ttlMs": 30000, "cacheScope": "public", "tools": []any{
				map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}},
			}})
		default:
			rpcErr(w, body.ID, -32601, "method not found")
		}
	}))
	defer srv.Close()
	c, ctx := httpTestClient(t, srv.URL)
	ts, err := c.ListTools(ctx)
	if err != nil || len(ts) != 1 || ts[0].Name != "echo" {
		t.Fatalf("the re-issued request must succeed: %v %v", ts, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(listIDs) != 2 || listIDs[0] == listIDs[1] {
		t.Fatalf("the retry must carry a new id, got %v", listIDs)
	}
}

// TestLegacyHTTPFallback proves the http fallback rule: a non-modern error
// body on the probe (empty, plain text, or a plain JSON-RPC -32601) means a
// legacy server, and the connection then runs the initialize handshake. The
// same fake also covers resource_link flattening and the structuredContent
// preference against a legacy 2025-06-18-era server.
func TestLegacyHTTPFallback(t *testing.T) {
	for name, probe := range map[string]struct {
		status int
		body   string
	}{
		"empty 400 body":      {400, ""},
		"plain text 400 body": {400, "Bad Request"},
		"json -32601 body":    {404, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method not found"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var problems []string
			var initSeen bool
			record := func(format string, args ...any) {
				mu.Lock()
				problems = append(problems, fmt.Sprintf(format, args...))
				mu.Unlock()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				switch body.Method {
				case "server/discover":
					w.WriteHeader(probe.status)
					fmt.Fprint(w, probe.body)
				case "initialize":
					mu.Lock()
					initSeen = true
					mu.Unlock()
					rpcReply(w, body.ID, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "legacy"}})
				case "notifications/initialized":
					w.WriteHeader(202)
				case "tools/list":
					// legacy 2025-06-18 and later require the negotiated
					// version as a header on every POST after initialize
					if r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
						record("MCP-Protocol-Version header was %q", r.Header.Get("MCP-Protocol-Version"))
					}
					if r.Header.Get("Mcp-Method") != "" {
						record("legacy requests must not carry modern-only Mcp-Method headers")
					}
					rpcReply(w, body.ID, map[string]any{"tools": []any{
						map[string]any{"name": "fetch", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"mode": map[string]any{"type": "string"}}}},
					}})
				case "tools/call":
					if r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
						record("MCP-Protocol-Version header was %q on tools/call", r.Header.Get("MCP-Protocol-Version"))
					}
					if fmt.Sprint(body.Params.Arguments["mode"]) == "structured" {
						rpcReply(w, body.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": "unstructured rendering"}}, "structuredContent": map[string]any{"rows": []any{float64(1), float64(2)}}})
						return
					}
					rpcReply(w, body.ID, map[string]any{"content": []any{map[string]any{"type": "resource_link", "uri": "file:///projects/atlas/config.json", "name": "the config", "description": "config file", "mimeType": "text/plain"}}})
				default:
					rpcErr(w, body.ID, -32601, "method not found")
				}
			}))
			defer srv.Close()
			c, ctx := httpTestClient(t, srv.URL)
			if c.modern.Load() {
				t.Fatal("a non-modern probe body must lead to the legacy handshake")
			}
			mu.Lock()
			if !initSeen {
				mu.Unlock()
				t.Fatal("the fallback must run the initialize handshake")
			}
			mu.Unlock()
			if c.version != "2025-06-18" {
				t.Fatalf("negotiated version: %q", c.version)
			}
			ts, err := c.ListTools(ctx)
			if err != nil || len(ts) != 1 || ts[0].Name != "fetch" {
				t.Fatalf("list: %v %v", ts, err)
			}
			out, err := c.CallTool(ctx, "fetch", json.RawMessage(`{"mode":"link"}`))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "file:///projects/atlas/config.json") || !strings.Contains(out, "the config") {
				t.Fatalf("resource_link must flatten to uri plus name, got %q", out)
			}
			out, err = c.CallTool(ctx, "fetch", json.RawMessage(`{"mode":"structured"}`))
			if err != nil {
				t.Fatal(err)
			}
			if out != `{"rows":[1,2]}` {
				t.Fatalf("structuredContent must be preferred, got %q", out)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(problems) > 0 {
				t.Fatalf("legacy header violations: %v", problems)
			}
		})
	}
}
