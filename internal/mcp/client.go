// Package mcp is a small Model Context Protocol client (stdio and streamable
// HTTP transports). Server tools are registered as deferred tools: only their
// names sit in agent prompts; schemas load on demand through tool_search.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type rpcMsg struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  any              `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

// Config describes how to reach a server.
type Config struct {
	Name      string
	Transport string // stdio | http
	Command   string
	Args      []string
	Env       map[string]string
	URL       string
	Headers   map[string]string
	// Token supplies the OAuth bearer token (force = the server just rejected the last one: refresh); nil → no OAuth.
	Token func(ctx context.Context, force bool) (string, error)
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations struct {
		ReadOnly bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// Client is one live connection.
type Client struct {
	cfg     Config
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan rpcMsg
	// stdio
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// http
	http      *http.Client
	sessionID string
	closed    atomic.Bool
	Stderr    *tailBuf

	// modern is true while the connection speaks the stateless 2026-07-28
	// protocol: per-request _meta, mirrored http headers, no session id. It
	// is only ever written at the top of detectEra (before the probe) and in
	// startLegacy (before the handshake), both during Connect while the
	// client is still private to one goroutine; the http path reads it on
	// every request, hence the atomic.
	modern atomic.Bool
	// version is the negotiated protocol version: the initialize reply for
	// legacy connections (echoed as the MCP-Protocol-Version header that
	// 2025-06-18 and later legacy servers require on every POST after
	// initialize), or the modern constant otherwise.
	version string

	// hdrMu guards paramHeaders: the x-mcp-header specs remembered from
	// tools/list, so tools/call can mirror annotated argument values into
	// Mcp-Param-{Name} headers. Only modern http connections use it.
	hdrMu        sync.Mutex
	paramHeaders map[string][]paramHeader
}

type tailBuf struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2000 {
		t.buf = t.buf[len(t.buf)-2000:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuf) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

func expandPath() string {
	p := os.Getenv("PATH")
	for _, x := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin"} {
		if !strings.Contains(p, x) {
			p += ":" + x
		}
	}
	return p
}

// Connect starts/attaches the transport, detects which protocol era the server
// speaks (a modern 2026-07-28 probe first, then the legacy initialize
// handshake), and leaves the client ready for requests.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	c := &Client{cfg: cfg, pending: map[int64]chan rpcMsg{}, Stderr: &tailBuf{}, paramHeaders: map[string][]paramHeader{}}
	switch cfg.Transport {
	case "http":
		if cfg.URL == "" {
			return nil, errors.New("url is required for http transport")
		}
		c.http = &http.Client{Timeout: 0}
	default:
		if cfg.Command == "" {
			return nil, errors.New("command is required for stdio transport")
		}
		cmd := exec.Command(cfg.Command, cfg.Args...)
		cmd.Env = append(os.Environ(), "PATH="+expandPath())
		for k, v := range cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		cmd.Stderr = c.Stderr
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start %s: %w", cfg.Command, err)
		}
		c.cmd, c.stdin = cmd, in
		go c.readLoop(out)
		go func() {
			_ = cmd.Wait()
			c.closed.Store(true)
			c.failAll(errors.New("server process exited: " + c.Stderr.String()))
		}()
	}
	if err := c.detectEra(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// probeTimeout bounds the modern-era probe. A legacy stdio server answers an
// unknown method with an error, but some just stay silent, and waiting the
// full 90s init budget on every legacy connect would be unbearable.
const probeTimeout = 10 * time.Second

// detectEra runs the dual-era upgrade flow: probe modern first, and only fall
// back to the legacy initialize handshake when the server proves it is not
// modern. The era is decided once per connection and cached on the client.
func (c *Client) detectEra(ctx context.Context) error {
	// The probe itself is a modern request, so the modern _meta and header
	// layer is switched on before it is sent; startLegacy switches it off
	// again before the handshake.
	c.modern.Store(true)
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	res, perr := c.call(pctx, "server/discover", nil)
	// What each outcome means:
	//   - a DiscoverResult, a spec-range JSON-RPC error, or a 400 body that
	//     carries one: the server is modern, it understood the modern request
	//     shape. A -32022 UnsupportedProtocolVersion may point at a legacy
	//     version the server does serve, in which case the connection
	//     restarts as legacy.
	//   - anything else (other error codes, silent stdio servers, a probe
	//     timeout, an empty or non-modern 400 body): the server is legacy.
	//     The fallback must not key on one error code, because legacy servers
	//     answer unknown pre-initialize methods with implementation-defined
	//     errors or no reply at all.
	var ae *AuthRequiredError
	if errors.As(perr, &ae) {
		return perr // a sign-in demand is era-independent: do not drag the user through a doomed handshake too
	}
	if me := modernProbeError(perr); me != nil {
		// a recognized modern error: stay modern when the requested version
		// is supported after all, restart as legacy when the server only
		// serves legacy versions, fail when there is no overlap
		offer, err := negotiateSupported(unsupportedVersions(me))
		if err != nil {
			return err
		}
		if offer != "" {
			return c.startLegacy(ctx, offer)
		}
		return nil // modern and version accepted: no handshake exists to run
	}
	if perr != nil {
		return c.startLegacy(ctx, "")
	}
	var d struct {
		SupportedVersions []string `json:"supportedVersions"`
	}
	_ = json.Unmarshal(res, &d)
	offer, err := negotiateSupported(d.SupportedVersions)
	if err != nil {
		return err
	}
	if offer != "" {
		return c.startLegacy(ctx, offer)
	}
	return nil
}

// startLegacy runs the pre-2026 initialize handshake. The offered version is
// the newest legacy version the server listed when the probe learned one,
// defaulting to 2025-06-18: it is the oldest revision that already takes
// structuredContent and resource_link, and servers reject versions they see as
// too old less gracefully than unknown newer ones. The reply is accepted even
// when it names a version atlas never offered: replying with an unoffered
// version is a bug several popular servers ship, and refusing to talk over it
// would break interop for no gain, because the client never relies on the
// version for anything safety-relevant.
func (c *Client) startLegacy(ctx context.Context, offer string) error {
	c.modern.Store(false) // the handshake and everything after it are legacy-shaped
	if offer == "" {
		offer = "2025-06-18"
	}
	ictx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, err := c.call(ictx, "initialize", map[string]any{
		"protocolVersion": offer,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "atlas", "version": "0.1"},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(res, &init)
	if init.ProtocolVersion != "" {
		c.version = init.ProtocolVersion
	} else {
		c.version = offer
	}
	_ = c.notify("notifications/initialized", nil)
	return nil
}

func (c *Client) Close() {
	c.closed.Store(true)
	if c.stdin != nil {
		c.stdin.Close()
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
		go func(p *os.Process) {
			time.Sleep(2 * time.Second)
			_ = p.Kill()
		}(c.cmd.Process)
	}
	c.failAll(errors.New("closed"))
}

func (c *Client) Alive() bool { return !c.closed.Load() }

func (c *Client) failAll(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ch := range c.pending {
		select {
		case ch <- rpcMsg{Error: &struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		}{-1, err.Error(), nil}}:
		default:
		}
		delete(c.pending, id)
	}
}

func (c *Client) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 32<<20)
	for sc.Scan() {
		c.dispatch(sc.Bytes())
	}
}

func (c *Client) dispatch(line []byte) {
	var m rpcMsg
	if json.Unmarshal(line, &m) != nil || m.ID == nil {
		return // notifications and garbage are ignored
	}
	if m.Method != "" { // server → client request (roots/sampling…): decline politely
		_ = c.reply(*m.ID, nil, "method not supported")
		return
	}
	var id int64
	if json.Unmarshal(*m.ID, &id) != nil {
		return
	}
	c.mu.Lock()
	ch := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

func (c *Client) reply(id json.RawMessage, result any, errMsg string) error {
	m := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id)}
	if errMsg != "" {
		m["error"] = map[string]any{"code": -32601, "message": errMsg}
	} else {
		m["result"] = result
	}
	return c.send(m)
}

func (c *Client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if c.cfg.Transport == "http" {
		return nil // handled in httpCall
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) notify(method string, params any) error {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if c.cfg.Transport == "http" {
		_, err := c.httpPost(context.Background(), msg, false)
		return err
	}
	return c.send(msg)
}

// errStreamEnded is the failure for an SSE reply stream that closed without
// delivering the response. Legacy connections surface it; modern connections
// re-issue the request under a fresh id, because 2026-07-28 has no
// resumability and the spec requires exactly that retry.
var errStreamEnded = errors.New("stream ended without a response")

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.modern.Load() {
		// the modern protocol has no handshake: version, capabilities and
		// identity ride on every single request instead
		params = withModernMeta(params)
	}
	id := c.nextID.Add(1)
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if c.cfg.Transport == "http" {
		m, err := c.httpPost(ctx, msg, true)
		if err != nil && c.modern.Load() && errors.Is(err, errStreamEnded) {
			// a modern stream that ends without the response loses the
			// request; re-issuing the same request under a NEW id is both
			// spec-mandated and safe, because the protocol is stateless and
			// the old id was never answered
			msg["id"] = c.nextID.Add(1)
			m, err = c.httpPost(ctx, msg, true)
		}
		if err != nil {
			return nil, err
		}
		if m.Error != nil {
			return nil, &rpcError{Code: m.Error.Code, Message: m.Error.Message, Data: m.Error.Data}
		}
		return m.Result, nil
	}
	ch := make(chan rpcMsg, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.send(msg); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, &rpcError{Code: m.Error.Code, Message: m.Error.Message, Data: m.Error.Data}
		}
		return m.Result, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// httpPost implements the streamable-HTTP transport: JSON or SSE replies.
func (c *Client) httpPost(ctx context.Context, msg map[string]any, wantReply bool) (rpcMsg, error) {
	return c.post(ctx, msg, wantReply, false)
}

func (c *Client) post(ctx context.Context, msg map[string]any, wantReply, refreshed bool) (rpcMsg, error) {
	b, _ := json.Marshal(msg)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	if c.modern.Load() {
		// the modern transport mirrors the body fields into headers for
		// intermediaries; MCP-Protocol-Version must equal the _meta value the
		// body carries, or the server rejects with HeaderMismatch
		method, _ := msg["method"].(string)
		req.Header.Set("MCP-Protocol-Version", modernVersion)
		req.Header.Set("Mcp-Method", method)
		if method == "tools/call" {
			if p, ok := msg["params"].(map[string]any); ok {
				name, _ := p["name"].(string)
				req.Header.Set("Mcp-Name", headerValue(name))
				if args, ok := p["arguments"].(map[string]any); ok {
					c.mirrorParamHeaders(req.Header, name, args)
				}
			}
		}
	} else if c.version != "" {
		// legacy 2025-06-18 and later require the negotiated version on every
		// POST after initialize; 2025-03-26 servers simply ignore the header
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	if c.cfg.Token != nil {
		tok, err := c.cfg.Token(ctx, refreshed)
		if err != nil {
			var ae *AuthRequiredError
			if errors.As(err, &ae) {
				ae.URL = c.cfg.URL
			}
			return rpcMsg{}, err
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	if !c.modern.Load() {
		// the modern transport has no sessions: no capture, no echo
		c.mu.Lock()
		if c.sessionID != "" {
			req.Header.Set("Mcp-Session-Id", c.sessionID)
		}
		c.mu.Unlock()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return rpcMsg{}, err
	}
	defer resp.Body.Close()
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" && !c.modern.Load() {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	if resp.StatusCode == http.StatusUnauthorized {
		if c.cfg.Token != nil && !refreshed { // the token may simply have expired: refresh once and retry
			io.Copy(io.Discard, resp.Body)
			return c.post(ctx, msg, wantReply, true)
		}
		return rpcMsg{}, authRequired(c.cfg.URL, resp.Header)
	}
	if resp.StatusCode/100 != 2 {
		// the body is kept on the error because the era probe must inspect
		// it: a 400 carrying a modern JSON-RPC error means a modern server,
		// an empty or non-modern body means a legacy endpoint
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return rpcMsg{}, &httpStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	if !wantReply {
		io.Copy(io.Discard, resp.Body)
		return rpcMsg{}, nil
	}
	wantID := msg["id"]
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 32<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue // covers the comment lines servers send as keep-alive
			}
			var m rpcMsg
			if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &m) == nil && m.ID != nil && m.Method == "" {
				var id int64
				_ = json.Unmarshal(*m.ID, &id)
				if fmt.Sprint(id) == fmt.Sprint(wantID) {
					return m, nil
				}
			}
		}
		return rpcMsg{}, errStreamEnded
	}
	var m rpcMsg
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return rpcMsg{}, err
	}
	return m, nil
}

// ListTools returns every tool the server offers (following pagination).
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	for i := 0; i < 20; i++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var r struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
			// ttlMs and cacheScope (2026-07-28 freshness hints) are
			// intentionally ignored: atlas re-lists on every connect and
			// has no shared cache for them to matter to.
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Tools...)
		if r.NextCursor == "" {
			break
		}
		cursor = r.NextCursor
	}
	if c.cfg.Transport == "http" && c.modern.Load() {
		// x-mcp-header validation is an http-client obligation only: the
		// annotations exist so network intermediaries can route on them, and
		// stdio servers have no headers to mirror into.
		return c.validateTools(all), nil
	}
	return all, nil
}

// validateTools enforces the x-mcp-header constraints the spec places on
// http clients, and remembers the mirroring specs for CallTool.
func (c *Client) validateTools(ts []Tool) []Tool {
	c.hdrMu.Lock()
	c.paramHeaders = map[string][]paramHeader{}
	c.hdrMu.Unlock()
	out := make([]Tool, 0, len(ts))
	for _, t := range ts {
		specs, ok := headerSpecs(t.InputSchema)
		if !ok {
			// the spec orders the tool excluded from tools/list rather than
			// called with a half-valid header set, so one malformed
			// annotation cannot poison a request. The plain log package is
			// used (not a returned error) because the exclusion must not
			// fail the whole listing: the warning leaves a trail for why a
			// tool silently vanished from the server page.
			log.Printf("mcp: excluding tool %q of server %q from tools/list: its inputSchema x-mcp-header annotations violate the spec", t.Name, c.cfg.Name)
			continue
		}
		if len(specs) > 0 {
			c.hdrMu.Lock()
			c.paramHeaders[t.Name] = specs
			c.hdrMu.Unlock()
		}
		out = append(out, t)
	}
	return out
}

// CallTool invokes a tool and flattens its result to text.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var a any = map[string]any{}
	if len(bytes.TrimSpace(args)) > 0 {
		_ = json.Unmarshal(args, &a)
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": a})
	if err != nil {
		// a modern server rejects a tools/call whose mirrored headers no
		// longer match its schema with HeaderMismatch; the spec says re-list
		// tools and retry once, so a schema change does not wedge the tool
		var re *rpcError
		if c.cfg.Transport == "http" && c.modern.Load() && errors.As(err, &re) && re.Code == -32020 {
			if _, lerr := c.ListTools(ctx); lerr == nil {
				raw, err = c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": a})
			}
		}
		if err != nil {
			return "", err
		}
	}
	return flattenToolResult(name, raw)
}

// flattenToolResult turns one tools/call result into text: structuredContent
// is preferred (the server vouches that it matches the output schema), with
// the content blocks flattened for reading as the fallback. A resultType of
// input_required is an MRTR turn: atlas has no interactive surface to gather
// the input, so the call fails with an honest description of what the server
// asked for, letting the agent model adapt or explain instead of stalling.
func flattenToolResult(tool string, raw json.RawMessage) (string, error) {
	var r struct {
		ResultType        string                     `json:"resultType"`
		StructuredContent json.RawMessage            `json:"structuredContent"`
		Content           []contentBlock             `json:"content"`
		IsError           bool                       `json:"isError"`
		InputRequests     map[string]json.RawMessage `json:"inputRequests"`
		RequestState      string                     `json:"requestState"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return string(raw), nil
	}
	// A missing resultType is "complete": legacy servers never send one and
	// the spec orders treating absence as complete. Anything unrecognized is
	// invalid rather than guessed at, because the result is a union whose
	// members cannot be told apart any other way.
	switch r.ResultType {
	case "", "complete":
	case "input_required":
		return "", inputRequiredError(tool, r.InputRequests, r.RequestState)
	default:
		return "", fmt.Errorf("tool %s returned an invalid resultType %q", tool, r.ResultType)
	}
	var text string
	if len(r.StructuredContent) > 0 && !bytes.Equal(bytes.TrimSpace(r.StructuredContent), []byte("null")) {
		var v any
		if json.Unmarshal(r.StructuredContent, &v) == nil {
			if s, ok := v.(string); ok {
				text = s // a bare string payload reads better without JSON quoting
			} else {
				b, _ := json.Marshal(v)
				text = string(b)
			}
		}
	}
	if text == "" {
		var parts []string
		for _, b := range r.Content {
			switch b.Type {
			case "text":
				parts = append(parts, b.Text)
			case "image", "audio":
				parts = append(parts, fmt.Sprintf("[%s content, %s — not shown]", b.Type, b.MimeType))
			case "resource":
				parts = append(parts, b.Resource.URI+"\n"+b.Resource.Text)
			case "resource_link":
				// a resource_link is a pointer, not the bytes: the uri is
				// what atlas could act on, and the name says what it is
				if b.Name != "" {
					parts = append(parts, strings.TrimSpace(b.URI+"\n"+b.Name))
				} else {
					parts = append(parts, b.URI)
				}
			}
		}
		text = strings.Join(parts, "\n")
	}
	if r.IsError {
		return "", errors.New(text)
	}
	return text, nil
}

type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	Name     string `json:"name"`
	URI      string `json:"uri"`
	Resource struct {
		URI  string `json:"uri"`
		Text string `json:"text"`
	} `json:"resource"`
}

// inputRequiredError describes an MRTR input_required result: the request keys
// plus a compact description of each, and the opaque requestState. Atlas has
// no elicitation surface, so this is what the agent model gets to work with.
func inputRequiredError(tool string, reqs map[string]json.RawMessage, state string) error {
	var b strings.Builder
	b.WriteString("the server needs more input before it can finish tool ")
	b.WriteString(tool)
	b.WriteString(" (resultType input_required)")
	if len(reqs) > 0 {
		b.WriteString("; it asked for:")
		// sorted keys so repeated calls read identically
		keys := make([]string, 0, len(reqs))
		for k := range reqs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i > 0 {
				b.WriteString(";")
			}
			b.WriteString(" ")
			b.WriteString(k)
			if d := describeInputRequest(reqs[k]); d != "" {
				b.WriteString(": ")
				b.WriteString(d)
			}
		}
	}
	if state != "" {
		b.WriteString("; requestState: ")
		b.WriteString(state)
	}
	return errors.New(b.String())
}

// describeInputRequest renders one input request compactly: the human-facing
// message or prompt text when the request carries one, otherwise the request
// itself truncated, so the model can still see what the server wanted.
func describeInputRequest(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	m, _ := v.(map[string]any)
	if p, ok := m["params"].(map[string]any); ok {
		// input requests are full JSON-RPC request objects: the text lives
		// one level down, under params
		for _, k := range []string{"message", "prompt"} {
			if s, _ := p[k].(string); s != "" {
				return s
			}
		}
	}
	if s, _ := m["message"].(string); s != "" {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}
