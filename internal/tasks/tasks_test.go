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
