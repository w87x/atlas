package agent

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"assistant/internal/llm"
)

// loopGuard implements loop detection on top of the hard iteration budget. The warn/abort thresholds come
// from settings.Guardrails (zero value here means "use the settings.DefaultGuardrails() numbers" — see
// the constructor site in Run — so a loopGuard{} literal used directly in a test behaves exactly as it did
// before these became configurable).
type loopGuard struct {
	mu          sync.Mutex // concurrent-safe tool calls note themselves in parallel
	recent      []string
	results     []string // recent read results; equal output can reveal unproductive query variations
	abort       bool
	textRepeats int // how many times noteText has caught the model stuck repeating its own output
	toolWarnAt  int // identical tool call: warn once it's been made this many times (default 3)
	toolAbortAt int // …and hard-abort at this many (default 5)
	textAbortAt int // stuck-repeating text: hard-abort after this many occurrences (default 2)
	failWarnAt  int // a tool failed this many times since its last success: tell the model to stop retrying (default 3)
	failBlockAt int // …and refuse it for the rest of the run at this many (default 6)
	fails       map[string]int
}

// progressing reports whether the run looks productive right now: it has made several calls, every one of the
// recent ones is new (nothing repeated, no A-B-A-B or longer cycle), no tool is failing over and over, and the model
// has not been caught repeating itself. A run that reaches its budget in this state is extended instead of cut off.
func (g *loopGuard) progressing() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.abort || g.textRepeats > 0 || len(g.recent) < 6 {
		return false
	}
	warn := g.failWarnAt
	if warn <= 0 {
		warn = 3
	}
	for _, n := range g.fails {
		if n >= warn {
			return false
		}
	}
	if len(g.results) >= 3 {
		last := g.results[len(g.results)-3:]
		if last[0] == last[1] && last[1] == last[2] {
			return false
		}
	}
	last := g.recent[max(0, len(g.recent)-8):]
	seen := map[string]bool{}
	for _, s := range last {
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

// noteReadResult warns about identical evidence from different queries. It never
// aborts a run: repeated results can be legitimate, and the agent decides what to do.
func (g *loopGuard) noteReadResult(tool, output string) string {
	output = strings.TrimSpace(output)
	if tool == "web_fetch" {
		lines := strings.Split(output, "\n")
		filtered := lines[:0]
		for i, line := range lines {
			if i >= 3 || !strings.HasPrefix(line, "Fetched at: ") {
				filtered = append(filtered, line)
			}
		}
		output = strings.Join(filtered, "\n")
	}
	if len([]rune(output)) < 40 {
		g.mu.Lock()
		g.results = nil
		g.mu.Unlock()
		return ""
	}
	h := sha1.Sum([]byte(tool + "\x00" + output))
	key := hex.EncodeToString(h[:])
	g.mu.Lock()
	defer g.mu.Unlock()
	g.results = append(g.results, key)
	if len(g.results) > 6 {
		g.results = g.results[len(g.results)-6:]
	}
	n := len(g.results)
	if n >= 3 && g.results[n-1] == g.results[n-2] && g.results[n-2] == g.results[n-3] {
		return "[progress] The last three read results were identical. Consider a different source or finish with the evidence available."
	}
	return ""
}

// blocked says why a tool may not be called any more in this run ("" = fine).
func (g *loopGuard) blocked(tool string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	at := g.failBlockAt
	if at <= 0 {
		at = 6
	}
	if g.fails[tool] >= at {
		return fmt.Sprintf("[tool-health] %s has failed %d times in this run and is switched off for it. Do not try to call it again: use a different tool, or finish and report exactly what could not be done and the error it gave.", tool, g.fails[tool])
	}
	return ""
}

// failed notes one failed call of a tool and returns a warning once it keeps failing.
func (g *loopGuard) failed(tool string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fails == nil {
		g.fails = map[string]int{}
	}
	g.fails[tool]++
	warn, block := g.failWarnAt, g.failBlockAt
	if warn <= 0 {
		warn = 3
	}
	if block <= 0 {
		block = 6
	}
	switch n := g.fails[tool]; {
	case n >= block:
		return fmt.Sprintf("[tool-health] %s has now failed %d times in a row: it is switched off for the rest of this run.", tool, n)
	case n >= warn:
		return fmt.Sprintf("[tool-health] %s has failed %d times in a row, whatever the arguments. Stop retrying variations: try a different tool, or report what failed and the error.", tool, n)
	}
	return ""
}

// succeeded resets a tool's failure streak.
func (g *loopGuard) succeeded(tool string) {
	g.mu.Lock()
	delete(g.fails, tool)
	g.mu.Unlock()
}

func (g *loopGuard) note(sig string) (warn string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	warnAt, abortAt := g.toolWarnAt, g.toolAbortAt
	if warnAt <= 0 {
		warnAt = 3
	}
	if abortAt <= 0 {
		abortAt = 5
	}
	g.recent = append(g.recent, sig)
	if len(g.recent) > 10 {
		g.recent = g.recent[1:]
	}
	n := 0
	for _, s := range g.recent {
		if s == sig {
			n++
		}
	}
	switch {
	case n >= abortAt:
		g.abort = true
		return fmt.Sprintf("[loop-guard] identical call repeated %d times — run will be stopped.", abortAt)
	case n >= warnAt:
		return "[loop-guard] you have made this identical call " + fmt.Sprint(n) + " times with no progress. Change your approach or give your final answer."
	}
	// ping-pong: A B A B A B
	if l := len(g.recent); l >= 6 {
		r := g.recent[l-6:]
		if r[0] == r[2] && r[2] == r[4] && r[1] == r[3] && r[3] == r[5] && r[0] != r[1] {
			return "[loop-guard] you are alternating between the same two calls. Stop and try something different or finish."
		}
	}
	return ""
}

func sig(tc llm.ToolCall) string {
	h := sha1.Sum([]byte(tc.Name + "\x00" + tc.Arguments))
	return tc.Name + ":" + hex.EncodeToString(h[:6])
}

// noteText checks a would-be-final response for a degenerate output loop — the model stuck regenerating the
// same phrase or pattern over and over instead of finishing — a different failure mode from repeated tool
// calls (see note/sig above), but escalated the same way: warn and give it one more turn to recover, then
// abort if it happens again in the same run. Text repetition is checked with a lower repeat tolerance than
// tool calls (2 vs 5) because regenerating a whole response is far more expensive than retrying a call.
func (g *loopGuard) noteText(content string) (warn string) {
	pat, reps := detectRepeat(content)
	if pat == "" {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.textRepeats++
	sample := pat
	if r := []rune(sample); len(r) > 40 {
		sample = string(r[:40]) + "…"
	}
	textAbortAt := g.textAbortAt
	if textAbortAt <= 0 {
		textAbortAt = 2
	}
	if g.textRepeats >= textAbortAt {
		g.abort = true
		return fmt.Sprintf("[loop-guard] stuck repeating %q (%dx) again — run will be stopped.", sample, reps)
	}
	return fmt.Sprintf("[loop-guard] your response got stuck repeating %q (%dx). Stop repeating yourself and give a single, concise final answer.", sample, reps)
}

// detectRepeat looks for a short pattern repeated at least 3 times contiguously at the end of s, covering a
// meaningful span of text — the signature of a model stuck in a degenerate generation loop ("the cat sat on
// the mat. the cat sat on the mat. …", or a single character/token run). Only the tail is scanned (repetition
// earlier in a long response, followed by real content, is not this failure mode) and pure-whitespace
// patterns are ignored (legitimate formatting, not a stuck model). Returns ("", 0) when nothing qualifies.
func detectRepeat(s string) (pattern string, count int) {
	const maxTail = 2000
	const minSpan = 60 // total repeated chars required before this counts as "stuck", not "coincidence"
	t := s
	if len(t) > maxTail {
		t = t[len(t)-maxTail:]
	}
	n := len(t)
	if n < minSpan {
		return "", 0
	}
	for p := 1; p <= n/3; p++ {
		pat := t[n-p:]
		if strings.TrimSpace(pat) == "" {
			continue
		}
		reps := 1
		for (reps+1)*p <= n && t[n-(reps+1)*p:n-reps*p] == pat {
			reps++
		}
		if reps >= 3 && reps*p >= minSpan {
			return pat, reps
		}
	}
	return "", 0
}
