package agent

import (
	"context"
	"fmt"
	"strings"
)

// The step ledger. A long multi-step task dies the same death in every agent: the plan lives only
// in the head of the model, the middle fills with tool output, and when a later step needs an
// earlier result ("compare what A found with what B found") that result has been elided or
// summarized away
// by compaction — which cuts by AGE and SIZE, not by whether anything still needs it. The ledger
// fixes the shape of the problem instead of patching compaction: when a run starts with a plan, the
// numbered steps are seeded onto the session scratchpad, and the model folds each step to ONE line
// with its result as it completes it. The scratchpad rides in the system prompt every turn and is
// rebuilt from the database on every model call, so it outlives every compaction by construction —
// the skeleton stays short and stable while the bulky middle ages out (the same reason coding
// agents keep a TODO list above their context). Later steps compare ledger lines, not old tool
// output; byte-identical results were already deduped by compaction tier 1, and the semantic
// dedupe ("A and B found the same thing") is the job of the model at the ledger, where it has both
// lines side by side.

// ledgerMark starts a ledger block. A single "#" on purpose: the scratchpad is rendered under the
// "## Your scratchpad" heading the system prompt builds, and the cut below finds the end of a
// block at the next "#" heading, so a double would collide with itself.
const ledgerMark = "# Task plan:"

// ledgerMinSteps is how substantial a plan must be before a ledger earns its prompt space: two
// steps and a comparison to make, or more. A one-step task has nothing to fold.
const ledgerMinSteps = 2

// ledgerBlock renders the seeded block: the numbered plan, each line ending in "→" for the model
// to fill, under one short instruction that lives as long as the block does.
func ledgerBlock(title string, steps []string) string {
	var sb strings.Builder
	if t := strings.TrimSpace(title); t != "" {
		fmt.Fprintf(&sb, "%s %s\n", ledgerMark, t)
	} else {
		sb.WriteString(ledgerMark + "\n")
	}
	sb.WriteString("Fold each step to ONE line with its result as you finish it (replace its \"→\"). " +
		"This ledger outlives compaction: later steps compare ledger lines, not old tool output. Remove the whole block when the task is done.\n")
	for i, s := range steps {
		fmt.Fprintf(&sb, "%d. %s →\n", i+1, s)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// seedLedger writes the plan block onto the session scratchpad, deterministically: any previous
// unfinished block is replaced (a new task in the same session makes the old plan stale), and
// everything else the model kept on the pad stays. No-op for thin plans and unknown sessions.
func (e *Engine) seedLedger(ctx context.Context, sess *Session, title string, steps []string) {
	if e.Sessions == nil || sess == nil || sess.ID == 0 || len(steps) < ledgerMinSteps {
		return
	}
	pad := strings.TrimSpace(e.Sessions.Scratch(ctx, sess.ID))
	// cut a previous block: from its mark to the next "#" heading or the end of the pad
	if i := strings.Index(pad, ledgerMark); i >= 0 {
		end := len(pad)
		if j := strings.Index(pad[i:], "\n#"); j >= 0 {
			end = i + j
		}
		if before, after := strings.TrimSpace(pad[:i]), strings.TrimSpace(pad[end:]); before != "" && after != "" {
			pad = before + "\n" + after
		} else {
			pad = before + after
		}
	}
	block := ledgerBlock(title, steps)
	updated := block
	if pad != "" {
		updated = pad + "\n\n" + block
	}
	_ = e.Sessions.SetScratch(ctx, sess.ID, updated)
}
