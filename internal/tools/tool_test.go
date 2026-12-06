package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// Enum with no values must not emit an "enum" key at all. A nil/empty slice marshals as null,
// and "enum":null is invalid JSON Schema — strict servers reject the whole request over one
// malformed tool, which once broke every chat turn (v0.10: a registration forgot the values
// and only the description carried them).
func TestEnumWithoutValuesOmitsTheKey(t *testing.T) {
	b, err := json.Marshal(Obj("", Enum("quality", "cap")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "enum") {
		t.Fatalf("an empty enum must be omitted, got: %s", string(b))
	}
}

func TestEnumWithValueListMarshaledAsArray(t *testing.T) {
	b, err := json.Marshal(Obj("", Enum("quality", "cap", "best", "audio")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"enum":["best","audio"]`) {
		t.Fatalf("enum values must marshal as a JSON array, got: %s", string(b))
	}
}
