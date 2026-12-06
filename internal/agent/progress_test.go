package agent

import (
	"fmt"
	"strings"
	"testing"
)

func TestRepeatedReadResultsWarnWithoutAborting(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 6; i++ {
		g.note("search", fmt.Sprintf("search:%d", i), true)
	}
	if !g.progressing() {
		t.Fatal("distinct calls should allow extension")
	}
	result := strings.Repeat("No matching listings were found. ", 3)
	for i := 0; i < 2; i++ {
		if got := g.noteReadResult("search", result); got != "" {
			t.Fatalf("warning too early: %s", got)
		}
	}
	if got := g.noteReadResult("search", result); !strings.Contains(got, "identical") {
		t.Fatalf("missing warning: %s", got)
	}
	if g.progressing() || g.abort {
		t.Fatal("repeated evidence must prevent automatic extension without aborting")
	}
	g.noteReadResult("search", strings.Repeat("A different result with new evidence. ", 3))
	if !g.progressing() {
		t.Fatal("new evidence should restore progress")
	}
	g.noteReadResult("search", result)
	g.noteReadResult("search", result)
	g.noteReadResult("search", "short")
	if got := g.noteReadResult("search", result); got != "" {
		t.Fatalf("short intervening result must reset streak: %s", got)
	}
}

func TestRepeatedFetchIgnoresAccessTimestamp(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 3; i++ {
		got := g.noteReadResult("web_fetch", fmt.Sprintf("URL: https://example.test/a\nFetched at: 2026-11-05T12:00:0%dZ\nStatus: 200\nThe same page content remains unchanged.", i))
		if i == 2 && !strings.Contains(got, "identical") {
			t.Fatalf("missing repeated evidence warning: %q", got)
		}
	}
}

// The rephrase loop: every call carries different arguments, so the identical-call counters never move —
// but the same READ tool keeps being named. Four in the recent window draws the note; a row of writes
// (state-producing, hence exempt) never does, even many more of them.
func TestReadToolStreakWarnsOnRephrasing(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 3; i++ {
		if got := g.note("memory_find", fmt.Sprintf("memory_find:query%d", i), true); got != "" {
			t.Fatalf("warning too early: %s", got)
		}
	}
	got := g.note("memory_find", "memory_find:query3", true)
	if !strings.Contains(got, "rephrasing") || !strings.Contains(got, "memory_find") {
		t.Fatalf("missing streak warning: %s", got)
	}
	if g.abort {
		t.Fatal("a streak warns, it must not abort")
	}
}

func TestWriteToolsAreExemptFromTheStreak(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 8; i++ {
		if got := g.note("file_write", fmt.Sprintf("file_write:file%d", i), false); got != "" {
			t.Fatalf("a write streak is work, not a loop: %s", got)
		}
	}
}

// Interleaved churn counts too: the model alternating a rephrased search with other reads still piles
// the same tool name into the window — the user-visible telegram loop was exactly this shape.
func TestStreakCountsAcrossOtherReads(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 3; i++ {
		g.note("memory_find", fmt.Sprintf("memory_find:q%d", i), true)
		g.note("web_search", fmt.Sprintf("web_search:q%d", i), true)
	}
	if got := g.note("memory_find", "memory_find:q3", true); !strings.Contains(got, "memory_find") {
		t.Fatalf("interleaved streak must warn on the repeated tool: %s", got)
	}
}

// The escalation: the same tool returning the same output after the gentle note already fired once stops
// being coincidence — the message names the tool and the count, and says searching again will not change it.
func TestIdenticalResultsEscalateWhenRepeated(t *testing.T) {
	g := &loopGuard{}
	result := strings.Repeat("The same memory facts come back again. ", 3)
	for i := 0; i < 3; i++ {
		g.noteReadResult("memory_find", result)
	}
	for i := 0; i < 2; i++ {
		g.noteReadResult("memory_find", strings.Repeat("Something else entirely, new evidence. ", 3))
	}
	got := g.noteReadResult("memory_find", result)
	if !strings.Contains(got, "4 times") {
		t.Fatalf("missing escalation: %s", got)
	}
}
