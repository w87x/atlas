package tasks

import (
	"context"
	"testing"

	"atlas/internal/testutil"
)

// Taint crosses the task boundary in both directions (a tracker event firing a cron, a tainted
// parent forking a subtask down, a parent reading a tainted child's result up) — so the row must
// carry it faithfully through creation and finish.
func TestTaskTaintRoundTrip(t *testing.T) {
	s := NewStore(testutil.DB(t).Pool)
	ctx := context.Background()
	in, err := s.Create(ctx, Task{FromKind: "cron", FromName: "dub hunt", ToAgent: "Atlas", Title: "t", Input: "i", Tainted: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !in.Tainted {
		t.Fatal("a task created tainted must say so")
	}
	got, err := s.Get(ctx, in.ID)
	if err != nil || !got.Tainted {
		t.Fatalf("the taint must persist through the store: %v %+v", err, got)
	}
	if err := s.Finish(ctx, in.ID, Done, "r", "", "", true); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.Wait(ctx, in.ID); !out.Tainted {
		t.Fatal("a finished tainted task must hand the taint to whoever waits on it (a parent subtask)")
	}
	// and a clean task finishes clean
	clean, err := s.Create(ctx, Task{FromKind: "user", FromName: "user", ToAgent: "Atlas", Title: "c", Input: "i"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, clean.ID, Done, "r", "", "", false); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.Get(ctx, clean.ID); out.Tainted {
		t.Fatal("a clean task must not gain a taint by finishing")
	}
}

// The task_meta row: the done-condition the runner checks the final answer against, the verdict
// it earns, and the rating the personality model reads back. One row per task, upserted — a
// changed condition starts unchecked so yesterday's verdict never judges it.
func TestTaskMetaDoneConditionAndRating(t *testing.T) {
	s := NewStore(testutil.DB(t).Pool)
	ctx := context.Background()
	tk, err := s.Create(ctx, Task{FromKind: "user", FromName: "user", ToAgent: "Atlas", Title: "t", Input: "i"}, false)
	if err != nil {
		t.Fatal(err)
	}

	if m, err := s.Meta(ctx, tk.ID); err != nil || m != nil {
		t.Fatalf("a fresh task has no meta row: %+v (%v)", m, err)
	}
	if crit, has, err := s.DoneCondition(ctx, tk.ID); err != nil || has || crit != "" {
		t.Fatalf("a fresh task carries no condition: %q %v (%v)", crit, has, err)
	}

	if err := s.SetDoneCondition(ctx, tk.ID, "  the tests pass  "); err != nil {
		t.Fatal(err)
	}
	if crit, has, err := s.DoneCondition(ctx, tk.ID); err != nil || !has || crit != "the tests pass" {
		t.Fatalf("the condition must round-trip trimmed: %q %v (%v)", crit, has, err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.Criteria != "the tests pass" || m.CriteriaMet != nil {
		t.Fatalf("a fresh condition starts unchecked: %+v", m)
	}

	// the verdict: unmet with a gap, then met — and a changed condition resets the verdict
	if err := s.NoteDoneCondition(ctx, tk.ID, false, "no test run appears"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.CriteriaMet == nil || *m.CriteriaMet || m.CriteriaGap != "no test run appears" {
		t.Fatalf("the unmet verdict must badge with the gap: %+v", m)
	}
	if err := s.NoteDoneCondition(ctx, tk.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.CriteriaMet == nil || !*m.CriteriaMet {
		t.Fatalf("the met verdict must badge: %+v", m)
	}
	if err := s.SetDoneCondition(ctx, tk.ID, "the PR is up"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.Criteria != "the PR is up" || m.CriteriaMet != nil || m.CriteriaGap != "" {
		t.Fatalf("a changed condition must start unchecked again: %+v", m)
	}
	if err := s.SetDoneCondition(ctx, tk.ID, ""); err != nil {
		t.Fatal(err)
	}
	if crit, has, err := s.DoneCondition(ctx, tk.ID); err != nil || has || crit != "" {
		t.Fatalf("empty text must clear the condition: %q %v (%v)", crit, has, err)
	}

	// the rating: set, read back through Meta, cleared
	if err := s.Rate(ctx, tk.ID, 1, "good"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.Rating != 1 || m.RatingNote != "good" || m.RatedAt == nil {
		t.Fatalf("the rating must round-trip with its stamp: %+v", m)
	}
	if err := s.Rate(ctx, tk.ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.Meta(ctx, tk.ID); m == nil || m.Rating != 0 {
		t.Fatalf("a zero rating must clear: %+v", m)
	}
}
