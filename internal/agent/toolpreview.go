package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"atlas/internal/redact"
	"atlas/internal/textutil"
)

// toolPreview produces a bounded, redacted view for activity events, never the arguments
// used for execution. It preserves the JSON structure so the client can render fields.
func toolPreview(toolName, raw string) (map[string]any, bool) {
	if len(raw) > 128<<10 {
		return map[string]any{"details": "Arguments are too large to preview"}, true
	}
	var v map[string]any
	if json.Unmarshal([]byte(raw), &v) != nil || v == nil {
		return nil, false
	}
	// core_script is the one tool whose argument IS the content: the program is what the user
	// reads while it runs (the tool card shows it whole, in a scrollable block), so it gets a
	// much larger budget and string cap than the glance every other argument needs.
	budget, strCap := 4000, 500
	if toolName == "core_script" {
		budget, strCap = 24000, 20000
	}
	truncated := false
	p := previewValue(v, "", 0, &budget, &truncated, strCap)
	return p.(map[string]any), truncated
}
func sensitiveToolKey(key string) bool {
	k := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(key))
	for _, s := range []string{"password", "passwd", "passphrase", "secret", "apikey", "accesstoken", "refreshtoken", "authtoken", "apitoken", "bearertoken", "authorization", "credential", "privatekey", "accesskey", "sessionid", "cookie", "base64", "imagedata"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return k == "token" || k == "data" || k == "b64"
}
func previewValue(v any, key string, depth int, budget *int, truncated *bool, strCap int) any {
	if sensitiveToolKey(key) {
		return "[redacted]"
	}
	if *budget <= 0 {
		*truncated = true
		return "…"
	}
	switch x := v.(type) {
	case string:
		clean, _ := redact.Secrets(textutil.Clean(x))
		r := []rune(clean)
		limit := min(strCap, *budget)
		if len(r) > limit {
			clean = string(r[:limit]) + "…"
			*truncated = true
		}
		*budget -= len(clean)
		return clean
	case map[string]any:
		if depth >= 3 {
			*truncated = true
			return "[nested object]"
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := map[string]any{}
		for i, k := range keys {
			if i >= 12 || *budget <= 0 {
				*truncated = true
				break
			}
			cleanKey := textutil.Clean(k)
			if utf8.RuneCountInString(cleanKey) > 80 {
				cleanKey = string([]rune(cleanKey)[:80]) + "…"
				*truncated = true
			}
			*budget -= len(cleanKey)
			out[cleanKey] = previewValue(x[k], k, depth+1, budget, truncated, strCap)
		}
		return out
	case []any:
		if depth >= 3 {
			*truncated = true
			return "[nested list]"
		}
		out := []any{}
		for i, item := range x {
			if i >= 8 || *budget <= 0 {
				*truncated = true
				break
			}
			out = append(out, previewValue(item, "", depth+1, budget, truncated, strCap))
		}
		return out
	case nil, bool, float64:
		*budget -= len(fmt.Sprint(x))
		return x
	default:
		return fmt.Sprint(x)
	}
}

// toolOutputPreview is a small, redacted live view, never the tool result sent to the model.
func toolOutputPreview(raw string) string {
	if len(raw) > 1<<20 {
		return "[Result too large to preview; consult the task transcript.]"
	}
	var v any
	if len(raw) <= 128<<10 && json.Unmarshal([]byte(raw), &v) == nil {
		budget, truncated := 4000, false
		safe := previewValue(v, "", 0, &budget, &truncated, 500)
		if b, err := json.MarshalIndent(safe, "", "  "); err == nil {
			raw = string(b)
		}
	}
	raw, _ = redact.Secrets(raw)
	return textutil.Cut(textutil.Clean(raw), 4000)
}
