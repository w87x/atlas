package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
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
	// Code fences: a fenced example of the call format ("here is what a call looks like") is
	// documentation. Recovery must not execute it and scrubbing must not mangle it, so fence
	// contents are copied through verbatim and never searched for spans.
	writFenceRe = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
)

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
}

// regionSpans finds the written-call spans in one fence-free stretch of reply. Spans never
// overlap: XML blocks are blanked (length-preserving, so indices stay honest) before marker runes
// are paired, and an unclosed XML wrapper is only recognized after every closed one.
func regionSpans(region string) []wspan {
	var spans []wspan
	blanked := region
	for _, m := range xmlToolPairRe.FindAllStringSubmatchIndex(region, -1) {
		spans = append(spans, wspan{start: m[0], end: m[1], body: region[m[2]:m[3]]})
		blanked = blanked[:m[0]] + strings.Repeat(" ", m[1]-m[0]) + blanked[m[1]:]
	}
	tail := 0
	for _, s := range spans {
		if s.end > tail {
			tail = s.end
		}
	}
	if om := xmlToolOpenRe.FindStringIndex(blanked[tail:]); om != nil {
		open := tail + om[0]
		spans = append(spans, wspan{start: open, end: len(region), body: region[tail+om[1]:]})
		blanked = blanked[:open] + strings.Repeat(" ", len(region)-open) + blanked[len(region):]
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

// parseSpanBody turns a span body's JSON objects into calls. Only names the engine has count as
// calls; a body naming anything else is prose or a hallucinated tool, and its name is returned
// once as unparsed so the runner can nudge the model instead of silently dropping its action.
func (e *Engine) parseSpanBody(body string, calls *[]llm.ToolCall, unparsed *string) {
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
				e.parseSpanBody(s.body, &calls, &unparsed)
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
