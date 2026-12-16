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

// Unresolved failures: a tool that failed and was never succeeded afterwards stays on the list with
// its count and last error; a success wipes it; the list is sorted so the honesty note is deterministic.
func TestUnresolvedListsUnrecoveredFailures(t *testing.T) {
	g := &loopGuard{}
	g.failed("web_fetch", "connection reset by peer")
	g.failed("web_fetch", "TLS handshake timeout")
	g.failed("memory_find", "bank missing")
	if bad := g.unresolved(); len(bad) != 2 {
		t.Fatalf("two tools failed and neither recovered: got %d", len(bad))
	} else {
		if bad[0].name != "memory_find" || bad[1].name != "web_fetch" {
			t.Fatalf("unresolved must be sorted by name for a deterministic note: %+v", bad)
		}
		if bad[1].n != 2 || bad[1].why != "TLS handshake timeout" {
			t.Fatalf("count and last error must survive: %+v", bad[1])
		}
	}
	g.succeeded("web_fetch")
	if bad := g.unresolved(); len(bad) != 1 || bad[0].name != "memory_find" {
		t.Fatalf("a success must wipe that tool from the list: %+v", bad)
	}
}

// The unanswered-failure pass is owed exactly once per run, whatever the model does with the note.
func TestTakeHonestyFiresOnce(t *testing.T) {
	g := &loopGuard{}
	if !g.takeHonesty() {
		t.Fatal("the first ask must claim the pass")
	}
	for i := 0; i < 3; i++ {
		if g.takeHonesty() {
			t.Fatal("the pass must never fire twice in one run")
		}
	}
}

// A final answer that names a failed tool — or quotes the error it gave — has done its own
// accounting; one that stays quiet gets the pass. Case-insensitive and whitespace-collapsed, because
// the echo rides through the tool result into prose (this is exactly how subtask refusals surface).
func TestNamesAFailedTool(t *testing.T) {
	bad := []toolFail{{name: "web_fetch", n: 2, why: "connection reset by peer"}}
	if !namesAFailedTool("The web_fetch call kept timing out, so the price is unverified.", bad) {
		t.Fatal("an answer naming the tool must count as named")
	}
	if !namesAFailedTool("WEB_FETCH failed twice; everything else is done.", bad) {
		t.Fatal("matching must ignore case")
	}
	if !namesAFailedTool("Error: connection  reset\nby   PEER — do this part yourself", bad) {
		t.Fatal("an answer echoing the error text must count as named, whatever its whitespace")
	}
	if namesAFailedTool("Everything is done and verified.", bad) {
		t.Fatal("a confident silent answer must not count as named")
	}
	if pluralS(1) != "" || pluralS(2) != "s" {
		t.Fatal("pluralS: 1 time, 2 times")
	}
}
