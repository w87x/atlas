package agent

import (
	"context"
	"strings"
	"testing"

	"assistant/internal/settings"
)

func TestSoulUsesPersonalityNameAndVoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Jeeves", Voice: "dry butler wit"}); err != nil {
		t.Fatal(err)
	}
	if s := h.e.soul(ctx); !strings.Contains(s, "You are Jeeves,") || !strings.Contains(s, "How you speak: dry butler wit") {
		t.Fatalf("soul: %q", s)
	}
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{}); err != nil {
		t.Fatal(err)
	}
	if s := h.e.soul(ctx); !strings.Contains(s, "You are Atlas,") || strings.Contains(s, "How you speak:") {
		t.Fatalf("default soul: %q", s)
	}
}
