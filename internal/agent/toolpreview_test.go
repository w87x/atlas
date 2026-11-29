package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/tools"
)

func TestToolPreviewPreservesFieldsAndRedactsSecrets(t *testing.T) {
	raw := `{"query":"What is Atlas?","limit":5,"enabled":true,"config":{"api_key":"tiny","password":"pw","safe":"ok"},"token":"short","body":"Bearer abcdefghijklmnopqrstuvwxyz012345"}`
	view, truncated := toolPreview(raw)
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
	v, short := toolPreview(raw)
	if !short || len([]rune(v["long"].(string))) > 501 || len(v["many"].([]any)) != 8 {
		t.Fatalf("unbounded view: %#v", v)
	}
	if v, _ := toolPreview(`{"bad":`); v != nil {
		t.Fatal("invalid JSON must not be presented as a structured preview")
	}
	v, short = toolPreview(strings.Repeat("x", 128<<10+1))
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
