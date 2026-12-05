package agent

import (
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"atlas/internal/llm"
)

// ── written-out tool calls ───────────────────────────────────────────────────
//
// A provider that does not parse its own chat template — the local OpenAI-compatible servers
// behind Qwen-style models are the usual culprits — sometimes delivers the model's tool call as
// REPLY TEXT: a pair of leaked marker runes around a JSON body, an XML wrapper, or a bare JSON
// object naming the tool. Without recovery the reply looks finished (no structured tool calls
// arrived), the run ends, and the user is handed raw markers as the answer while nothing was
// executed. Recovery turns the written call back into the real one and runs it; scrubbing keeps
// the wrappers out of everything that stays behind — narration, history, the final answer — so
// markers never reach the user in any form.

// writtenSeq stamps recovered calls with unique IDs: a tool result pairs with its call by ID in
// the message history, so a fabricated ID must never collide with another call's.
var writtenSeq atomic.Uint64

var (
	// The XML wrapper family a model writes around calls: <tool_call(s)>, <function_call(s)>,
	// <tool_use> and close-tag variants. Go's regexp has no backreferences, so "any of the
	// family" is one alternation and a close tag may nominally differ from its open — both sides
	// are wrappers of the same thing, and a wrong pairing still bounds a call-shaped block.
	xmlToolPairRe = regexp.MustCompile(`(?is)<\s*(?:tool_calls?|function_calls?|tool_use)\b[^>]*>(.*?)</\s*(?:tool_calls?|function_calls?|tool_use)\s*>`)
	// An open wrapper with no close: a stream cut mid-call. The call runs to the end of the
	// stretch it was found in.
	xmlToolOpenRe = regexp.MustCompile(`(?is)<\s*(?:tool_calls?|function_calls?|tool_use)\b[^>]*>`)
	// The invoke family: a call written as its own XML element — an open tag carrying the
	// tool name with parameter elements inside — standing alone or nested inside a wrapper
	// from the family above. A separate family so the wrapper around it is cut and recovered
	// as one block: matched on its own as well, the same written call would run twice.
	xmlInvokePairRe = regexp.MustCompile(`(?is)<\s*invoke\b[^>]*>(.*?)</\s*invoke\s*>`)
	xmlInvokeOpenRe = regexp.MustCompile(`(?is)<\s*invoke\b[^>]*>`)
	// The pieces of one XML-shaped call. The name alternation stops at word boundaries so
	// wrapper tags never match as callers — the underscore keeps \b from firing. \x27 is the
	// single quote, written as an escape so both quote styles (and none at all) match.
	xmlCallNameAttrRe = regexp.MustCompile("(?is)<\\s*(?:invoke|function|tool)\\b[^>]*?\\bname\\s*=\\s*[\"\\x27]?\\s*([A-Za-z0-9_.\\-]+)")
	// The Qwen3-Coder spelling of the name: a function_name element.
	xmlFunctionNameRe = regexp.MustCompile(`(?is)<\s*function_name\b[^>]*>(.*?)</\s*function_name\s*>`)
	// A parameter element and its shorter spellings; the value may span lines and may be empty.
	xmlParamRe = regexp.MustCompile("(?is)<\\s*(?:parameter|param|arg)\\b[^>]*?\\bname\\s*=\\s*[\"\\x27]?([A-Za-z0-9_.\\-]+)[\"\\x27]?[^>]*>(.*?)</\\s*(?:parameter|param|arg)\\s*>")
	// A parameters block: the Qwen3-Coder spelling pairs it with function_name and carries
	// the whole argument object as raw JSON inside.
	xmlParametersJSONRe = regexp.MustCompile(`(?is)<\s*parameters\b[^>]*>(.*?)</\s*parameters\s*>`)
	// Code fences: a fenced example of the call format ("here is what a call looks like") is
	// documentation. Recovery must not execute it and scrubbing must not mangle it, so fence
	// contents are copied through verbatim and never searched for spans.
	writFenceRe = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
)

// xmlFamilies lists the wrapper families outermost first. Closed pairs are collected family by
// family over the blanked text, so an invoke nested inside a tool_calls wrapper is blanked away
// with its wrapper before the invoke family is searched — one written call, one span, one
// execution, whichever shapes it happens to wear.
var xmlFamilies = []struct {
	pair, open *regexp.Regexp
	fullBody   bool // the span body keeps the element tags rather than the interior alone
}{
	{xmlToolPairRe, xmlToolOpenRe, false},
	{xmlInvokePairRe, xmlInvokeOpenRe, true}, // the invoke family carries the tool name on its open tag
}

// isMarkerRune reports whether r is a template marker leaked into text: a private-use character
// (where chat templates park their special tokens when the server renders them literally instead
// of parsing them) or a C0 control other than newline and tab, which never appear in narration.
// The detection is structural on purpose — which rune a given template leaks is unknowable here,
// and "any private-use rune" covers the family.
func isMarkerRune(r rune) bool {
	return (r >= 0xE000 && r <= 0xF8FF) || (r < 0x20 && r != '\n' && r != '\t')
}

// wspan is a stretch of reply text carrying a written-out call: the byte range [start, end) to
// cut, and body, the part that holds the call's JSON.
type wspan struct {
	start, end int
	body       string
	// set when the span came from an XML wrapper or invoke: it was cut as a call container,
	// so a body that recovers nothing is a dropped action, not paired marker prose
	xml bool
}

// regionSpans finds the written-call spans in one fence-free stretch of reply. Spans never
// overlap: every match is blanked (length-preserving, so indices stay honest) before the next
// search runs — the closed wrappers of each family first, then the earliest unclosed one, then
// the leaked marker runes.
func regionSpans(region string) []wspan {
	var spans []wspan
	blanked := region
	for _, fam := range xmlFamilies {
		for _, m := range fam.pair.FindAllStringSubmatchIndex(blanked, -1) {
			lo, hi := m[2], m[3] // the wrapper interior: a JSON body, or the calls it carries
			if fam.fullBody {
				lo, hi = m[0], m[1]
			}
			spans = append(spans, wspan{start: m[0], end: m[1], body: region[lo:hi], xml: true})
			blanked = blanked[:m[0]] + strings.Repeat(" ", m[1]-m[0]) + blanked[m[1]:]
		}
	}
	// An unclosed wrapper is a stream cut mid-call: its span runs to the end of the stretch,
	// open tag included — the XML shapes carry the tool name on that tag. Only the earliest
	// open counts (everything after it was swallowed), and closed spans inside it are
	// dropped: their calls are recovered once, out of the swallowing span body.
	openAt := -1
	for _, fam := range xmlFamilies {
		if om := fam.open.FindStringIndex(blanked); om != nil && (openAt < 0 || om[0] < openAt) {
			openAt = om[0]
		}
	}
	if openAt >= 0 {
		kept := spans[:0]
		for _, s := range spans {
			if s.start < openAt {
				kept = append(kept, s)
			}
		}
		spans = append(kept, wspan{start: openAt, end: len(region), body: region[openAt:], xml: true})
		blanked = blanked[:openAt] + strings.Repeat(" ", len(region)-openAt) + blanked[len(region):]
	}
	// Leaked marker runes pair up: what sits between two of them is the call's body. An unpaired
	// last marker opens a span to the end only when a call shape follows it — otherwise it is a
	// stray rune, stripped below, not allowed to swallow the rest of the reply.
	type mark struct{ at, w int }
	var marks []mark
	for i, r := range blanked {
		if isMarkerRune(r) {
			marks = append(marks, mark{at: i, w: len(string(r))})
		}
	}
	for k := 0; k+1 < len(marks); k += 2 {
		spans = append(spans, wspan{start: marks[k].at, end: marks[k+1].at + marks[k+1].w,
			body: region[marks[k].at+marks[k].w : marks[k+1].at]})
	}
	if len(marks)%2 == 1 {
		last := marks[len(marks)-1]
		if rest := strings.TrimSpace(region[last.at+last.w:]); strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") {
			spans = append(spans, wspan{start: last.at, end: len(region), body: region[last.at+last.w:]})
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans
}

// jsonBodies splits a span body into the JSON objects it carries: the whole body when it is one
// object (the common case), otherwise its non-empty lines — Qwen-style templates emit one call
// per line. Bodies that are neither are not calls; the caller's nudge path handles them.
func jsonBodies(span string) []string {
	span = strings.TrimSpace(stripMarkers(span))
	if span == "" {
		return nil
	}
	if strings.HasPrefix(span, "{") && json.Valid([]byte(span)) {
		return []string{span}
	}
	var out []string
	for _, line := range strings.Split(span, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "{") {
			out = append(out, line)
		}
	}
	return out
}

// stripMarkers removes leaked marker runes: they are never meaningful text.
func stripMarkers(text string) string {
	return strings.Map(func(r rune) rune {
		if isMarkerRune(r) {
			return -1
		}
		return r
	}, text)
}

// writtenArgs picks the arguments out of a parsed call object. Providers name the field
// arguments, parameters or input; a call without any is still a call (built-ins without
// parameters emit exactly this shape). The value passes through unrepaired on purpose:
// execTools already salvages broken JSON arguments with the same machinery it uses for typed
// calls, and one repair path is enough.
func writtenArgs(raws ...json.RawMessage) string {
	for _, r := range raws {
		if len(r) > 0 && string(r) != "null" {
			return string(r)
		}
	}
	return "{}"
}

// xmlShaped reports whether a span body carries XML call syntax rather than JSON: an invoke
// element, a function_name element, or a parameters block. It gates the XML pass because a
// parameters block can hold raw JSON on its own line — the JSON pass would lift that line and
// silently drop the call wrapped around it.
func xmlShaped(body string) bool {
	return xmlInvokePairRe.MatchString(body) || xmlInvokeOpenRe.MatchString(body) ||
		xmlFunctionNameRe.MatchString(body) || xmlParametersJSONRe.MatchString(body)
}

// parseSpanBody turns a span body into calls. XML shapes first, then JSON: every invoke
// element in the body is its own call (a wrapper may carry several in parallel), a body with
// none is one call in the function_name spelling, and everything else goes through the JSON
// pass. Only names the engine has count as calls; a body naming anything else is prose or a
// hallucinated tool, and its name is returned once as unparsed so the runner can nudge the
// model instead of silently dropping its action.
func (e *Engine) parseSpanBody(body string, calls *[]llm.ToolCall, unparsed *string) {
	if xmlShaped(body) {
		if subs := xmlInvokePairRe.FindAllStringSubmatch(body, -1); len(subs) > 0 {
			for _, sub := range subs {
				e.parseXMLCall(sub[0], calls, unparsed)
			}
			return
		}
		e.parseXMLCall(body, calls, unparsed)
		return
	}
	for _, b := range jsonBodies(body) {
		var c struct {
			Name       string          `json:"name"`
			Tool       string          `json:"tool"`
			Arguments  json.RawMessage `json:"arguments"`
			Parameters json.RawMessage `json:"parameters"`
			Input      json.RawMessage `json:"input"`
		}
		if json.Unmarshal([]byte(b), &c) != nil || (c.Name == "" && c.Tool == "") {
			continue
		}
		name := c.Name
		if name == "" {
			name = c.Tool
		}
		if _, ok := e.Tools.Get(name); ok {
			*calls = append(*calls, llm.ToolCall{
				ID: fmt.Sprintf("written-%d", writtenSeq.Add(1)), Name: name,
				Arguments: writtenArgs(c.Arguments, c.Parameters, c.Input)})
		} else if *unparsed == "" {
			*unparsed = name
		}
	}
}

// parseXMLCall turns one XML-shaped call element into a ToolCall: the name from the open tag
// attribute or a function_name element, the arguments from the parameter elements. A
// call-shaped element naming nothing recoverable is reported as unparsed instead of dropped:
// its span was already cut from the narration, and a call that vanishes without a trace is
// exactly the "answer arrived, nothing ran" failure this file exists to prevent.
func (e *Engine) parseXMLCall(el string, calls *[]llm.ToolCall, unparsed *string) {
	name := ""
	if m := xmlCallNameAttrRe.FindStringSubmatch(el); m != nil {
		name = m[1]
	} else if m := xmlFunctionNameRe.FindStringSubmatch(el); m != nil {
		name = strings.TrimSpace(stripMarkers(m[1]))
	}
	if name == "" {
		// A tag-shaped body naming no tool: surface a snippet so the runner nudges rather
		// than letting the cut swallow the action without a word.
		if t := strings.TrimSpace(el); strings.Contains(t, "<") && strings.Contains(t, ">") && *unparsed == "" {
			*unparsed = writtenSnippet(t)
		}
		return
	}
	name = html.UnescapeString(name)
	if _, ok := e.Tools.Get(name); !ok {
		if *unparsed == "" {
			*unparsed = name
		}
		return
	}
	*calls = append(*calls, llm.ToolCall{
		ID: fmt.Sprintf("written-%d", writtenSeq.Add(1)), Name: name, Arguments: xmlCallArgs(el)})
}

// xmlCallArgs collects the arguments of one XML call. A parameters block or a generically
// named parameter carrying a JSON object passes through raw — the same reasoning as writtenArgs:
// execTools salvages broken JSON, and one repair path is enough. Otherwise the named parameter
// elements become one object with values typed the way JSON would type them, because a numeric
// tool parameter arriving as a quoted string fails validation downstream. No parameters at
// all is still a call: built-ins without parameters emit exactly this shape.
func xmlCallArgs(el string) string {
	if raw, ok := xmlRawArgs(el); ok {
		return raw
	}
	obj := map[string]any{}
	for _, m := range xmlParamRe.FindAllStringSubmatch(el, -1) {
		obj[m[1]] = xmlScalar(strings.TrimSpace(html.UnescapeString(stripMarkers(m[2]))))
	}
	if len(obj) == 0 {
		return "{}"
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// xmlRawArgs finds an argument object passed whole: a parameters block whose body is a JSON
// object, or one parameter under a generic name (arguments, parameters, input, args) carrying
// one. Raw on purpose — it passes unrepaired like every other recovered body.
func xmlRawArgs(el string) (string, bool) {
	isObj := func(s string) (string, bool) {
		t := strings.TrimSpace(stripMarkers(s))
		return t, strings.HasPrefix(t, "{") && json.Valid([]byte(t))
	}
	if m := xmlParametersJSONRe.FindStringSubmatch(el); m != nil {
		if t, ok := isObj(m[1]); ok {
			return t, true
		}
	}
	for _, m := range xmlParamRe.FindAllStringSubmatch(el, -1) {
		switch strings.ToLower(m[1]) {
		case "arguments", "parameters", "input", "args":
			if t, ok := isObj(m[2]); ok {
				return t, true
			}
		}
	}
	return "", false
}

// xmlScalar types a parameter value the way JSON would: booleans and null keep their kind,
// embedded JSON stays structured, numbers stay numbers. Everything else is a string.
func xmlScalar(v string) any {
	switch v {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
		var decoded any
		if json.Unmarshal([]byte(v), &decoded) == nil {
			return decoded
		}
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		return n
	}
	return v
}

// writtenSnippet condenses an unrecoverable call body to its first line, capped short: it
// exists only so the nudge can tell the model what was not understood, not to narrate it.
func writtenSnippet(el string) string {
	s := strings.TrimSpace(stripMarkers(el))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// recoverWritten recovers written-out calls from BOTH channels a reply arrives on. Content is
// scanned first; when it holds nothing recoverable, the reasoning channel is scanned too. A
// server that does not parse its own chat template can park the whole reply — the tool call
// included — in the reasoning channel: an unclosed think tag the splitter routes there, or a
// reasoning_content field the template renders as text. A call living only there recovers
// nothing from content, the run ends, and the final-answer fallback prints the reasoning raw —
// XML shown as text. When the reasoning channel yields the call, its scrubbed narration
// replaces empty content (the reply lived entirely there) and the reasoning itself is
// scrubbed so the thinking tile shows no call syntax either.
func (e *Engine) recoverWritten(content, reasoning string) (calls []llm.ToolCall, outContent, outReasoning, unparsed string) {
	calls, outContent, unparsed = e.writtenToolCalls(content)
	if len(calls) == 0 && unparsed == "" && strings.TrimSpace(reasoning) != "" {
		var rc []llm.ToolCall
		var rs, ru string
		rc, rs, ru = e.writtenToolCalls(reasoning)
		if len(rc) > 0 || ru != "" {
			if strings.TrimSpace(outContent) == "" {
				outContent = rs
			}
			return rc, outContent, rs, ru
		}
	}
	return calls, outContent, reasoning, unparsed
}

// processWritten walks the reply once, fence by fence: fence contents are copied through
// untouched, and each fence-free stretch between them has its call spans cut out (parsed into
// calls when recover is set) and its stray marker runes stripped. A reply with nothing to
// recover comes back byte-identical, so callers can compare to know whether anything happened.
func (e *Engine) processWritten(text string, recover bool) (calls []llm.ToolCall, stripped, unparsed string) {
	if e.Tools == nil || strings.TrimSpace(text) == "" {
		return nil, text, ""
	}
	// A whole-body JSON call: the model wrote the request as its entire answer, no wrappers at
	// all. Only recovered, never scrubbed — without wrappers there is nothing to hide.
	if recover {
		if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") && json.Valid([]byte(t)) {
			var keep []llm.ToolCall
			var name string
			e.parseSpanBody(t, &keep, &name)
			if len(keep) > 0 {
				return keep, "", ""
			}
			if name != "" {
				return nil, text, name
			}
		}
	}
	var out strings.Builder
	found := false
	pos := 0
	scrub := func(region string) {
		spans := regionSpans(region)
		markerFree := true
		for _, r := range region {
			if isMarkerRune(r) {
				markerFree = false
				break
			}
		}
		if len(spans) == 0 && markerFree { // nothing to recover or scrub here
			out.WriteString(region)
			return
		}
		found = true
		si := 0
		for i, r := range region {
			for si < len(spans) && spans[si].end <= i {
				si++
			}
			if si < len(spans) && i >= spans[si].start { // inside a call span: cut
				continue
			}
			if isMarkerRune(r) { // a stray leaked marker: strip
				continue
			}
			out.WriteRune(r)
		}
		if recover {
			for _, s := range spans {
				before := len(calls)
				e.parseSpanBody(s.body, &calls, &unparsed)
				// An XML span was cut as a call container; if nothing came out of it, the
				// model tried to act and the action vanished with the cut. Surface a
				// snippet so the runner nudges instead of dropping it without a word.
				if s.xml && len(calls) == before && unparsed == "" {
					if t := strings.TrimSpace(stripMarkers(s.body)); t != "" {
						unparsed = writtenSnippet(t)
					}
				}
			}
		}
	}
	for _, f := range writFenceRe.FindAllStringIndex(text, -1) {
		scrub(text[pos:f[0]])
		out.WriteString(text[f[0]:f[1]]) // a fenced example is documentation: verbatim
		pos = f[1]
	}
	scrub(text[pos:])
	if !found {
		return nil, text, ""
	}
	return calls, strings.TrimSpace(out.String()), unparsed
}

// writtenToolCalls recovers the calls a model wrote into its reply text: run them for real, and
// return the narration that stays behind plus the name of a written call it could not recover (a
// call naming an unregistered tool) — the runner nudges the model about that one instead of
// delivering an answer that silently dropped the model's action.
func (e *Engine) writtenToolCalls(text string) (calls []llm.ToolCall, stripped, unparsed string) {
	return e.processWritten(text, true)
}

// scrubWrittenCalls removes written-call wrappers from text without executing them: the call
// already arrived through the tool-calling interface, and running the written echo too would run
// every call twice. What stays behind is narration only.
func (e *Engine) scrubWrittenCalls(text string) string {
	_, s, _ := e.processWritten(text, false)
	return s
}
