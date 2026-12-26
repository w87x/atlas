package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/tools"
)

func TestToolPreviewPreservesFieldsAndRedactsSecrets(t *testing.T) {
	raw := `{"query":"What is Atlas?","limit":5,"enabled":true,"config":{"api_key":"tiny","password":"pw","safe":"ok"},"token":"short","body":"Bearer abcdefghijklmnopqrstuvwxyz012345"}`
	view, truncated := toolPreview("web_search", raw)
	if truncated || view["query"] != "What is Atlas?" || view["limit"] != float64(5) || view["enabled"] != true {
		t.Fatalf("preview: %#v truncated=%v", view, truncated)
	}
	b, _ := json.Marshal(view)
	for _, secret := range []string{"tiny", "pw", "short", "abcdefghijklmnopqrstuvwxyz012345"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("preview leaked %q: %s", secret, b)
		}
	}
	if !strings.Contains(string(b), "[redacted]") {
		t.Fatalf("missing redaction: %s", b)
	}
}
func TestToolPreviewBoundsAndInvalid(t *testing.T) {
	raw := `{"long":"` + strings.Repeat("x", 2000) + `","many":[1,2,3,4,5,6,7,8,9]}`
	v, short := toolPreview("web_search", raw)
	if !short || len([]rune(v["long"].(string))) > 501 || len(v["many"].([]any)) != 8 {
		t.Fatalf("unbounded view: %#v", v)
	}
	if v, _ := toolPreview("web_search", `{"bad":`); v != nil {
		t.Fatal("invalid JSON must not be presented as a structured preview")
	}
	v, short = toolPreview("web_search", strings.Repeat("x", 128<<10+1))
	if !short || v["details"] == nil {
		t.Fatal("oversized input not bounded")
	}
}

func TestToolEventsCarryStructuredRepairedPreview(t *testing.T) {
	s := newSalvageTool(t, "read_tool", tools.RiskRead, salvageParams)
	_, events := execSalvage(t, s, `{'path':'/example','limit':3,}`)
	if len(events) != 2 {
		t.Fatalf("events: %+v", events)
	}
	start, end := events[0], events[1]
	view, ok := start["args_view"].(map[string]any)
	if !ok || view["path"] != "/example" || view["limit"] != float64(3) || start["repaired"] != true {
		t.Fatalf("preview: %+v", start)
	}
	if start["call_id"] == nil || start["call_id"] != end["call_id"] {
		t.Fatalf("call ids: %+v %+v", start, end)
	}
}

func TestToolOutputPreviewRedactsAndBounds(t *testing.T) {
	got := toolOutputPreview(`{"password":"short", "name":"hello"}`)
	if strings.Contains(got, "short") || !strings.Contains(got, "[removed:") || !strings.Contains(got, "hello") {
		t.Fatal(got)
	}
	if got := toolOutputPreview(`[{"password":"abc"}]`); strings.Contains(got, "abc") {
		t.Fatal(got)
	}
	if got := toolOutputPreview(strings.Repeat("x", 5000)); len([]rune(got)) > 4001 {
		t.Fatalf("preview too long: %d", len([]rune(got)))
	}
}

// core_script is the one tool whose argument IS the content the user reads: its code keeps a much
// larger preview (the card shows the whole program while it runs), while every other argument
// stays at the glance-sized cap.
func TestCoreScriptCodeGetsALargePreview(t *testing.T) {
	code := "const rows = [];\n" + strings.Repeat("for (let i = 0; i < 10; i++) rows.push(tools.call('file_read', {path: 'f' + i}));\n", 60)
	raw := `{"code":` + mustJSON(t, code) + `}`
	v, short := toolPreview("core_script", raw)
	if short {
		t.Fatal("a program well under the core_script budget must not be truncated")
	}
	if got, _ := v["code"].(string); got != code {
		t.Fatalf("the code must survive whole: %d of %d chars", len(got), len(code))
	}
	// the same size under any other tool stays at the glance cap
	v, short = toolPreview("file_write", raw)
	if !short {
		t.Fatal("a huge argument of any other tool must be truncated")
	}
	if got, _ := v["code"].(string); len([]rune(got)) > 501 {
		t.Fatalf("other tools keep the small cap: %d", len([]rune(got)))
	}
	// and even core_script is bounded: beyond its own budget the preview says so
	huge := `{"code":` + mustJSON(t, strings.Repeat("x", 40000)) + `}`
	v, short = toolPreview("core_script", huge)
	if !short || len([]rune(v["code"].(string))) > 20001 {
		t.Fatalf("core_script must be bounded too: truncated=%v len=%d", short, len([]rune(v["code"].(string))))
	}
}

func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
