package browser

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/secrets"
	"atlas/internal/testutil"
)

// resolveSecret is the card edge: a plain text passes through untouched; a secret:<name>
// reference becomes the card value only inside the tool; a missing card is an error that names
// what exists, so a run can tell the user which card to create instead of asking for the
// credential itself.
func TestResolveSecret(t *testing.T) {
	store := secrets.New(testutil.DB(t).Pool)
	ctx := context.Background()
	if err := store.Save(ctx, "avito-login", "Avito account password", "hunter2-real-value"); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ResolveSecret: store.Resolve}

	if v, err := m.resolveSecret(ctx, "just some text"); err != nil || v != "just some text" {
		t.Fatalf("plain text must pass through, got %q (%v)", v, err)
	}
	if v, err := m.resolveSecret(ctx, "secret:avito-login"); err != nil || v != "hunter2-real-value" {
		t.Fatalf("a card reference must resolve to the value, got %q (%v)", v, err)
	}
	if _, err := m.resolveSecret(ctx, "secret:"); err == nil || !strings.Contains(err.Error(), "card name") {
		t.Fatalf("an empty reference must be refused with a hint, got: %v", err)
	}
	if _, err := m.resolveSecret(ctx, "secret:nope"); err == nil || !strings.Contains(err.Error(), "avito-login") {
		t.Fatalf("a missing card must name what exists, got: %v", err)
	}
	m2 := &Manager{} // no vault wired
	if _, err := m2.resolveSecret(ctx, "secret:avito-login"); err == nil || !strings.Contains(err.Error(), "no secret vault") {
		t.Fatalf("without a vault the syntax must be refused, got: %v", err)
	}
}

// scrub wipes every value a card ever put into a page out of the views the model gets: a typed
// password lives on in the DOM (input .value returns the real text) and would ride back in the
// next snapshot, the tab list (a login URL can carry it) or a browser_js result.
func TestScrubWipesTypedSecrets(t *testing.T) {
	store := secrets.New(testutil.DB(t).Pool)
	ctx := context.Background()
	if err := store.Save(ctx, "avito-login", "", "hunter2-real-value"); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ResolveSecret: store.Resolve}

	if out := m.scrub("nothing to see here"); out != "nothing to see here" {
		t.Fatalf("scrub must leave clean text alone, got %q", out)
	}
	if _, err := m.resolveSecret(ctx, "secret:avito-login"); err != nil {
		t.Fatal(err)
	}
	out := m.scrub("[7] input(0) \"hunter2-real-value\"\nURL: https://example.com/login?pw=hunter2-real-value")
	if strings.Contains(out, "hunter2-real-value") {
		t.Fatalf("the typed value must not survive a snapshot, got:\n%s", out)
	}
	if !strings.Contains(out, "[secret]") {
		t.Fatalf("the value must be marked as a secret, got:\n%s", out)
	}
	if !strings.Contains(out, "URL: https://example.com/login?pw=[secret]") {
		t.Fatalf("a URL leaking the value must be scrubbed too, got:\n%s", out)
	}

	// a value this short would shred ordinary text (it is a substring of common words): skipped
	m.secretMu.Lock()
	m.secretsSeen = append(m.secretsSeen, "a")
	m.secretMu.Unlock()
	if out := m.scrub("a plain sentence"); strings.Contains(out, "[secret]") {
		t.Fatalf("a one-rune secret must not shred plain text, got %q", out)
	}
}
