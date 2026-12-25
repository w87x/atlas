package memory

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"atlas/internal/textutil"
)

// Dreaming: every fact was extracted from some conversation, and extraction mishears — a
// paraphrase slips, a negation is dropped, two numbers are swapped. This pass re-reads the very
// transcript that stored each fact (memory_facts.task_id) and checks what it actually says. It is
// a verification against a source the system already has, so it costs almost nothing to be sure:
// a receipt is filed in the evidence ledger (source_group "dream") the first time a fact is looked
// at, and the receipt is what stops it being checked twice. Facts the transcript contradicts are
// CORRECTED (UpdateFact supersedes the old row, history stays); facts the transcript never
// mentions are only noted — dreaming never deletes, an extraction can legitimately come from
// elsewhere in the same task. A tainted transcript (untrusted web content is in it) still files
// receipts but never corrects: untrusted text must not edit memory.
//
// The GPU budget is the point (the user has ONE model for everything): a free verbatim pre-check
// resolves facts that quote their transcript word for word, and the model is asked only about the
// rest, at most DreamCalls times per pass (the memory loop runs the pass at most every 12h, and
// only when unverified facts exist — nothing new means zero calls). Facts whose task has no
// readable transcript (chat predating transcripts, or a task gone) are marked so they are not
// retried forever, and facts with no task at all never enter the pass.

const (
	dreamTranscriptCap = 4000 // runes of a transcript shown to the model: the exchange that stored the fact, not the whole task
	dreamScanNew       = 384  // newest unverified facts considered per pass
	dreamScanOld       = 64   // oldest unverified facts: the backlog drip, so old facts are not starved by new ones
	dreamBatchDefault  = 12   // facts per model call (0 in settings = this)
	dreamCallsDefault  = 4    // the hard cap of model calls per pass (0 in settings = this)
)

const dreamPrompt = `You verify what a memory system extracted from a finished conversation. Below is the transcript the facts were extracted from, then the facts. For each fact, decide what the transcript itself shows:
- "supported": the transcript contains it or directly implies it.
- "wrong": the fact misstates something the transcript shows. "corrected" states it accurately, in the same terse fact style.
- "contradicted": the transcript explicitly shows the opposite. "corrected" states what the transcript actually shows.
- "absent": the transcript never mentions it.
Judge only by the transcript; do not use outside knowledge. When unsure, answer "supported" — an unnecessary correction is worse than an unverified fact. Answer JSON only:
{"facts":[{"n":1,"verdict":"supported|wrong|contradicted|absent","corrected":"","note":"why, in a few words"}]}`

// DreamResult is one dreaming pass. Calls is the model budget actually spent; PreChecked and
// NoTranscript cost nothing.
type DreamResult struct {
	Calls        int    `json:"calls"`
	Checked      int    `json:"checked"` // facts a verdict or pre-check resolved
	Supported    int    `json:"supported"`
	Corrected    int    `json:"corrected"`
	Absent       int    `json:"absent"`
	Flagged      int    `json:"flagged"` // argued against but not corrected (tainted transcript, or no correction offered)
	PreChecked   int    `json:"pre_checked"`
	NoTranscript int    `json:"no_transcript"` // facts marked: their task has no readable transcript
	Left         int    `json:"left"`          // unverified facts still waiting (the backlog)
	Skipped      string `json:"skipped,omitempty"`
}

func (r DreamResult) Changes() int { return r.Corrected }

func (r DreamResult) String() string {
	if r.Skipped != "" {
		return "dreaming: skipped (" + r.Skipped + ")"
	}
	s := fmt.Sprintf("dreaming: %d fact(s) verified, %d corrected, %d absent, %d flagged — %d model call(s)",
		r.Checked, r.Corrected, r.Absent, r.Flagged, r.Calls)
	if r.PreChecked > 0 {
		s += fmt.Sprintf(", %d verbatim for free", r.PreChecked)
	}
	if r.NoTranscript > 0 {
		s += fmt.Sprintf(", %d without a transcript", r.NoTranscript)
	}
	if r.Left > 0 {
		s += fmt.Sprintf(", %d waiting", r.Left)
	}
	return s
}

// dreamFact is one unverified fact waiting for its transcript to be checked.
type dreamFact struct {
	id     int64
	taskID int64
	text   string
}

// the unverified-facts filter, shared by the scan and the Left count: live plain facts that came
// from a task, that the user did not confirm by hand, and that have no dream receipt yet.
const dreamWhere = ` FROM memory_facts f
	WHERE f.valid_to IS NULL AND f.status<>'proposed' AND f.kind='fact' AND f.task_id IS NOT NULL
	  AND f.confirmation <> 'user_confirmed'
	  AND NOT EXISTS (SELECT 1 FROM memory_evidence e WHERE e.fact_id=f.id AND e.source_group='dream')`

// Dream runs one verification pass. batch is facts per model call, calls the hard cap of model
// calls this pass may make (both 0 = the defaults).
func (s *Service) Dream(ctx context.Context, batch, calls int) (DreamResult, error) {
	res := DreamResult{}
	if s.Transcript == nil {
		res.Skipped = "no transcript source"
		return res, nil
	}
	if s.llm == nil || (s.llm.RoleRef(ctx, "fast") == "" && s.llm.RoleRef(ctx, "chat") == "") {
		res.Skipped = "no model configured"
		return res, nil
	}
	if batch <= 0 {
		batch = dreamBatchDefault
	}
	if calls <= 0 {
		calls = dreamCallsDefault
	}

	facts, err := s.dreamScan(ctx, `SELECT f.id, f.task_id, f.text`+dreamWhere+` ORDER BY f.id DESC LIMIT `+strconv.Itoa(dreamScanNew))
	if err != nil {
		return res, err
	}
	minID := int64(1 << 62)
	for _, f := range facts {
		if f.id < minID {
			minID = f.id
		}
	}
	// newest first: a fact stored an hour ago is more likely to be wrong-and-load-bearing than one
	// from last month. Groups (per transcript) are visited in the order their newest fact appears.
	s.dreamGroups(ctx, facts, batch, calls, &res)

	// the backlog drip: when the newest pool cannot be the whole backlog, the OLDEST facts get a
	// look too — a few groups per pass, whenever budget is left — so long-forgotten facts are not
	// starved forever by the stream of new ones.
	if len(facts) == dreamScanNew && res.Calls < calls {
		old, err := s.dreamScan(ctx, `SELECT f.id, f.task_id, f.text`+dreamWhere+` AND f.id < `+strconv.FormatInt(minID, 10)+` ORDER BY f.id ASC LIMIT `+strconv.Itoa(dreamScanOld))
		if err != nil {
			return res, err
		}
		s.dreamGroups(ctx, old, batch, calls, &res)
	}

	_ = s.db.QueryRow(ctx, `SELECT count(*)`+dreamWhere).Scan(&res.Left)
	return res, nil
}

func (s *Service) dreamScan(ctx context.Context, q string) ([]dreamFact, error) {
	rows, err := s.db.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dreamFact{}
	for rows.Next() {
		var f dreamFact
		if err := rows.Scan(&f.id, &f.taskID, &f.text); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// dreamGroups takes a scan (ordered newest-first or oldest-first) and verifies its facts group by
// group — one group is one transcript — until the model-call budget is spent. Groups that the
// free pre-check empties cost no calls and do not stop the walk.
func (s *Service) dreamGroups(ctx context.Context, facts []dreamFact, batch, calls int, res *DreamResult) {
	var order []int64 // task ids, in the order their facts appeared in the scan
	groups := map[int64][]dreamFact{}
	for _, f := range facts {
		if _, ok := groups[f.taskID]; !ok {
			order = append(order, f.taskID)
		}
		groups[f.taskID] = append(groups[f.taskID], f)
	}
	for _, taskID := range order {
		if res.Calls >= calls {
			return // budget spent: the rest waits for a later pass (receipts, not re-checks, make progress)
		}
		group := groups[taskID]
		text, tainted, ok, terr := s.Transcript(ctx, taskID)
		if terr != nil {
			continue // the read failed: no receipts, the group retries next pass
		}
		if !ok { // nothing to verify against, ever: mark so it is not retried forever
			for _, f := range group {
				s.dreamReceipt(ctx, f.id, taskID, true, "not verified: the task has no readable transcript")
				res.NoTranscript++
				res.Checked++
			}
			continue
		}
		excerpt := textutil.Brief(text, dreamTranscriptCap)
		for i := 0; i < len(group); i += batch {
			if res.Calls >= calls {
				return
			}
			end := i + batch
			if end > len(group) {
				end = len(group)
			}
			part := group[i:end]
			var ask []dreamFact
			for _, f := range part {
				if dreamVerbatim(excerpt, f.text) { // the fact is right there: free
					s.dreamReceipt(ctx, f.id, taskID, true, "verbatim in the storing transcript")
					res.PreChecked++
					res.Checked++
				} else {
					ask = append(ask, f)
				}
			}
			if len(ask) == 0 {
				continue
			}
			res.Calls++
			s.dreamAsk(ctx, excerpt, ask, tainted, taskID, res)
		}
	}
}

// dreamAsk makes ONE model call: the transcript excerpt and the facts extracted from it, verdicts
// back. A failed call leaves everything unverified — the facts retry next pass.
func (s *Service) dreamAsk(ctx context.Context, transcript string, facts []dreamFact, tainted bool, taskID int64, res *DreamResult) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "TRANSCRIPT of the task the facts were extracted from:\n%s\n\nFACTS:\n", transcript)
	for i, f := range facts {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, f.text)
	}
	var parsed struct {
		Facts []struct {
			N         int    `json:"n"`
			Verdict   string `json:"verdict"`
			Corrected string `json:"corrected"`
			Note      string `json:"note"`
		} `json:"facts"`
	}
	if err := s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "memory_dream", "fast"), dreamPrompt, s.guidance(ctx)+sb.String(), &parsed); err != nil {
		return
	}
	for _, v := range parsed.Facts {
		if v.N < 1 || v.N > len(facts) {
			continue // a verdict for a fact that was not asked: ignore
		}
		f := facts[v.N-1]
		res.Checked++
		switch strings.ToLower(strings.TrimSpace(v.Verdict)) {
		case "supported":
			s.dreamReceipt(ctx, f.id, taskID, true, "supported by the storing transcript: "+v.Note)
			res.Supported++
		case "absent":
			// noted, never deleted: an extraction can legitimately come from elsewhere in the task
			s.dreamReceipt(ctx, f.id, taskID, true, "the storing transcript does not mention it: "+v.Note)
			res.Absent++
		case "wrong", "contradicted":
			corrected := strings.TrimSpace(v.Corrected)
			if corrected != "" && !tainted && normFactText(corrected) != normFactText(f.text) {
				// the correction supersedes the old row (history stays, conclusions on the old text
				// are flagged stale) — but only from a transcript that carries no untrusted content
				if nf, err := s.UpdateFact(ctx, f.id, &corrected, nil, nil, nil); err == nil {
					s.audit(ctx, "dream", "correct", f.id, v.Verdict+" by the storing transcript: "+v.Note)
					s.dreamReceipt(ctx, nf.ID, taskID, true, "corrected to match the storing transcript")
					res.Corrected++
					continue
				}
			}
			// tainted transcript, no correction offered, or the correction failed: receipt only
			s.dreamReceipt(ctx, f.id, taskID, false, "the storing transcript argues against it: "+v.Note)
			res.Flagged++
		}
	}
}

// dreamReceipt files the once-only receipt in the evidence ledger. The group "dream" is excluded
// from independent-source counting (see independentGroups): it re-reads the very transcript the
// fact came from, so it must never turn into "multi-source confirmed" — it is the same source.
func (s *Service) dreamReceipt(ctx context.Context, factID, taskID int64, supports bool, note string) {
	_ = s.AddEvidence(ctx, Evidence{
		FactID: factID, SourceRef: "task:" + strconv.FormatInt(taskID, 10), Group: "dream",
		Supports: supports, Note: note,
	})
}

// dreamVerbatim reports whether the fact appears in the transcript ignoring case, punctuation and
// spacing: a distillation that quoted its source word for word is verified for free, no model call.
func dreamVerbatim(hay, needle string) bool {
	norm := func(s string) string {
		var b strings.Builder
		b.Grow(len(s))
		for _, r := range strings.ToLower(s) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	h, n := norm(hay), norm(needle)
	return n != "" && strings.Contains(h, n)
}
