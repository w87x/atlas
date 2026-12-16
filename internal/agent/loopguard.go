package agent

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"

	"atlas/internal/llm"
)

// loopGuard implements loop detection on top of the hard iteration budget. The warn/abort thresholds come
// from settings.Guardrails (zero value here means "use the settings.DefaultGuardrails() numbers" — see
// the constructor site in Run — so a loopGuard{} literal used directly in a test behaves exactly as it did
// before these became configurable).
type loopGuard struct {
	mu          sync.Mutex // concurrent-safe tool calls note themselves in parallel
	recent      []string
	results     []string       // recent read results; equal output can reveal unproductive query variations
	resCounts   map[string]int // per tool+output: how often this exact result came back — escalates the gentle note
	names       []string       // recent READ tool names — a search called again and again with new phrasings is the loop the identical-call rule never sees
	abort       bool
	textRepeats int // how many times noteText has caught the model stuck repeating its own output
	toolWarnAt  int // identical tool call: warn once it's been made this many times (default 3)
	toolAbortAt int // …and hard-abort at this many (default 5)
	textAbortAt int // stuck-repeating text: hard-abort after this many occurrences (default 2)
	failWarnAt  int // a tool failed this many times since its last success: tell the model to stop retrying (default 3)
	failBlockAt int // …and refuse it for the rest of the run at this many (default 6)
	// toolStreakWarn: a READ tool called this many times in the recent window warns — different arguments each
	// time, so the identical-call rule stays quiet; this is the model rephrasing a search at memory instead of
	// accepting what it returned (default 4). Writes are exempt: producing state is progress by definition.
	toolStreakWarn int
	fails          map[string]int
	failReasons    map[string]string // the last error each failing tool gave; cleared with the streak
	honestyNoted   bool              // the unanswered-failure pass fired this run (at most once per run)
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
		g.resCounts = nil // a different (tiny) result is still a different result: the repetition streak starts over
		g.mu.Unlock()
		return ""
	}
	h := sha1.Sum([]byte(tool + "\x00" + output))
	key := hex.EncodeToString(h[:])
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resCounts == nil {
		g.resCounts = map[string]int{}
	}
	g.resCounts[key]++
	g.results = append(g.results, key)
	if len(g.results) > 6 {
		g.results = g.results[len(g.results)-6:]
	}
	// The exact same output from the same tool, seen again after already being flagged once, escalates: the
	// first note assumes coincidence, the second says the model is grinding a stone that will not sharpen.
	if c := g.resCounts[key]; c >= 4 {
		return fmt.Sprintf("[progress] %s has now returned these exact results %d times. Searching it again will not change them: answer with what you have, or state plainly what is missing.", tool, c)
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
func (g *loopGuard) failed(tool, why string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fails == nil {
		g.fails = map[string]int{}
	}
	if g.failReasons == nil {
		g.failReasons = map[string]string{}
	}
	g.fails[tool]++
	if r := []rune(why); len(r) > 200 { // the note below names the error, not the whole log
		why = string(r[:200]) + "…"
	}
	g.failReasons[tool] = why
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
	delete(g.failReasons, tool)
	g.mu.Unlock()
}

// unresolved lists the tools that failed at least once in this run and were never succeeded
// afterwards, with how often and the last error each gave. A final answer written while this is
// non-empty presents failed work as done — the unanswered-failure pass (runner.go) makes the
// model correct it once.
func (g *loopGuard) unresolved() []toolFail {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]toolFail, 0, len(g.fails))
	for t, n := range g.fails {
		out = append(out, toolFail{name: t, n: n, why: g.failReasons[t]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name }) // deterministic note text
	return out
}

// toolFail is one tool on the unresolved-failure list.
type toolFail struct {
	name string
	n    int
	why  string
}

// takeHonesty reports whether the unanswered-failure pass is still owed, and claims it for this
// run in one step: it fires at most once per run, whatever the model does with the note.
func (g *loopGuard) takeHonesty() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.honestyNoted {
		return false
	}
	g.honestyNoted = true
	return true
}

func (g *loopGuard) note(name, sig string, read bool) (warn string) {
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
	streak := ""
	if read {
		// The rephrase loop: every call has different arguments, so the identical-call counters above never
		// move — but the tool NAME keeps repeating. Writes are excluded (a row of file writes is work, not
		// churn); a read tool revisited this often is a model searching at memory instead of reading it.
		g.names = append(g.names, name)
		if len(g.names) > 12 {
			g.names = g.names[1:]
		}
		same := 0
		for _, x := range g.names {
			if x == name {
				same++
			}
		}
		streakAt := g.toolStreakWarn
		if streakAt <= 0 {
			streakAt = 4
		}
		if same >= streakAt {
			// The script hint is the escape hatch for the loop this rule exists to catch: rephrasing a read
			// over and over is the signature of mechanical work being unrolled by hand — one core_script
			// call does the same work with a hard budget instead of burning a model turn per attempt.
			streak = fmt.Sprintf("[loop-guard] you have called %s %d times in this run. A read tool returns what it has — rephrasing rarely changes that. Work with the results you already have, or say plainly what could not be found. If the remaining work is the same operation on varying inputs, compose it as one core_script call and run that instead of more searches.", name, same)
		}
	}
	switch {
	case n >= abortAt:
		g.abort = true
		return fmt.Sprintf("[loop-guard] identical call repeated %d times — run will be stopped.", abortAt)
	case n >= warnAt:
		return strings.TrimSpace("[loop-guard] you have made this identical call " + fmt.Sprint(n) + " times with no progress. Change your approach or give your final answer." + "\n" + streak)
	}
	// ping-pong: A B A B A B
	if l := len(g.recent); l >= 6 {
		r := g.recent[l-6:]
		if r[0] == r[2] && r[2] == r[4] && r[1] == r[3] && r[3] == r[5] && r[0] != r[1] {
			return strings.TrimSpace("[loop-guard] you are alternating between the same two calls. Stop and try something different or finish." + "\n" + streak)
		}
	}
	return streak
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

// namesAFailedTool reports whether the final answer already acknowledges one of the unresolved
// failures: either it names the tool, or it quotes the error the tool gave. Either way the user learns
// the work did not happen, so the unanswered-failure pass stays quiet — the model did this correction
// by itself. Substring is the whole test: tool names are distinctive tokens (core_research, memory_find),
// and an echoed error is matched whitespace-collapsed and case-insensitive because it rode through the
// tool result on its way into prose. A paraphrase misses — that is fine: the pass then asks for one
// explicit accounting, once, and lets whatever comes back stand.
func namesAFailedTool(answer string, bad []toolFail) bool {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	a := norm(answer)
	for _, f := range bad {
		if strings.Contains(a, strings.ToLower(f.name)) || (f.why != "" && strings.Contains(a, norm(f.why))) {
			return true
		}
	}
	return false
}

// pluralS is the "s" in "1 time"/"2 times".
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
