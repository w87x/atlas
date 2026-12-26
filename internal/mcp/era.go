package mcp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// The MCP world split in two with revision 2026-07-28. "Modern" servers speak a
// stateless protocol: there is no initialize handshake, and every request
// carries its protocol version, client capabilities and client identity in
// params._meta. Everything earlier (2025-11-25 and back, called "legacy")
// opens with the initialize handshake. Atlas is dual-era: it probes modern
// first and falls back to the handshake, because most deployed servers in
// late 2026 still speak a legacy revision.
const modernVersion = "2026-07-28"

// legacyVersions is newest first: the legacy handshake offers the newest legacy
// version the server listed when the probe learned one, and the client accepts
// whichever version the server answers with.
var legacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// clientMeta returns the params._meta object the modern protocol requires on
// every request. clientCapabilities is an empty object on purpose: atlas
// implements none of the optional modern capabilities, and the spec says an
// empty object is valid for exactly that client.
func clientMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    modernVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "atlas", "version": "0.1"},
	}
}

// withModernMeta merges the required _meta fields into request params. Every
// call site in this package passes either nil or a map, so the merge is a plain
// map insert; a non-map params value is left untouched rather than corrupted.
func withModernMeta(params any) any {
	if params == nil {
		return map[string]any{"_meta": clientMeta()}
	}
	if m, ok := params.(map[string]any); ok {
		if _, has := m["_meta"]; !has {
			m["_meta"] = clientMeta()
		}
		return m
	}
	return params
}

// rpcError is a JSON-RPC error response kept as a type, so the era probe and
// the HeaderMismatch retry can look at the code and data instead of a flat
// string.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

// specErrCode reports whether a code is in the -32020..-32099 range the
// 2026-07-28 spec reserves for itself. Only a modern server can emit one of
// these, so seeing one pins the era without any fallback.
func specErrCode(code int) bool { return code <= -32020 && code >= -32099 }

// unsupportedVersions pulls data.supported out of an UnsupportedProtocolVersion
// error (-32022): the list of versions the server can actually serve.
func unsupportedVersions(e *rpcError) []string {
	if e == nil || len(e.Data) == 0 {
		return nil
	}
	var d struct {
		Supported []string `json:"supported"`
	}
	if json.Unmarshal(e.Data, &d) != nil {
		return nil
	}
	return d.Supported
}

// negotiateSupported decides how to proceed when a server lists the protocol
// versions it supports: stay modern, restart as legacy with the newest legacy
// version the server listed, or fail naming both sides when they have nothing
// in common. An empty list means "the server already answered our modern
// request, take it at its word".
func negotiateSupported(supported []string) (legacyOffer string, err error) {
	if len(supported) == 0 {
		return "", nil
	}
	has := map[string]bool{}
	for _, v := range supported {
		has[v] = true
	}
	if has[modernVersion] {
		return "", nil // the requested version is supported after all: stay modern
	}
	for _, v := range legacyVersions {
		if has[v] {
			return v, nil
		}
	}
	return "", fmt.Errorf("no protocol version in common: the server supports %v, atlas supports %s and legacy %v", supported, modernVersion, legacyVersions)
}

// httpStatusError is a non-2xx HTTP reply. The body is kept because the era
// probe has to inspect it: a 400 whose body is a modern JSON-RPC error means
// a modern server, an empty or non-modern body means a legacy endpoint.
type httpStatusError struct {
	status int
	body   string
}

func (e *httpStatusError) Error() string {
	return "HTTP " + strconv.Itoa(e.status) + ": " + e.body
}

// modernBodyError recognizes a JSON-RPC error that only a modern server would
// put into an HTTP error body. The reserved -32020..-32099 range is the
// reliable signal; some servers reject with a generic code while naming the
// modern version or the _meta fields in the message, so those mentions count
// too. Anything else (or no parsable error at all) means the endpoint is
// legacy.
func modernBodyError(body string) *rpcError {
	var m struct {
		Error *rpcError `json:"error"`
	}
	if json.Unmarshal([]byte(body), &m) != nil || m.Error == nil {
		return nil
	}
	if specErrCode(m.Error.Code) {
		return m.Error
	}
	lower := strings.ToLower(m.Error.Message)
	for _, marker := range []string{"2026-07-28", "protocolversion", "_meta"} {
		if strings.Contains(lower, marker) {
			return m.Error
		}
	}
	return nil
}

// modernProbeError classifies a probe failure as a recognized modern JSON-RPC
// error, if it is one: directly on stdio, or inside an HTTP error body on http.
func modernProbeError(err error) *rpcError {
	if err == nil {
		return nil
	}
	var re *rpcError
	if errors.As(err, &re) && specErrCode(re.Code) {
		return re
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return modernBodyError(se.body)
	}
	return nil
}

// isTchar implements the RFC 9110 field-name token character set, which the
// spec requires of x-mcp-header names: CR/LF and separators are simply not
// token characters, so this one check enforces header-safety of the name.
func isTchar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	// 0x27 is the apostrophe tchar; it is spelled as a number so no apostrophe
	// appears in this file, per house rule.
	return b == 0x27 || strings.IndexByte("!#$%&*+-.^_`|~", b) >= 0
}

// headerValue renders a value for the Mcp-Name and Mcp-Param-{Name} headers.
// A value that is not plain visible ASCII (or that merely looks like the
// base64 sentinel) is wrapped as =?base64?<b64>?= so servers and
// intermediaries can decode it; the disguise rule exists so a literal
// sentinel-looking value cannot be mistaken for an encoded one.
func headerValue(v string) string {
	if headerSafe(v) {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// headerSafe reports whether a value can travel as a plain header value: HTTP
// field values are visible ASCII, space and tab only, and leading/trailing
// whitespace is unsafe because intermediaries strip it.
func headerSafe(v string) bool {
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b == '\t' || b == ' ' || (b >= 0x21 && b <= 0x7E) {
			continue
		}
		return false
	}
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") {
		return false
	}
	if len(v) > 0 {
		last := len(v) - 1
		if v[0] == ' ' || v[0] == '\t' || v[last] == ' ' || v[last] == '\t' {
			return false
		}
	}
	return true
}

// paramHeader is one x-mcp-header annotation of a tool: the argument found at
// path (a chain of object property names only) is mirrored into
// Mcp-Param-{name} on modern http tools/call requests.
type paramHeader struct {
	name string
	path []string
}

// headerSpecs validates the x-mcp-header annotations of one inputSchema and
// returns the mirroring specs. ok is false when any annotation violates the
// spec: an annotation outside the properties chain (under items, oneOf/anyOf/
// allOf, if/then/else, $ref and friends), a name that is empty or not an RFC
// 9110 token, a name that is duplicated case-insensitively, or an annotated
// property whose type is not primitive. The spec orders clients to exclude
// such a tool from tools/list entirely, so one malformed annotation cannot
// poison a request while the rest of the list stays usable.
func headerSpecs(schema json.RawMessage) ([]paramHeader, bool) {
	if len(schema) == 0 {
		return nil, true // nothing to annotate: legacy servers send no schema at all
	}
	var root any
	if json.Unmarshal(schema, &root) != nil {
		return nil, false // a broken schema cannot be validated: the tool is excluded
	}
	w := &headerWalker{seen: map[string]bool{}}
	if !w.walk(root, false, true, nil) {
		return nil, false
	}
	return w.specs, true
}

// headerWalker collects the annotations of one inputSchema.
type headerWalker struct {
	specs []paramHeader
	seen  map[string]bool
}

// walk visits one schema node. isProperty says this node was reached through a
// properties key; chainOK says the walk from the root has not passed through
// items or a composition keyword. An annotation is valid only when both hold,
// because the spec defines statically reachable as a chain consisting solely
// of properties keys. Nodes behind a broken chain are still visited, because
// an annotation found there makes the tool invalid rather than merely ignored.
func (w *headerWalker) walk(node any, isProperty, chainOK bool, path []string) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return true
	}
	if raw, has := m["x-mcp-header"]; has {
		if !isProperty || !chainOK {
			return false // statically unreachable: the spec says the tool is invalid
		}
		name, ok := raw.(string)
		if !ok || name == "" {
			return false
		}
		for i := 0; i < len(name); i++ {
			if !isTchar(name[i]) {
				return false
			}
		}
		lower := strings.ToLower(name)
		if w.seen[lower] {
			return false // case-insensitive uniqueness across the whole schema
		}
		w.seen[lower] = true
		if !primitiveType(m["type"]) {
			return false
		}
		p := make([]string, len(path))
		copy(p, path)
		w.specs = append(w.specs, paramHeader{name: name, path: p})
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for pname, sub := range props {
			if !w.walk(sub, true, chainOK, append(append(make([]string, 0, len(path)+1), path...), pname)) {
				return false
			}
		}
	}
	for k, v := range m {
		if k == "properties" || k == "x-mcp-header" {
			continue
		}
		if !w.walkAny(v, false, false) {
			return false
		}
	}
	return true
}

// walkAny recurses into the parts of a schema node that annotations must not
// live in (composition keywords, items, $ref targets and so on), to detect
// misplaced annotations.
func (w *headerWalker) walkAny(v any, isProperty, chainOK bool) bool {
	switch t := v.(type) {
	case map[string]any:
		return w.walk(t, isProperty, chainOK, nil)
	case []any:
		for _, x := range t {
			if !w.walkAny(x, isProperty, chainOK) {
				return false
			}
		}
	}
	return true
}

// primitiveType reports whether an annotated property may carry a mirrored
// header value. The spec permits string, integer and boolean only: number is
// explicitly forbidden (float formatting is not stable across languages), and
// composite types could smuggle structure into a header. A missing type is
// accepted because real-world schemas omit it constantly and the value encoder
// below already guarantees header safety whatever arrives.
func primitiveType(t any) bool {
	var types []string
	switch tv := t.(type) {
	case nil:
		return true
	case string:
		types = []string{tv}
	case []any:
		for _, x := range tv {
			s, ok := x.(string)
			if !ok {
				return false
			}
			types = append(types, s)
		}
	default:
		return false
	}
	for _, ty := range types {
		switch ty {
		case "string", "integer", "boolean":
		default:
			return false
		}
	}
	return true
}

// mirrorParamHeaders copies annotated argument values into Mcp-Param-{Name}
// headers on a modern tools/call POST. A value that is missing or null at the
// annotated path is skipped, per spec.
func (c *Client) mirrorParamHeaders(h http.Header, tool string, args map[string]any) {
	c.hdrMu.Lock()
	specs := c.paramHeaders[tool]
	c.hdrMu.Unlock()
	for _, sp := range specs {
		var v any = args
		for _, k := range sp.path {
			m, ok := v.(map[string]any)
			if !ok {
				v = nil
				break
			}
			v = m[k]
		}
		if v == nil {
			continue
		}
		h.Set("Mcp-Param-"+sp.name, headerValue(stringHeaderValue(v)))
	}
}

// stringHeaderValue renders an argument value the way the spec defines header
// mirroring: strings as-is, integers in decimal, booleans lowercase. JSON
// numbers arrive as float64; an integral float formats without a decimal
// point so 42 does not become "42.0".
func stringHeaderValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		if t == trunc64(t) && (t >= -(1 << 53)) && t <= (1<<53) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

// trunc64 avoids math.Trunc so this file stays dependency-light and obviously
// integer-exact.
func trunc64(f float64) float64 {
	if f >= 0 {
		return float64(int64(f))
	}
	return -float64(int64(-f))
}
