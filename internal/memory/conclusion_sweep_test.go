package memory

import (
	"atlas/internal/testutil"
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestConclusionSweepPreservesEvidenceAndUndo(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "Alice prefers short answers"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "Alice requested a concise response"})
	f3 := store(t, s, StoreReq{Bank: "user", Text: "Alice dislikes long explanations"})
	a, err := s.insertConclusion(ctx, f1.BankID, "Alice likes concise replies", []int64{f1.ID, f2.ID}, 0.8, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.insertConclusion(ctx, f1.BankID, "Alice likes concise replies", []int64{f2.ID, f3.ID}, 0.8, nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: fmt.Sprintf(`{"pairs":[{"n":1,"verdict":"same","keep":%d}]}`, a)}
	}
	dry, err := s.SweepConclusions(ctx, true)
	if err != nil || len(dry.Items) != 1 || dry.Merged != 0 {
		t.Fatalf("dry: %+v %v", dry, err)
	}
	r, err := s.SweepConclusions(ctx, false)
	if err != nil || r.Merged != 1 {
		t.Fatalf("sweep %+v %v", r, err)
	}
	var live bool
	var sup *int64
	if err = s.db.QueryRow(ctx, `SELECT valid_to IS NULL,superseded_by FROM memory_facts WHERE id=$1`, b).Scan(&live, &sup); err != nil || live || sup == nil || *sup != a {
		t.Fatalf("retirement %v %v %v", live, sup, err)
	}
	links, err := s.Links(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range links {
		if l.ID == f3.ID && l.LinkKind == LinkEvidence {
			found = true
		}
	}
	if !found {
		t.Fatal("new evidence not copied")
	}
	ops, err := s.Ops(ctx)
	if err != nil || len(ops) == 0 || ops[0].Kind != "conclusion_sweep" {
		t.Fatalf("ops %+v %v", ops, err)
	}
	if _, err = s.Undo(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(ctx, `SELECT valid_to IS NULL FROM memory_facts WHERE id=$1`, b).Scan(&live); err != nil || !live {
		t.Fatal("undo failed", err)
	}
	links, _ = s.Links(ctx, a)
	for _, l := range links {
		if l.ID == f3.ID && l.LinkKind == LinkEvidence {
			t.Fatal("undo retained copied evidence")
		}
	}
	again, err := s.SweepConclusions(ctx, false)
	if err != nil || again.Merged != 0 {
		t.Fatalf("undone pair reconsidered: %+v %v", again, err)
	}
}

func TestConclusionSweepRefusesDependentsAndProtected(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "one trusted detail"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "another trusted detail"})
	a, _ := s.insertConclusion(ctx, f1.BankID, "the user likes tea", []int64{f1.ID, f2.ID}, 0.8, nil)
	b, _ := s.insertConclusion(ctx, f1.BankID, "the user likes tea", []int64{f1.ID, f2.ID}, 0.8, nil)
	higher, err := s.insertDerived(ctx, f1.BankID, "a broader conclusion", []int64{b}, 0.7, nil, SourceSynthesis, nil, maxConclusionConf)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.mergeConclusion(ctx, a, b)
	if err != nil || ok {
		t.Fatalf("dependent was allowed: %v %v", ok, err)
	}
	if err = s.Unlink(ctx, higher, b); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPinned(ctx, b, true); err != nil {
		t.Fatal(err)
	}
	ok, err = s.mergeConclusion(ctx, a, b)
	if err != nil || ok {
		t.Fatalf("pinned was allowed: %v %v", ok, err)
	}
}

func TestConclusionSweepRejectsUnknownVerdicts(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "some one"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "some two"})
	_, _ = s.insertConclusion(ctx, f1.BankID, "Same sentence", []int64{f1.ID, f2.ID}, .7, nil)
	_, _ = s.insertConclusion(ctx, f1.BankID, "Same sentence", []int64{f1.ID, f2.ID}, .7, nil)
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: `{"pairs":[{"n":1,"verdict":"unknown","keep":0}]}`}
	}
	r, err := s.SweepConclusions(ctx, false)
	if err != nil || r.Merged != 0 || !strings.Contains(r.String(), "0 merged") {
		t.Fatalf("%+v %v", r, err)
	}
}
