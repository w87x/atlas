package secrets

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(testutil.DB(t).Pool)
}

// Save is an upsert by name; List never carries the value; Resolve returns the value only to the
// tool edge; Delete of a missing card is an error naming what exists.
func TestCardLifecycle(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.Save(ctx, "avito-login", "Avito account password", "hunter2-first"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, "avito-login", "Avito account password, changed", "hunter2-second"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, "nas", "DSM password", "synology-pass"); err != nil {
		t.Fatal(err)
	}
	cs, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("two cards expected, got %d", len(cs))
	}
	for _, c := range cs {
		b, _ := json.Marshal(c)
		if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "synology-pass") {
			t.Fatalf("the list must never carry a value: %s", b)
		}
	}
	if v, err := s.Resolve(ctx, "avito-login"); err != nil || v != "hunter2-second" {
		t.Fatalf("resolve must return the current value, got %q (%v)", v, err)
	}
	if _, err := s.Resolve(ctx, "missing"); err == nil {
		t.Fatal("a missing card must be an error")
	} else if !strings.Contains(err.Error(), "avito-login") || !strings.Contains(err.Error(), "nas") {
		t.Fatalf("the error must name what exists so a run can recover, got: %v", err)
	}
	if err := s.Delete(ctx, "nas"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "nas"); err == nil {
		t.Fatal("deleting twice must fail")
	}
	if cs, _ = s.List(ctx); len(cs) != 1 {
		t.Fatalf("one card must remain, got %d", len(cs))
	}
}

// An empty vault has its own honest message: the model learns there is nothing to reference,
// not that a name was mistyped.
func TestEmptyVaultError(t *testing.T) {
	s := newStore(t)
	_, err := s.Resolve(context.Background(), "whatever")
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("an empty vault must say so, got: %v", err)
	}
}

// secret_list shows names and descriptions, never values, and says how to reference a card.
func TestSecretListTool(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if err := s.Save(ctx, "avito-login", "Avito account password", "hunter2-secret-value"); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	tl, ok := reg.Get("secret_list")
	if !ok {
		t.Fatal("secret_list must be registered")
	}
	out, err := tl.Run(ctx, &tools.Env{Agent: "Atlas"}, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "avito-login") || !strings.Contains(out, "Avito account password") {
		t.Fatalf("the tool must show the name and description, got:\n%s", out)
	}
	if strings.Contains(out, "hunter2-secret-value") {
		t.Fatalf("the tool must never show a value, got:\n%s", out)
	}
	if !strings.Contains(out, "secret:<name>") {
		t.Fatalf("the tool must say how to reference a card, got:\n%s", out)
	}

	// empty vault: a plain sentence, not an error
	s2 := newStore(t)
	reg2 := tools.NewRegistry(nil)
	RegisterTools(reg2, s2)
	tl2, _ := reg2.Get("secret_list")
	out, err = tl2.Run(ctx, &tools.Env{Agent: "Atlas"}, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No secret cards") {
		t.Fatalf("an empty vault must be said plainly, got:\n%s", out)
	}
}
