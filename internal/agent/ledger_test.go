package agent

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// The seeded block: the plan as numbered lines ending in "→", under an instruction that says
// what the ledger is for and when to remove it.
func TestLedgerBlock(t *testing.T) {
	b := ledgerBlock("compare prices", []string{"list the sites", "fetch each price", "compare"})
	for _, want := range []string{"# Task plan: compare prices", "1. list the sites →", "2. fetch each price →", "3. compare →", "outlives compaction", "Remove the whole block"} {
		if !strings.Contains(b, want) {
			t.Fatalf("block must contain %q, got:\n%s", want, b)
		}
	}
}

// Seeding: a thin plan seeds nothing; a real plan lands on the scratchpad; older notes survive;
// a previous unfinished block is replaced instead of piling up.
func TestSeedLedger(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	// thin plan: no seed
	e := h.e
	e.seedLedger(ctx, sess, "only one step", []string{"do it"})
	if pad := e.Sessions.Scratch(ctx, sess.ID); pad != "" {
		t.Fatalf("a one-step plan must seed nothing, got:\n%s", pad)
	}

	// real plan: the block lands
	steps := []string{"step A", "step B", "step C"}
	e.seedLedger(ctx, sess, "the job", steps)
	pad := e.Sessions.Scratch(ctx, sess.ID)
	if !strings.Contains(pad, "# Task plan: the job") || !strings.Contains(pad, "1. step A →") {
		t.Fatalf("the plan must be seeded, got:\n%s", pad)
	}

	// older notes survive a later seed, and the stale block is replaced, not stacked
	e.Sessions.SetScratch(ctx, sess.ID, "a note worth keeping about the user\n\n"+pad)
	e.seedLedger(ctx, sess, "the next job", steps)
	pad = e.Sessions.Scratch(ctx, sess.ID)
	if strings.Count(pad, "# Task plan:") != 1 {
		t.Fatalf("a new task must replace the old block, not add a second, got:\n%s", pad)
	}
	if !strings.Contains(pad, "a note worth keeping") {
		t.Fatalf("unrelated scratchpad notes must survive, got:\n%s", pad)
	}
	if !strings.Contains(pad, "# Task plan: the next job") {
		t.Fatalf("the new block must be the seeded one, got:\n%s", pad)
	}
}

// The interactive path: a plan on the spec seeds the ledger, and the model SEES it — the scratchpad
// rides in the system prompt every turn, which is the whole point (the ledger outlives compaction).
func TestInteractiveRunSeedsAndShowsLedger(t *testing.T) {
	h := newHarness(t)
	h.fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: "all done"}
	}
	ctx := context.Background()
	sess, err := h.e.Sessions.Create(ctx, AtlasName, "task", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName, Input: "check three sites and compare", SessionID: &sess.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.e.Run(ctx, RunSpec{Profile: h.e.profile(ctx), Session: sess, Task: &task, Input: "check three sites and compare",
		Provenance: "user", Plan: Plan{Kind: "task", Title: "site compare", Steps: []string{"list the sites", "fetch each price", "compare them"}}})
	if err != nil {
		t.Fatal(err)
	}
	pad := h.e.Sessions.Scratch(ctx, sess.ID)
	if !strings.Contains(pad, "# Task plan: site compare") || !strings.Contains(pad, "2. fetch each price →") {
		t.Fatalf("the run must seed the ledger, got:\n%s", pad)
	}
	saw := false
	for _, req := range h.fake.Recorded() {
		for _, m := range req.Messages {
			if strings.Contains(m.Content, "## Your scratchpad") && strings.Contains(m.Content, "# Task plan: site compare") {
				saw = true
			}
		}
	}
	if !saw {
		t.Fatal("no model turn ever saw the ledger in its system prompt")
	}
}

// The gated path: what the user approved is what gets a ledger — the endorsed steps are the ones
// whose results deserve to outlive compaction.
func TestGatedRunSeedsTheApprovedLedger(t *testing.T) {
	h := newHarness(t)
	gateFake(h, planAnswer, "all compared, report below")
	answerGate(h, "Run it (Recommended)")
	out, sess := runCronTask(t, h, "check prices for X on 3 sites and compare")
	if out.Status != tasks.Done {
		t.Fatalf("the task must run to completion, got %+v", out)
	}
	pad := h.e.Sessions.Scratch(context.Background(), sess.ID)
	if !strings.Contains(pad, "# Task plan:") || !strings.Contains(pad, "1. list the three sites") {
		t.Fatalf("the approved plan must seed the ledger, got:\n%s", pad)
	}
}
