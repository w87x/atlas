package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every registered tool must ship a valid parameter schema — no JSON null anywhere in it. A
// null slips in when a schema builder passes an empty slice where an array belongs ("enum":null
// broke every chat turn in v0.10: strict servers reject the whole request over one malformed
// tool). This sweep is the net: whatever a future registration breaks, it fails here first.
func TestEveryToolSchemaIsValidJSON(t *testing.T) {
	reg, _, _, _ := setup(t)
	bad := 0
	for _, tl := range reg.All() {
		b, err := json.Marshal(tl.Spec())
		if err != nil {
			t.Errorf("tool %s: schema does not marshal: %v", tl.Name, err)
			bad++
			continue
		}
		if strings.Contains(string(b), ":null") {
			t.Errorf("tool %s: schema carries a JSON null (an empty slice where an array belongs):\n%s", tl.Name, string(b))
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("%d tool schemas are invalid", bad)
	}
}
