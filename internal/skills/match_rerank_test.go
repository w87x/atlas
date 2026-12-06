package skills

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The rerank stage of Match: the recall order (BM25 + shared words, no embedding model in tests)
// is the baseline; a configured reranker reorders the shortlist, a failing one keeps it, and the
// tool in front of the store rides along on the same path.

func saveSkill(t *testing.T, s *Store, name, description string) {
	t.Helper()
	body := "---\nname: " + name + "\ndescription: " + description + "\n---\n1. do the thing"
	if _, err := s.Save(context.Background(), Skill{Name: name, Description: description, Body: body, Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

func TestMatchRerankReordersAndSurvivesFailure(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	// three skills, each sharing all three query words so every one clears the no-embedding bar
	// (shared >= 3) — the recall stage cannot be blamed for what the rerank stage does with them
	saveSkill(t, s, "meeting-notes-fast", "write meeting notes quickly and loosely")
	saveSkill(t, s, "meeting-notes-deep", "write meeting notes after long reflection")
	saveSkill(t, s, "meeting-notes-plain", "write meeting notes plainly")

	recall := s.Match(ctx, "write meeting notes", 3, nil)
	if len(recall) != 3 {
		t.Fatalf("the recall stage must find all three skills, got %d", len(recall))
	}
	recallOrder := []string{recall[0].Name, recall[1].Name, recall[2].Name}

	var seenQuery string
	var seenDocs []string
	s.Rerank = func(ctx context.Context, query string, docs []string, topN int) ([]int, error) {
		seenQuery = query
		seenDocs = docs
		return []int{2, 1, 0}, nil // full reversal: the loudest possible reordering
	}
	out := s.Match(ctx, "write meeting notes", 3, nil)
	if len(out) != 3 {
		t.Fatalf("rerank must not lose skills, got %d", len(out))
	}
	for i := 0; i < 3; i++ {
		if out[i].Name != recallOrder[2-i] {
			t.Fatalf("rerank order must be the reversal of recall: want %v got %v", recallOrder, []string{out[0].Name, out[1].Name, out[2].Name})
		}
	}
	if seenQuery != "write meeting notes" {
		t.Fatalf("the reranker must see the raw query, got %q", seenQuery)
	}
	if len(seenDocs) != 3 {
		t.Fatalf("the reranker must see one doc per skill, got %d", len(seenDocs))
	}
	for i, doc := range seenDocs {
		// each doc is name + description + body: the cross-encoder needs everything it can get
		if !strings.Contains(doc, "meeting-notes-") || !strings.Contains(doc, "write meeting notes") || !strings.Contains(doc, "do the thing") {
			t.Fatalf("doc %d must carry name, description and body, got %q", i, doc)
		}
	}

	// a reranker that errors keeps the recall order — precision stage down must not break recall
	s.Rerank = func(ctx context.Context, query string, docs []string, topN int) ([]int, error) {
		return nil, context.DeadlineExceeded
	}
	out = s.Match(ctx, "write meeting notes", 3, nil)
	for i := 0; i < 3; i++ {
		if out[i].Name != recallOrder[i] {
			t.Fatalf("a failed rerank must keep recall order: want %v got %v", recallOrder, []string{out[0].Name, out[1].Name, out[2].Name})
		}
	}
}

func TestMatchRerankOvercollectsThenTruncates(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	saveSkill(t, s, "meeting-notes-fast", "write meeting notes quickly and loosely")
	saveSkill(t, s, "meeting-notes-deep", "write meeting notes after long reflection")
	saveSkill(t, s, "meeting-notes-plain", "write meeting notes plainly")

	// limit 2 with a reranker: the recall pool must over-collect (all 3, not 2) so the cross-encoder
	// sees the candidate the lexical stage would have cut, then the answer truncates to the limit
	var seen int
	s.Rerank = func(ctx context.Context, query string, docs []string, topN int) ([]int, error) {
		seen = len(docs)
		return []int{2, 1, 0}, nil
	}
	out := s.Match(ctx, "write meeting notes", 2, nil)
	if seen != 3 {
		t.Fatalf("the reranker must see the over-collected pool, got %d docs", seen)
	}
	if len(out) != 2 {
		t.Fatalf("the answer must truncate to the limit, got %d", len(out))
	}
}

func TestSkillSearchToolRidesTheSameMatcher(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, s)
	saveSkill(t, s, "meeting-notes-fast", "write meeting notes quickly and loosely")
	saveSkill(t, s, "meeting-notes-deep", "write meeting notes after long reflection")

	out, err := runTool(t, reg, "skill_search", "Atlas", map[string]any{"query": "write meeting notes"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "meeting-notes-fast") || !strings.Contains(out, "meeting-notes-deep") {
		t.Fatalf("skill_search must surface matching skills, got:\n%s", out)
	}
}
