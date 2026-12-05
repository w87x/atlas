package llm

import "testing"

// The output-size estimator drives effort tuning: a reduced ceiling is tightened towards what
// the model actually writes, never below a floor, and never touches an unset (full) cap.
func TestOutCeilingTightensTowardsObservedOutput(t *testing.T) {
	r := &Router{outEwma: map[string]float64{}}
	if c := r.outCeiling("m", 0); c != 0 {
		t.Fatalf("no ceiling set must stay unset, got %d", c)
	}
	if c := r.outCeiling("m", 8000); c != 8000 {
		t.Fatalf("no observation yet must not tighten, got %d", c)
	}

	// a model that writes ~400 tokens: 3× headroom, and never below the floor
	r.noteOut("m", 400)
	r.noteOut("m", 400)
	if c := r.outCeiling("m", 8000); c != 1200 {
		t.Fatalf("expected 3× observed (1200), got %d", c)
	}
	if c := r.outCeiling("m", 1024); c != 1024 {
		t.Fatalf("a lower explicit ceiling must win, got %d", c)
	}

	// a terse model still keeps the floor — a sub-floor ceiling would cut even short replies
	r.noteOut("tiny", 50)
	if c := r.outCeiling("tiny", 8000); c != minOutCeiling {
		t.Fatalf("expected the floor (%d), got %d", minOutCeiling, c)
	}

	// a model that writes essays is not tightened below its habit
	r.noteOut("essay", 6000)
	if c := r.outCeiling("essay", 8000); c != 8000 {
		t.Fatalf("3× of a large habit exceeds the cap: keep the cap, got %d", c)
	}
}

func TestNoteOutSeedsAndSmooths(t *testing.T) {
	r := &Router{outEwma: map[string]float64{}}
	r.noteOut("m", 0) // nothing observable
	if r.outEwma["m"] != 0 {
		t.Fatal("a zero completion must not seed the estimator")
	}
	r.noteOut("m", 1000)
	if r.outEwma["m"] != 1000 {
		t.Fatalf("first observation seeds directly, got %v", r.outEwma["m"])
	}
	r.noteOut("m", 3000)
	if got := r.outEwma["m"]; got != 1600 { // 0.7·1000 + 0.3·3000
		t.Fatalf("expected smoothing to 1600, got %v", got)
	}
}
