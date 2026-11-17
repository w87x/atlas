package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"assistant/internal/testutil"
)

func entityReply(entities, relations string) testutil.Reply {
	return testutil.Reply{Content: fmt.Sprintf(`{"entities":[%s],"relations":[%s]}`, entities, relations)}
}

// TestExtractEntitiesBuildsGraphAndIsIdempotent covers the whole entity-extraction path: two facts about
// the same product yield an entity with two mentions, a relation between two entities becomes a typed
// edge, a relation naming an entity the model never listed is dropped rather than crashing, and running
// extraction again on the same facts does not duplicate the entity or the edge.
func TestExtractEntitiesBuildsGraphAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)

	f1 := store(t, s, StoreReq{Bank: "user", Text: "User is excited about the AMD AI 395 chip for a new build"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "The AMD AI 395 releases in Q4 2026"})
	bank, err := s.BankBySpec(ctx, "user", "", false)
	if err != nil {
		t.Fatal(err)
	}

	fake.Handler = func(map[string]any, int) testutil.Reply {
		return entityReply(
			fmt.Sprintf(`{"name":"AMD AI 395","kind":"product","facts":[%d,%d]}`, f1.ID, f2.ID)+
				`,{"name":"Q4 2026","kind":"event","facts":[`+fmt.Sprint(f2.ID)+`]}`,
			`{"a":"AMD AI 395","b":"Q4 2026","kind":"temporal","label":"releases in","facts":[`+fmt.Sprint(f2.ID)+`]}`+
				`,{"a":"AMD AI 395","b":"Ghost Entity","kind":"related","label":"bogus","facts":[]}`,
		)
	}
	res, err := s.ExtractEntities(ctx, bank.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Entities != 2 || res.Relations != 1 {
		t.Fatalf("first pass: %+v", res)
	}

	g, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 2 {
		t.Fatalf("nodes = %+v", g.Nodes)
	}
	var amdID int64
	for _, n := range g.Nodes {
		if n.Name == "AMD AI 395" {
			amdID = n.ID
			if n.Kind != "product" || n.Mentions != 2 {
				t.Fatalf("amd node = %+v, want kind=product mentions=2", n)
			}
		}
	}
	if amdID == 0 {
		t.Fatal("AMD AI 395 entity not found")
	}
	if len(g.Edges) != 1 {
		t.Fatalf("edges = %+v, want exactly 1 (the bogus relation must be dropped)", g.Edges)
	}
	if g.Edges[0].Kind != "temporal" || g.Edges[0].Label != "releases in" {
		t.Fatalf("edge = %+v", g.Edges[0])
	}

	facts, err := s.EntityFacts(ctx, amdID)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("entity facts = %+v, want 2", facts)
	}

	// re-running on the same (already-processed) facts without force should skip: nothing new since the watermark
	fake.Handler = func(map[string]any, int) testutil.Reply {
		t.Fatal("model called again with no new facts and force=false")
		return testutil.Reply{}
	}
	res2, err := s.ExtractEntities(ctx, bank.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Skipped == "" {
		t.Fatalf("expected a skip on the second pass, got %+v", res2)
	}

	// forcing a re-pass over the same facts must not duplicate the entity or the edge
	fake.Handler = func(map[string]any, int) testutil.Reply {
		return entityReply(
			fmt.Sprintf(`{"name":"AMD AI 395","kind":"product","facts":[%d,%d]}`, f1.ID, f2.ID)+
				`,{"name":"Q4 2026","kind":"event","facts":[`+fmt.Sprint(f2.ID)+`]}`,
			`{"a":"AMD AI 395","b":"Q4 2026","kind":"temporal","label":"releases in","facts":[`+fmt.Sprint(f2.ID)+`]}`,
		)
	}
	if _, err := s.ExtractEntities(ctx, bank.ID, true); err != nil {
		t.Fatal(err)
	}
	g2, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(g2.Nodes) != 2 || len(g2.Edges) != 1 {
		t.Fatalf("re-extraction duplicated nodes/edges: %+v / %+v", g2.Nodes, g2.Edges)
	}
}

// Entity extraction runs on its own once a bank has gathered enough new facts, and not before — and the
// watermark keeps it from re-running until another batch arrives.
func TestEntitiesDueWaitsForEnoughNewFacts(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	calls := 0
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		for _, m := range req["messages"].([]any) { // storing a fact also asks the model about relations: count only extraction
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "You extract entities and relations") {
				calls++
			}
		}
		return entityReply("", "")
	}
	for i := 0; i < 3; i++ {
		store(t, s, StoreReq{Bank: "user", Text: fmt.Sprintf("Distinct fact number %d about tea and coffee brewing methods", i)})
	}
	if rs, err := s.EntitiesDue(ctx, 4, 2); err != nil || len(rs) != 0 || calls != 0 {
		t.Fatalf("3 facts is below the threshold of 4: %+v err=%v calls=%d", rs, err, calls)
	}
	store(t, s, StoreReq{Bank: "user", Text: "Another unrelated fact about mountain hiking trails in Norway"})
	rs, err := s.EntitiesDue(ctx, 4, 2)
	if err != nil || len(rs) != 1 || calls != 1 {
		t.Fatalf("4 facts must trigger one pass: %+v err=%v calls=%d", rs, err, calls)
	}
	if rs, _ := s.EntitiesDue(ctx, 4, 2); len(rs) != 0 || calls != 1 {
		t.Fatalf("the watermark must stop an immediate re-run: %+v calls=%d", rs, calls)
	}
}

// A relation between the same pair of entities changes over time (not merely re-observed): the old state is
// archived with its validity window closed, the new one starts a fresh one, and history keeps both.
func TestLinkEntitiesArchivesChangedRelation(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	bank, err := s.BankBySpec(ctx, "user", "", true)
	if err != nil {
		t.Fatal(err)
	}
	user, _, err := s.upsertEntity(ctx, bank.ID, "Danil", "person", 0)
	if err != nil {
		t.Fatal(err)
	}
	acme, _, err := s.upsertEntity(ctx, bank.ID, "Acme", "organization", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkEntities(ctx, user, acme, "semantic", "works at", "auto", 0.6); err != nil {
		t.Fatal(err)
	}

	g, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Edges) != 1 || g.Edges[0].Label != "works at" || g.Edges[0].Retired {
		t.Fatalf("edges = %+v", g.Edges)
	}

	// same relation re-observed: strengthens in place, no history row, still current.
	if err := s.linkEntities(ctx, user, acme, "semantic", "works at", "auto", 0.6); err != nil {
		t.Fatal(err)
	}
	hist, err := s.EntityLinkHistory(ctx, user, acme)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 1 {
		t.Fatalf("re-observing the same relation must not fork history: %+v", hist)
	}

	// the label on the same pair changes: the old state is archived, a new window starts.
	if err := s.linkEntities(ctx, user, acme, "semantic", "used to work at", "auto", 0.6); err != nil {
		t.Fatal(err)
	}
	g2, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(g2.Edges) != 1 || g2.Edges[0].Label != "used to work at" {
		t.Fatalf("live edge should now read the new label: %+v", g2.Edges)
	}
	hist2, err := s.EntityLinkHistory(ctx, user, acme)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist2) != 2 || hist2[0].Label != "works at" || hist2[0].ValidTo == nil || hist2[1].Label != "used to work at" || hist2[1].ValidTo != nil {
		t.Fatalf("history should keep both states with the first one closed: %+v", hist2)
	}
}

// A new employer for the same person invalidates the old "works at" edge even though it is a different pair
// of entities (Danil→Acme vs Danil→Globex) — an exclusive semantic relation only holds for one counterpart
// at a time.
func TestLinkEntitiesInvalidatesExclusiveRelationAcrossPairs(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	bank, err := s.BankBySpec(ctx, "user", "", true)
	if err != nil {
		t.Fatal(err)
	}
	user, _, _ := s.upsertEntity(ctx, bank.ID, "Danil", "person", 0)
	acme, _, _ := s.upsertEntity(ctx, bank.ID, "Acme", "organization", 0)
	globex, _, _ := s.upsertEntity(ctx, bank.ID, "Globex", "organization", 0)

	if err := s.linkEntities(ctx, user, acme, "semantic", "works at", "auto", 0.6); err != nil {
		t.Fatal(err)
	}
	if err := s.linkEntities(ctx, user, globex, "semantic", "works at", "auto", 0.6); err != nil {
		t.Fatal(err)
	}

	g, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Edges) != 1 || g.Edges[0].Label != "works at" {
		t.Fatalf("only the Globex edge should still be current: %+v", g.Edges)
	}

	gh, err := s.EntityGraph(ctx, bank.ID, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.Edges) != 2 {
		t.Fatalf("with history, both the retired Acme edge and the current Globex edge must show: %+v", gh.Edges)
	}
	var sawRetired bool
	for _, e := range gh.Edges {
		if e.Retired {
			sawRetired = true
			if e.InvalidatedBy != "contradicted" {
				t.Fatalf("retired edge invalidated_by = %q, want contradicted", e.InvalidatedBy)
			}
		}
	}
	if !sawRetired {
		t.Fatalf("expected one retired edge: %+v", gh.Edges)
	}
}

// dedupeEntities folds near-duplicate names into the clearer one: mentions and links move to the survivor,
// the dropped name becomes an alias, and a proposed merge with no real similarity is refused as a guardrail
// against the model grouping two genuinely different things.
func TestDedupeEntitiesMergesNamesLinksAndMentions(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	bank, err := s.BankBySpec(ctx, "user", "", true)
	if err != nil {
		t.Fatal(err)
	}
	f := store(t, s, StoreReq{Bank: "user", Text: "User is watching Euphoria season 3"})

	keep, _, err := s.upsertEntity(ctx, bank.ID, "Euphoria", "product", 1)
	if err != nil {
		t.Fatal(err)
	}
	dup, _, err := s.upsertEntity(ctx, bank.ID, "Euphoria Season 3", "product", 2)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.upsertEntity(ctx, bank.ID, "HBO", "organization", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO memory_entity_mentions(entity_id,fact_id) VALUES($1,$2)`, dup, f.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.linkEntities(ctx, dup, other, "semantic", "airs on", "auto", 0.6); err != nil {
		t.Fatal(err)
	}

	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			if c, _ := m.(map[string]any)["content"].(string); strings.Contains(c, "clean up a knowledge graph") {
				return testutil.Reply{Content: fmt.Sprintf(`{"merges":[{"keep":%d,"drop":[%d]},{"keep":%d,"drop":[%d]}]}`, keep, dup, keep, other)}
			}
		}
		return entityReply("", "")
	}
	merged := s.dedupeEntities(ctx, bank.ID)
	if merged != 1 {
		t.Fatalf("expected exactly the real duplicate merged, got %d", merged)
	}

	g, err := s.EntityGraph(ctx, bank.ID, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	var survivor *EntityNode
	for i := range g.Nodes {
		if g.Nodes[i].ID == keep {
			survivor = &g.Nodes[i]
		}
		if g.Nodes[i].ID == dup {
			t.Fatalf("the dropped entity must be gone: %+v", g.Nodes[i])
		}
	}
	if survivor == nil || survivor.Mentions != 3 {
		t.Fatalf("survivor = %+v", survivor)
	}
	facts, err := s.EntityFacts(ctx, keep)
	if err != nil || len(facts) != 1 || facts[0].ID != f.ID {
		t.Fatalf("survivor should have absorbed the dup's evidence: %+v err=%v", facts, err)
	}
	foundEdge := false
	for _, e := range g.Edges {
		if (e.A == keep && e.B == other) || (e.A == other && e.B == keep) {
			foundEdge = true
			if e.Label != "airs on" {
				t.Fatalf("edge label = %q", e.Label)
			}
		}
	}
	if !foundEdge {
		t.Fatalf("the dup's link should have moved to the survivor: %+v", g.Edges)
	}

	var aliases []string
	if err := s.db.QueryRow(ctx, `SELECT aliases FROM memory_entities WHERE id=$1`, keep).Scan(&aliases); err != nil {
		t.Fatal(err)
	}
	if len(aliases) != 1 || aliases[0] != "Euphoria Season 3" {
		t.Fatalf("aliases = %v", aliases)
	}

	// HBO must still exist: jaccard("euphoria","hbo") is far below the guard threshold, so the proposed
	// (real but unrelated) merge into it is refused even though the model asked for it.
	var stillThere bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_entities WHERE id=$1)`, other).Scan(&stillThere); err != nil {
		t.Fatal(err)
	}
	if !stillThere {
		t.Fatal("an unrelated entity must not be merged away by the guardrail")
	}
}
