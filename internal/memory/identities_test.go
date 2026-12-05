package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/testutil"
)

func identOf(t *testing.T, s *Service, id int64) int64 {
	t.Helper()
	var ident *int64
	if err := s.db.QueryRow(context.Background(), `SELECT ident FROM memory_entities WHERE id=$1`, id).Scan(&ident); err != nil {
		t.Fatal(err)
	}
	if ident == nil {
		return 0
	}
	return *ident
}

// The deterministic pass: same normalized name and kind across banks links to one canonical
// (most mentions); a case/punctuation variant inside one bank is merged outright.
func TestLinkGlobalEntitiesAcrossBanks(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	a := mustBank(t, s, "domain:LLM models")
	b := mustBank(t, s, "project:Workstation")

	ea, _, err := s.upsertEntity(ctx, a, "GLM-5.3", "product", 5)
	if err != nil {
		t.Fatal(err)
	}
	eb, _, err := s.upsertEntity(ctx, b, "GLM 5.3", "product", 2)
	if err != nil {
		t.Fatal(err)
	}
	// a same-bank variant of the same thing: normalized-equal within bank A
	_, _, err = s.upsertEntity(ctx, a, "glm_5_3", "product", 1)
	if err != nil {
		t.Fatal(err)
	}

	linked, err := s.LinkGlobalEntities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if linked < 2 { // the same-bank merge + the cross-bank link
		t.Fatalf("expected the in-bank merge and the cross-bank link, got %d", linked)
	}
	if got := identOf(t, s, eb); got != ea {
		t.Fatalf("the less-mentioned member should point at the canonical, got ident=%d want %d", got, ea)
	}
	if got := identOf(t, s, ea); got != 0 {
		t.Fatalf("the canonical stands alone (ident NULL), got %d", got)
	}
	// the same-bank variant was merged away
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM memory_entities WHERE bank_id=$1`, a).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("same-bank variants merge into one row, bank A has %d", n)
	}
	// idempotent: a second pass finds the groups already formed
	if again, _ := s.LinkGlobalEntities(ctx); again != 0 {
		t.Fatalf("a second pass must be a no-op, linked %d", again)
	}
}

// A recurring exact name joins its identity at write time, without waiting for the pass.
func TestUpsertEntityInheritsIdentity(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	a := mustBank(t, s, "domain:LLM models")
	b := mustBank(t, s, "project:Workstation")
	c := mustBank(t, s, "domain:Hardware")

	ea, _, _ := s.upsertEntity(ctx, a, "GLM-5.3", "product", 5)
	eb, _, _ := s.upsertEntity(ctx, b, "GLM-5.3", "product", 2)
	if got := identOf(t, s, eb); got != ea { // exact same name: inherited at write time already
		t.Fatalf("write-time inheritance expected ident=%d, got %d", ea, got)
	}
	if _, err := s.LinkGlobalEntities(ctx); err != nil {
		t.Fatal(err)
	}
	ec, _, _ := s.upsertEntity(ctx, c, "GLM-5.3", "product", 1)
	if got := identOf(t, s, ec); got != ea {
		t.Fatalf("a new bank's recurring name should join the group, got ident=%d want %d", got, ea)
	}
}

// EntityFacts and RelatedByIdentity reach across the identity group.
func TestIdentityAwareFactReach(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	a := mustBank(t, s, "domain:LLM models")
	b := mustBank(t, s, "project:Workstation")

	fa := store(t, s, StoreReq{Bank: "domain:LLM models", Text: "GLM-5.3 has a 200k context window"})
	fb := store(t, s, StoreReq{Bank: "project:Workstation", Text: "The user chose GLM 5.3 for the new workstation build"})
	ea, _, _ := s.upsertEntity(ctx, a, "GLM-5.3", "product", 5)
	eb, _, _ := s.upsertEntity(ctx, b, "GLM 5.3", "product", 2)
	_, _ = s.db.Exec(ctx, `INSERT INTO memory_entity_mentions(entity_id,fact_id) VALUES($1,$2)`, ea, fa.ID)
	_, _ = s.db.Exec(ctx, `INSERT INTO memory_entity_mentions(entity_id,fact_id) VALUES($1,$2)`, eb, fb.ID)
	if _, err := s.LinkGlobalEntities(ctx); err != nil {
		t.Fatal(err)
	}

	// EntityFacts: asked through either member, both banks' facts answer
	fs, err := s.EntityFacts(ctx, ea)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 2 {
		t.Fatalf("identity-aware EntityFacts should see both banks' facts, got %d", len(fs))
	}
	// RelatedByIdentity: the sibling bank's fact surfaces from the domain fact alone
	rel := s.RelatedByIdentity(ctx, []int64{fa.ID}, nil, 3)
	if len(rel) != 1 || rel[0].ID != fb.ID {
		t.Fatalf("expected the workstation fact through the identity group, got %v", rel)
	}
	// EntityLookup: an alias-level name finds the canonical and both banks
	name, kind, fs, err := s.EntityLookup(ctx, "GLM 5.3")
	if err != nil {
		t.Fatal(err)
	}
	if name != "GLM-5.3" || kind != "product" || len(fs) != 2 {
		t.Fatalf("lookup: name=%q kind=%q facts=%d", name, kind, len(fs))
	}
}

// The model pass groups different names across banks into one identity.
func TestAutoLinkIdentities(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	a := mustBank(t, s, "domain:LLM models")
	b := mustBank(t, s, "project:Workstation")

	ea, _, _ := s.upsertEntity(ctx, a, "GLM-5.3", "product", 5)
	eb, _, _ := s.upsertEntity(ctx, b, "ChatGLM 5.3", "product", 2) // different name: deterministic pass cannot see it

	if linked, _ := s.LinkGlobalEntities(ctx); linked != 0 {
		t.Fatalf("different names are not deterministically the same thing, linked %d", linked)
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		msgs, _ := req["messages"].([]any)
		body := ""
		if len(msgs) > 0 {
			if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
				body = fmt.Sprint(last["content"])
			}
		}
		if !strings.Contains(body, fmt.Sprintf("%d:", ea)) {
			return testutil.Reply{Content: `{"groups":[]}`}
		}
		return testutil.Reply{Content: fmt.Sprintf(`{"groups":[{"ids":[%d,%d]}]}`, ea, eb)}
	}
	groups, err := s.AutoLinkIdentities(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("one group expected, got %v err=%v", groups, err)
	}
	if got := identOf(t, s, eb); got != ea {
		t.Fatalf("the model-suggested member should point at the canonical, got %d want %d", got, ea)
	}
}
