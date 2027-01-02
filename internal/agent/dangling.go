package agent

import (
	"atlas/internal/llm"
)

// Tool-call transactions, the recovery half. The runner persists an assistant message before it
// executes its tool calls and the results after (runner.go), and a run that dies in between — a
// crash, a kill, a reboot of the box — leaves the assistant message's calls unanswered in the
// durable history. The next run would hand the model its own dangling tool_use: it repeats the
// calls blind (a duplicated write, a doubled message) or the provider rejects the unpaired call.
// resolveDangling closes those gaps before anything else reads the history; the runner's
// AppendBatch keeps the gap clean on the write side — a batch's results are all durable or none.

// interruptedResult is the resolved result of a call whose outcome was never recorded: the call
// happened, the outcome is unknown, and a write that already landed must not be repeated blind.
const interruptedResult = "[interrupted] The run stopped before this call's result was recorded — a crash, a kill, or a restart landed between executing the call and writing the result back. The call may or may not have taken effect. Where it changed the world (a write, a send, a commit), check the state before repeating it; where it only read, running it again is safe."

// resolveDangling resolves the tool calls of the last assistant message that have no recorded
// result — a dead run's gap — with a synthesized result per call, persisted through add. It
// returns how many were resolved.
//
// Only the tail resolves: every message behind the assistant must be a tool result, or there must
// be none. A gap with other messages behind it is compaction's history surgery, not a dead run's,
// and a synthetic result appended far from its call would misorder the pairing anyway. Partial
// answers — legacy, from before batches were atomic — resolve too: only the missing calls are
// synthesized.
func (e *Engine) resolveDangling(history []Msg, add func(Msg) error) (int, error) {
	a := -1
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "assistant" && len(history[i].ToolCalls) > 0 {
			a = i
			break
		}
	}
	if a < 0 {
		return 0, nil
	}
	answered := map[string]bool{}
	for i := a + 1; i < len(history); i++ {
		if history[i].Role != "tool" {
			return 0, nil // something else was appended behind the calls: not a dead run's gap
		}
		answered[history[i].ToolCallID] = true
	}
	n := 0
	for _, tc := range history[a].ToolCalls {
		if answered[tc.ID] {
			continue
		}
		if err := add(Msg{Message: llm.Message{Role: "tool", Content: interruptedResult, ToolCallID: tc.ID, Name: tc.Name}, Provenance: "system"}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
