package memory

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// The honesty contract of memory_find: a result set whose best hit is a weak match must SAY so, and every
// marginal fact must carry the label — otherwise a fact that merely cleared the relevance bar reads like
// a confident answer, and the model keeps rephrasing the search at memory instead of accepting the gap
// (the telegram loop: "get user location" kept surfacing an unrelated gaming-console fact).
func TestMemoryFindLabelsWeakMatches(t *testing.T) {
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(ctx context.Context, agent string) []string { return []string{"user"} })
	tl, ok := reg.Get("memory_find")
	if !ok {
		t.Fatal("memory_find not registered")
	}
	// two facts, one a real answer and one sharing a single word: the weak one must clear the
	// relevance bar (so it is returned) yet stay under the weakMatch line (so it is labeled) —
	// a lone fact cannot test this, see the lexNorm blind spot noted in the render
	store(t, s, StoreReq{Bank: "user", Text: "The user breeds german shepherds on a farm in Kansas"})
	store(t, s, StoreReq{Bank: "user", Text: "Kansas city barbecue ribs are famous nationwide"})
	env := &tools.Env{Agent: "Atlas"}
	out, err := tl.Run(context.Background(), env, []byte(`{"query":"german shepherd breeders in kansas"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[weak match]") {
		t.Fatalf("marginal facts must carry the weak label, got:\n%s", out)
	}
}

func TestMemoryFindConfidentMatchesStayUnlabeled(t *testing.T) {
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(ctx context.Context, agent string) []string { return []string{"user"} })
	tl, _ := reg.Get("memory_find")
	store(t, s, StoreReq{Bank: "user", Text: "The user lives in Kansas City and works from home"})
	out, err := tl.Run(context.Background(), &tools.Env{Agent: "Atlas"}, []byte(`{"query":"where does the user live"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "No confident match") || strings.Contains(out, "[weak match]") {
		t.Fatalf("a real match must not be framed as weak, got:\n%s", out)
	}
}

// The gate that tames the usage-rank boost: at the relevance bar it cuts the boost to 0.6, a match a
// third above the bar keeps it whole — popularity can no longer carry a marginal hit past a real one.
func TestRelevanceGate(t *testing.T) {
	if g := relevanceGate(0.28, 0.28); g > 0.61 || g < 0.59 {
		t.Fatalf("at the bar the gate must be 0.6, got %f", g)
	}
	if g := relevanceGate(0.58, 0.28); g < 0.999 {
		t.Fatalf("a third above the bar must keep the full boost, got %f", g)
	}
	if g := relevanceGate(0.10, 0.28); g != 0.6 {
		t.Fatalf("below the bar the gate must floor at 0.6, got %f", g)
	}
}

// Find must expose the raw relevance of each hit (Rel) alongside the fused Score — the label above reads
// it, and callers need to tell a real match from a popular fact that merely cleared the bar.
func TestFindExposesRawRelevance(t *testing.T) {
	s, _ := newSvc(t)
	store(t, s, StoreReq{Bank: "user", Text: "The user lives in Kansas City"})
	store(t, s, StoreReq{Bank: "user", Text: "The user lives abroad and travels light"})
	res, err := s.Find(context.Background(), FindReq{Query: "where does the user live", Banks: []string{"user"}, K: 10, NoLinks: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 {
		t.Fatal("expected results")
	}
	for _, f := range res {
		if f.Rel <= 0 || f.Rel > 1 {
			t.Fatalf("fact #%d carries no sane raw relevance: %f", f.ID, f.Rel)
		}
	}
	// the specific-match fact must out-relevance the vague one sharing only its subject words: both
	// match the query, but Kansas City answers it and "travels light" does not.
	var kansas, abroad Fact
	for _, f := range res {
		switch {
		case strings.Contains(f.Text, "Kansas"):
			kansas = f
		case strings.Contains(f.Text, "abroad"):
			abroad = f
		}
	}
	if kansas.ID == 0 || abroad.ID == 0 {
		t.Fatalf("expected both facts in results, got %d", len(res))
	}
	if kansas.Rel <= abroad.Rel {
		t.Fatalf("the specific match must carry higher raw relevance: %f vs %f", kansas.Rel, abroad.Rel)
	}
}

// Silence check: a query with no results at all stays the plain "no matching facts" line.
func TestMemoryFindNoResults(t *testing.T) {
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(ctx context.Context, agent string) []string { return []string{"user"} })
	tl, _ := reg.Get("memory_find")
	out, err := tl.Run(context.Background(), &tools.Env{Agent: "Atlas"}, []byte(`{"query":"anything at all"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No matching facts") {
		t.Fatalf("empty banks must stay the plain empty answer, got:\n%s", out)
	}
}
