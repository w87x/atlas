package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/testutil"
)

// The person model: the working_with_user profile is rebuilt from the user's own messages — on demand (the
// person.refresh RPC forces it) and by the memory cycle (a profile less than a day old is left alone, so
// the cycle's every-few-minutes tick does not chase every message).
func TestPersonModelRefreshesAndGates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for i := 0; i < 14; i++ {
		h.e.logChat(ctx, "user", "user", fmt.Sprintf("message %d: put the conclusion first, I skim the rest", i), "web", "", 0)
	}
	profile := "The user likes reports with the conclusion first and skims the rest."
	h.fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: profile} }

	text, err := h.e.RefreshPersonModel(ctx, true)
	if err != nil || text != profile {
		t.Fatalf("forced refresh: text=%q err=%v", text, err)
	}
	blocks, err := h.e.Memory.CoreBlocks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range blocks {
		if b.Label == personBlock && b.Text == profile {
			found = true
		}
	}
	if !found {
		t.Fatal("the profile was not stored as the working_with_user core block")
	}

	// the cycle path: the block was written seconds ago, so a profile less than a day old is left alone
	if text, err := h.e.RefreshPersonModel(ctx, false); err != nil || text != "" {
		t.Fatalf("a fresh profile must not be rebuilt: text=%q err=%v", text, err)
	}

	// forced, it rebuilds regardless of age
	h.fake.Handler = func(map[string]any, int) testutil.Reply {
		return testutil.Reply{Content: "The user prefers conclusions first and short reports."}
	}
	if text, err := h.e.RefreshPersonModel(ctx, true); err != nil || !strings.HasPrefix(text, "The user prefers") {
		t.Fatalf("the forced refresh must replace the profile: text=%q err=%v", text, err)
	}
}
