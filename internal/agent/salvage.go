package agent

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"assistant/internal/llm"
	"assistant/internal/tools"
)

func validToolArguments(raw string) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal([]byte(raw), &obj) == nil && obj != nil
}

// maxSalvageParams bounds fuzzy key repair to tools with small schemas: the fewer parameters, the
// less likely a Levenshtein rename lands on the wrong one.
const maxSalvageParams = 8

// schemaParamNames lists a tool's declared parameter names; nil when the schema declares no
// properties (built-ins without arguments, MCP tools whose server supplied no schema). Nothing is
// linted or renamed against an undescriptive schema, so it never yields false "unknown param" notes.
func schemaParamNames(tool *tools.Tool) []string {
	var sch struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if tool == nil || len(tool.Params) == 0 || json.Unmarshal(tool.Params, &sch) != nil || len(sch.Properties) == 0 {
		return nil
	}
	names := make([]string, 0, len(sch.Properties))
	for n := range sch.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// lintUnknownParams notes (in the tool result) keys the tool's schema does not declare — the call
// itself is unaffected: this teaches the model, it does not fail it.
func lintUnknownParams(tool *tools.Tool, raw string) string {
	names := schemaParamNames(tool)
	if len(names) == 0 {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return ""
	}
	var unknown []string
	for k := range obj {
		if !slices.Contains(names, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	sort.Strings(unknown)
	return "note: ignored unknown param(s): " + strings.Join(unknown, ", ")
}

// salvageToolArguments deterministically (no model) repairs tool-call arguments that are not valid
// JSON: extract the JSON fragment, strip trailing commas, normalize smart/single quotes and, for
// schemas of at most maxSalvageParams parameters, re-map close-enough keys (Levenshtein ≤2) onto the
// tool's real names. A write/exec tool refuses any repair that would alter semantics — renamed or
// unknown keys — so no guessed side effect ever runs; its callers get ok=false and answer with the
// original typed error. Read tools are always salvageable. The note explains what was changed.
func salvageToolArguments(tool *tools.Tool, raw string) (fixed, note string, ok bool) {
	names := schemaParamNames(tool)
	canFuzz := len(names) > 0 && len(names) <= maxSalvageParams
	frag := llm.ExtractJSON(raw)
	var obj map[string]json.RawMessage
	var renames, unknown []string
	for _, c := range []string{
		llm.FixJSONQuotes(llm.StripTrailingCommas(frag)),
		llm.StripTrailingCommas(llm.FixJSONQuotes(frag)),
		llm.StripTrailingCommas(frag),
		llm.FixJSONQuotes(frag),
		frag,
	} {
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(c), &m) == nil && m != nil {
			obj = m
			break
		}
	}
	switch {
	case obj != nil && canFuzz:
		obj, renames, unknown = canonicalizePairs(obj, names)
	case obj == nil && canFuzz:
		obj, renames, unknown = fuzzyPairs(llm.FixJSONQuotes(frag), names)
		if len(obj) == 0 {
			return "", "", false
		}
	case obj == nil:
		return "", "", false
	}
	if tool.Risk != tools.RiskRead && (len(renames) > 0 || len(unknown) > 0) {
		return "", "", false
	}
	b, err := json.Marshal(obj)
	if err != nil || !validToolArguments(string(b)) {
		return "", "", false
	}
	note = "note: malformed arguments were repaired automatically"
	if len(renames) > 0 {
		sort.Strings(renames)
		note += " — renamed " + strings.Join(renames, ", ")
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		note += " — ignored unknown param(s): " + strings.Join(unknown, ", ")
	}
	return string(b), note, true
}

// canonicalizePairs maps unknown keys of a parsed candidate onto close-enough schema names; keys
// that match nothing keep their name (the tool ignores them, the note reports them).
func canonicalizePairs(obj map[string]json.RawMessage, names []string) (out map[string]json.RawMessage, renames, unknown []string) {
	out = map[string]json.RawMessage{}
	for k, v := range obj {
		switch {
		case slices.Contains(names, k) || out[k] != nil:
			out[k] = v
		default:
			n := closestParam(names, k)
			if n == "" || out[n] != nil {
				out[k] = v
				unknown = append(unknown, k)
			} else {
				out[n] = v
				renames = append(renames, k+"→"+n)
			}
		}
	}
	return out, renames, unknown
}

// fuzzyPairs rebuilds an argument object from a fragment no cleaning could parse (small schemas
// only): top-level key/value fragments are scanned out leniently, keys are matched to the schema
// exactly or by edit distance, and values are coerced to JSON. Keys that match nothing are dropped
// and reported; empty values (a truncated call) are dropped with them.
func fuzzyPairs(frag string, names []string) (obj map[string]json.RawMessage, renames, dropped []string) {
	obj = map[string]json.RawMessage{}
	for _, p := range scanPairs(frag) {
		name := p.key
		if !slices.Contains(names, name) {
			n := closestParam(names, name)
			if n == "" || obj[n] != nil {
				dropped = append(dropped, name)
				continue
			}
			renames = append(renames, name+"→"+n)
			name = n
		}
		if obj[name] != nil {
			continue
		}
		obj[name] = jsonValue(p.val)
	}
	return obj, renames, dropped
}

// closestParam returns the schema name closest to key within edit distance 2, case-insensitive;
// ties go to the alphabetically first name. "" when nothing is close enough.
func closestParam(names []string, key string) string {
	lk := strings.ToLower(strings.TrimSpace(key))
	best, bestD := "", 3
	for _, n := range names {
		if d := llm.Levenshtein(lk, strings.ToLower(n)); d < bestD {
			best, bestD = n, d
		}
	}
	return best
}

type lenientPair struct{ key, val string }

// scanPairs pulls top-level "key": value fragments out of a badly malformed JSON object: keys may be
// double- or single-quoted or bare words, values run to the next top-level comma or the closing
// brace, and junk between pairs is resynced past. This is a last-ditch scan, not a parser.
func scanPairs(s string) []lenientPair {
	if i := strings.IndexByte(s, '{'); i >= 0 {
		s = s[i+1:]
	}
	var out []lenientPair
	for len(s) > 0 {
		for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r' || s[0] == ',') {
			s = s[1:]
		}
		if len(s) == 0 || s[0] == '}' {
			break
		}
		var key []byte
		if q := s[0]; q == '"' || q == '\'' {
			s = s[1:]
			for len(s) > 0 && s[0] != q {
				key = append(key, s[0])
				s = s[1:]
			}
			if len(s) > 0 {
				s = s[1:]
			}
		} else {
			for len(s) > 0 && isBareKeyByte(s[0]) {
				key = append(key, s[0])
				s = s[1:]
			}
		}
		for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
			s = s[1:]
		}
		var val []byte
		if len(s) == 0 {
			break
		}
		if s[0] != ':' { // no colon after the key: drop it and resync past the offending byte
			s = s[1:]
			continue
		}
		s = s[1:]
		for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
			s = s[1:]
		}
		depth := 0
	scan:
		for len(s) > 0 {
			c := s[0]
			switch {
			case c == '"' || c == '\'':
				q := c
				val = append(val, c)
				s = s[1:]
				for len(s) > 0 && s[0] != q {
					if s[0] == '\\' && len(s) > 1 {
						val = append(val, s[0], s[1])
						s = s[2:]
						continue
					}
					val = append(val, s[0])
					s = s[1:]
				}
				if len(s) > 0 {
					val = append(val, s[0])
					s = s[1:]
				}
			case c == ',' && depth == 0, c == '}' && depth == 0:
				break scan
			case c == '{' || c == '[':
				depth++
				val = append(val, c)
				s = s[1:]
			case c == '}' || c == ']':
				depth--
				val = append(val, c)
				s = s[1:]
			default:
				val = append(val, c)
				s = s[1:]
			}
		}
		if len(key) > 0 && len(val) > 0 {
			out = append(out, lenientPair{key: string(key), val: strings.TrimSpace(string(val))})
		}
	}
	return out
}

// isBareKeyByte reports whether a byte may appear in an unquoted key: a word character, a dot, a
// dash, or any UTF-8 continuation (non-ASCII keys scan through byte-wise).
func isBareKeyByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.', c >= 0x80:
		return true
	}
	return false
}

// jsonValue coerces a scanned value fragment into JSON: valid JSON is kept as is, a bare or
// dangling-quoted token becomes a JSON string.
func jsonValue(v string) json.RawMessage {
	v = strings.TrimSpace(v)
	if v == "" {
		return json.RawMessage(`""`)
	}
	if json.Valid([]byte(v)) {
		return json.RawMessage(v)
	}
	if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = v[1 : len(v)-1]
	} else if v[0] == '"' || v[0] == '\'' {
		v = v[1:]
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}
