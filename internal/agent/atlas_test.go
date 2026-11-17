package agent

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"atlas/internal/settings"
)

func TestSoulUsesPersonalityNameAndVoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Name: "Jeeves", Voice: "dry butler wit"}); err != nil {
		t.Fatal(err)
	}
	// the legacy freeform "voice" field folds into the soul unchanged when Extra is empty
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

func TestSoulTraitDirectives(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{
		Traits: settings.PersonalityTraits{Detail: "brief", Humor: "never", Formality: "casual", Initiative: "proactive"},
	}); err != nil {
		t.Fatal(err)
	}
	s := h.e.soul(ctx)
	for _, want := range []string{
		"How you respond:\n- Get to the point",
		"No jokes or banter",
		"Talk like a casual colleague",
		"Point out what you notice",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("soul missing %q:\n%s", want, s)
		}
	}
	// non-default on one axis only: exactly one directive, no freeform section
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{
		Traits: settings.PersonalityTraits{Detail: "thorough"},
	}); err != nil {
		t.Fatal(err)
	}
	s = h.e.soul(ctx)
	if !strings.Contains(s, "Go deep: give the complete answer") || strings.Contains(s, "How you speak:") {
		t.Fatalf("soul: %q", s)
	}
	// explicit defaults and unknown values render nothing: the soul stays the built-in one
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{
		Traits: settings.PersonalityTraits{Detail: "balanced", Humor: "balanced", Formality: "neutral", Initiative: "balanced"},
	}); err != nil {
		t.Fatal(err)
	}
	if s := h.e.soul(ctx); strings.Contains(s, "How you respond") {
		t.Fatalf("balanced soul should render no directives: %q", s)
	}
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{
		Traits: settings.PersonalityTraits{Detail: "loquacious"},
	}); err != nil {
		t.Fatal(err)
	}
	if s := h.e.soul(ctx); strings.Contains(s, "How you respond") {
		t.Fatalf("unknown trait value should render no directives: %q", s)
	}
}

func TestSoulExtraClampedAndWinsOverLegacyVoice(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	long := strings.Repeat("ø", 300) // 2-byte runes: 300 runes = 600 bytes, cut must not split one
	if err := h.st.Set(ctx, settings.KeyPersonality, settings.Personality{Extra: long, Voice: "legacy"}); err != nil {
		t.Fatal(err)
	}
	s := h.e.soul(ctx)
	if strings.Contains(s, "legacy") {
		t.Fatalf("Extra should win over the legacy voice field: %q", s)
	}
	i := strings.Index(s, "How you speak: ")
	if i < 0 {
		t.Fatalf("soul: %q", s)
	}
	got := s[i+len("How you speak: "):]
	if n := len(got); n > 256 {
		t.Fatalf("clamped note is %d bytes, want ≤256", n)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("clamped note splits a rune: %q", got)
	}
}
