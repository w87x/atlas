package memory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"atlas/internal/settings"
)

// The batched cross-check. Storing a fact compares it with its four nearest neighbours, and the sweep walks
// near-duplicate PAIRS; neither ever shows the model a bank as a whole, so paraphrases and complementary
// fragments that were never each other's closest neighbour quietly pile up. This pass takes a batch of
// EXISTING facts from ONE bank — the oldest not-yet-cross-checked fact as the seed plus its nearest
// unchecked neighbours (or simply the next unchecked ids when vectors are off) — and sends them TOGETHER:
// full duplicates are retired, complementary partial facts are merged into one enriched fact, and everything
// else is only stamped with an "xcc:<date>" tag (the triedTag pattern of verify.go) so passes roll across the
// corpus and never re-send a fact. Banks are taken round-robin; CrossCheckRun bounds how many batches one
// maintenance cycle pays for.
const (
	crossCheckStateKey = "memory.crosscheck" // the {last_bank} state that round-robins banks (see "memory.verify")
	crossCheckBatchDef = 24                  // facts per batch when the setting is unset
	crossCheckBatchMin = 8                   // clamps of the batch size
	crossCheckBatchMax = 60
	crossCheckMergeCap = 600 // runes: a restatement of a handful of facts needs no more room than this
)

// crossCheckUnchecked restricts a fact probe to what a batch may contain: one live, active fact of the bank
// whose tags do not yet carry the cross-checked stamp.
func crossCheckUnchecked(alias string) string {
	return ` AND ` + alias + `.kind='fact' AND ` + alias + `.valid_to IS NULL AND ` + alias + `.status<>'proposed'
		AND NOT EXISTS(SELECT 1 FROM unnest(` + alias + `.tags) t WHERE t LIKE 'xcc:%')`
}

const crossCheckPrompt = `You keep an assistant's long-term memory tidy. The FACTS below are from ONE bank of it and were stored at different times. Examine them together, each against all the others:
- "duplicates": restatements of the same information. "keep" is the id of the fact that says it best — the most recent, most complete and durable phrasing — and "drops" lists the ids it replaces.
- "merges": complementary partial facts about the same specific thing that deserve one combined fact. "into" is the id whose phrasing the combination follows, "absorbs" lists the other ids folded in, and "text" is that one combined fact. It may ONLY restate what the listed facts say — no detail, name, number or date that is not in them, no interpolation, no invention.
A different person, place, item, number, date or version means a different fact: leave those alone. When unsure, do nothing (empty lists) — a fact left alone costs little, a wrongly merged one loses information.
Answer JSON only: {"duplicates":[{"keep":0,"drops":[0]}],"merges":[{"into":0,"absorbs":[0],"text":""}]}`

// CrossCheckResult is one batch that the model judged together.
type CrossCheckResult struct {
	Bank    string `json:"bank"`              // the one bank the batch came from
	Batched int    `json:"batched"`           // facts sent to the model together
	Retired int    `json:"retired"`           // facts retired (dropped duplicates and merged-away sources)
	Merged  int    `json:"merged"`            // enriched facts written in their place
	Skipped string `json:"skipped,omitempty"` // why no batch ran
}

func (r CrossCheckResult) Changes() int { return r.Retired + r.Merged }

func (r CrossCheckResult) String() string {
	if r.Skipped != "" {
		return "cross-check: skipped (" + r.Skipped + ")"
	}
	return fmt.Sprintf("cross-check: %d facts of %s judged together — %d retired, %d enriched", r.Batched, r.Bank, r.Retired, r.Merged)
}

// crossCheckAnswer is the model's verdict on one batch; ids arrive as numbers, strings or "#12" (IDs).
type crossCheckAnswer struct {
	Duplicates []struct {
		Keep  IDs `json:"keep"`
		Drops IDs `json:"drops"`
	} `json:"duplicates"`
	Merges []struct {
		Into    IDs    `json:"into"`
		Absorbs IDs    `json:"absorbs"`
		Text    string `json:"text"`
	} `json:"merges"`
}

// crossCheckState remembers which bank served the last batch, so multiple banks with unchecked facts are
// served in turn instead of the first one monopolising every cycle (the "memory.verify" state pattern).
type crossCheckState struct {
	LastBank int64 `json:"last_bank"`
}

func crossCheckTag(t time.Time) string { return "xcc:" + t.Format("2006-01-02") } // triedTag pattern

// CrossCheck cross-checks ONE batch: the next bank with unchecked facts (round-robin) offers the seed — its
// oldest unchecked fact — plus the seed's nearest unchecked neighbours, the model judges them against each
// other in a single call, the verdict is applied, and the batch is stamped so it is never sent again.
func (s *Service) CrossCheck(ctx context.Context) (CrossCheckResult, error) {
	res := CrossCheckResult{}
	if s.llm.RoleRef(ctx, "chat") == "" && s.llm.RoleRef(ctx, "fast") == "" {
		res.Skipped = "no model configured"
		return res, nil
	}
	banks, err := s.crossCheckDueBanks(ctx)
	if err != nil {
		return res, err
	}
	if len(banks) == 0 {
		res.Skipped = "no unchecked facts left"
		return res, nil
	}
	var last int64
	if s.settings != nil {
		last = settings.Load(ctx, s.settings, crossCheckStateKey, crossCheckState{}).LastBank
	}
	bank := banks[0]
	for _, b := range banks { // continue after the bank the previous batch came from, wrapping around
		if b.ID > last {
			bank = b
			break
		}
	}
	facts, err := s.crossCheckBatch(ctx, bank, s.crossCheckBatchSize(ctx))
	if err != nil {
		return res, err
	}
	if len(facts) == 0 {
		res.Skipped = fmt.Sprintf("no unchecked facts left in %s", bank.Label())
		return res, nil
	}
	res.Bank, res.Batched = bank.Label(), len(facts)
	var sb strings.Builder
	fmt.Fprintf(&sb, "BANK %s — %d facts, stored at different times:\n", bank.Label(), len(facts))
	for _, f := range facts {
		fl := FactFlags(f)
		if f.Pinned {
			fl += " [pinned]"
		}
		fmt.Fprintf(&sb, "#%d [added %s]: %s%s\n", f.ID, f.CreatedAt.Format("2006-01-02"), f.Text, fl)
	}
	var answer crossCheckAnswer
	ref := s.llm.ActionRef(ctx, "memory_crosscheck", "fast")
	if err := s.llm.CompleteJSON(ctx, ref, crossCheckPrompt, s.guidance(ctx)+sb.String(), &answer); err != nil {
		return res, fmt.Errorf("cross-check: %w", err) // nothing was written and nothing stamped: a later pass retries
	}
	if err := s.crossCheckApply(ctx, facts, &answer, &res); err != nil {
		return res, err
	}
	if err := s.markCrossChecked(ctx, facts); err != nil {
		return res, err
	}
	if s.settings != nil {
		_ = s.settings.Set(ctx, crossCheckStateKey, crossCheckState{LastBank: bank.ID})
	}
	return res, nil
}

// CrossCheckRun serves up to maxBatches batches, one model call each, then stops — a maintenance cycle must
// never hammer the model with the whole corpus at once. Whatever is left waits for the next cycle, which
// resumes where this one stopped.
func (s *Service) CrossCheckRun(ctx context.Context, maxBatches int) ([]CrossCheckResult, error) {
	var out []CrossCheckResult
	for range maxBatches {
		r, err := s.CrossCheck(ctx)
		if err != nil {
			return out, err
		}
		if r.Skipped != "" {
			break // every bank is done: another run picks up whatever arrives later
		}
		out = append(out, r)
	}
	return out, nil
}

// crossCheckApply turns the model's answer into writes. Every id the model names must belong to this batch
// (and so to this one bank) — the strict-ID discipline of the ingest dedupe — and a fact already folded away
// by one group is not a valid member of another. Duplicates retire through the sweep's own merge path; a
// merge writes the enriched fact as a NEW row (facts are never edited in place) and supersedes its sources
// into it, exactly like a correction: each keeps its validity interval and points at the replacement.
func (s *Service) crossCheckApply(ctx context.Context, facts []Fact, answer *crossCheckAnswer, res *CrossCheckResult) error {
	batch := make(map[int64]*Fact, len(facts))
	xf := make(map[int64]crossFact, len(facts))
	for i := range facts {
		f := &facts[i]
		batch[f.ID] = f
		xf[f.ID] = crossFact{id: f.ID, bank: f.BankID, text: f.Text, pinned: f.Pinned, userConf: f.Confirmation == ConfirmUser}
	}
	inBatch := func(id int64) bool { _, ok := batch[id]; return ok }
	// what the user pinned or vouched for is never retired by a background pass (see Sweep's own guard)
	protected := func(id int64) bool { return xf[id].pinned || xf[id].userConf }
	folded := map[int64]bool{} // retired by an earlier group of this same answer
	var op sweepOp
	for _, d := range answer.Duplicates {
		if len(d.Keep) == 0 || !inBatch(d.Keep[0]) || folded[d.Keep[0]] || protected(d.Keep[0]) {
			continue // no keeper to fold into, or it is gone or protected: leave the rest alone ("if unsure, do nothing")
		}
		for _, drop := range d.Drops {
			if drop <= 0 || drop == d.Keep[0] || !inBatch(drop) || folded[drop] || protected(drop) {
				continue // ids from other banks or outside the batch are simply ignored
			}
			m, ok := s.sweepMerge(ctx, xf[d.Keep[0]], xf[drop], "duplicate", "")
			if !ok {
				continue // the fact changed under us: leave it for the next pass
			}
			op.Merges = append(op.Merges, m)
			folded[drop] = true
			res.Retired++
		}
	}
	for _, g := range answer.Merges {
		text := strings.TrimSpace(g.Text)
		if len(g.Into) == 0 || len(g.Absorbs) == 0 || len([]rune(text)) == 0 || len([]rune(text)) > crossCheckMergeCap {
			continue
		}
		ids := []int64{g.Into[0]}
		seen := map[int64]bool{g.Into[0]: true}
		for _, id := range g.Absorbs {
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		group := true
		for _, id := range ids {
			if !inBatch(id) || folded[id] || protected(id) {
				// the text combines a fact outside this batch (another bank, a bogus id, something already
				// folded or protected): taking the merge any way would invent or lose information; do nothing
				group = false
				break
			}
		}
		if !group || len(ids) < 2 {
			continue
		}
		newID, ok := s.crossMergeFacts(ctx, batch, ids, text)
		if !ok {
			continue
		}
		for _, id := range ids {
			op.Merges = append(op.Merges, sweepMerge{Keep: newID, Drop: id, Bank: batch[id].BankID})
			folded[id] = true
		}
		res.Merged++
		res.Retired += len(ids)
	}
	if len(op.Merges) > 0 {
		// the sweep's undo trail: one entry restores everything a batch folded, enriched row excepted (it is
		// a live fact of its own; the sweep pairs it with what came back and settles the duplicate, if any)
		s.logOp(ctx, "sweep", fmt.Sprintf("cross-check folded %d facts of %s", len(op.Merges), res.Bank), op)
		s.changed()
	}
	return nil
}

// crossMergeFacts writes the combined fact — the normal store insert shape, so the embedding, the model
// identity and the provenance columns fill in — and retires its sources into it in the same transaction
// (mirroring Store's supersede path). Confidence is the strongest of the sources, their tags and origins
// carry over, and the lineage tag records which ids were combined so the fact stays explainable.
func (s *Service) crossMergeFacts(ctx context.Context, batch map[int64]*Fact, ids []int64, text string) (int64, bool) {
	tags, origins := []string{}, []string{}
	var rank, conf float64
	for _, id := range ids {
		f := batch[id]
		for _, t := range f.Tags {
			if !slices.Contains(tags, t) {
				tags = append(tags, t)
			}
		}
		for _, o := range f.Origins {
			if o != "" && !slices.Contains(origins, o) {
				origins = append(origins, o)
			}
		}
		rank, conf = max(rank, f.Rank), max(conf, f.Confidence)
	}
	src := make([]string, len(ids))
	for i, id := range ids {
		src[i] = fmt.Sprint(id)
	}
	tags = append(tags, "xcc-of:"+strings.Join(src, ","))
	anchor := batch[ids[0]]
	emb, model := s.embedOne(ctx, text)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, false
	}
	defer tx.Rollback(ctx)
	var id int64
	if s.VectorOn {
		err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,rank,embedding,vec,confidence,source,supersedes,origins,embed_model,value_ratio)
			VALUES($1,$2,$3,$4,$5,$6::vector,$7,$8,$9,$10,$11,$12) RETURNING id`,
			anchor.BankID, text, tags, float32(rank), emb, s.vecArg(emb), float32(conf), anchor.Source, ids[0], origins, model, float32(anchor.ValueRatio)).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,rank,embedding,confidence,source,supersedes,origins,embed_model,value_ratio)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
			anchor.BankID, text, tags, float32(rank), emb, float32(conf), anchor.Source, ids[0], origins, model, float32(anchor.ValueRatio)).Scan(&id)
	}
	if err != nil {
		return 0, false
	}
	for _, old := range ids {
		r, err := tx.Exec(ctx, `UPDATE memory_facts SET valid_to=now(), superseded_by=$2, status='superseded' WHERE id=$1 AND valid_to IS NULL AND NOT pinned`, old, id)
		if err != nil || r.RowsAffected() == 0 {
			return 0, false // something changed under us: leave the whole group for the next pass
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false
	}
	s.audit(ctx, "cross-check", "retain", id, "combined fact from #"+strings.Join(src, ", #"))
	for _, old := range ids {
		s.audit(ctx, "cross-check", "merge", old, fmt.Sprintf("merged into #%d", id))
	}
	return id, true
}

// crossCheckDueBanks lists the active banks that still have unchecked facts, by bank id.
func (s *Service) crossCheckDueBanks(ctx context.Context) ([]Bank, error) {
	bs, err := s.Banks(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT DISTINCT b.id FROM memory_banks b WHERE b.status='active' AND (
			EXISTS(SELECT 1 FROM memory_facts f WHERE f.bank_id=b.id`+crossCheckUnchecked("f")+`)
			OR EXISTS(SELECT 1 FROM memory_fact_banks m JOIN memory_facts f ON f.id=m.fact_id WHERE m.bank_id=b.id`+crossCheckUnchecked("f")+`))
		ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	due := map[int64]bool{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			due[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Bank
	for _, b := range bs {
		if b.Status == "active" && due[b.ID] {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// crossCheckBatch gathers one batch of the bank: the seed (its oldest unchecked fact) plus the seed's nearest
// unchecked neighbours when vectors are available, or the next unchecked facts by id otherwise — the model
// still cross-checks whatever it is given against each other, so no embedding is strictly needed.
func (s *Service) crossCheckBatch(ctx context.Context, bank Bank, size int) ([]Fact, error) {
	if s.VectorOn {
		var seed int64
		var hasVec bool
		err := s.db.QueryRow(ctx, `SELECT f.id, f.vec IS NOT NULL FROM memory_facts f
			WHERE (f.bank_id=$1 OR EXISTS(SELECT 1 FROM memory_fact_banks m WHERE m.fact_id=f.id AND m.bank_id=$1))`+crossCheckUnchecked("f")+`
			ORDER BY f.created_at, f.id LIMIT 1`, bank.ID).Scan(&seed, &hasVec)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, nil
		case err != nil:
			return nil, err
		case hasVec:
			ids := []int64{seed}
			nb, err := s.crossCheckNeighbours(ctx, bank.ID, seed, size-1)
			if err != nil {
				return nil, err
			}
			return s.crossCheckFacts(ctx, append(ids, nb...))
		}
		// the seed never got an embedding (no embedding model at the time): fall through to id order
	}
	rows, err := s.db.Query(ctx, `SELECT f.id FROM memory_facts f
		WHERE (f.bank_id=$1 OR EXISTS(SELECT 1 FROM memory_fact_banks m WHERE m.fact_id=f.id AND m.bank_id=$1))`+crossCheckUnchecked("f")+`
		ORDER BY f.id LIMIT $2`, bank.ID, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.crossCheckFacts(ctx, ids)
}

// crossCheckNeighbours is sweepPairs' query by seed: the seed's nearest live facts of the same bank (its home
// bank or a bank it is visible in — the bank is the trust boundary), unchecked, closest by embedding first.
func (s *Service) crossCheckNeighbours(ctx context.Context, bankID, seed int64, limit int) ([]int64, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT n.id FROM memory_facts f
		CROSS JOIN LATERAL (
			SELECT o.id FROM memory_facts o
			WHERE (o.bank_id=$2 OR EXISTS(SELECT 1 FROM memory_fact_banks m WHERE m.fact_id=o.id AND m.bank_id=$2))`+crossCheckUnchecked("o")+`
				AND o.id<>f.id AND o.vec IS NOT NULL AND vector_dims(o.vec)=vector_dims(f.vec)
			ORDER BY o.vec <=> f.vec LIMIT $3) n
		WHERE f.id=$1`, seed, bankID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func (s *Service) crossCheckFacts(ctx context.Context, ids []int64) ([]Fact, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT `+factCols+` FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id
		WHERE f.id=ANY($1) ORDER BY f.created_at, f.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// markCrossChecked stamps exactly the facts that were sent (retired ones included: harmless, and the stamp
// query is id-based), so a crashed, refused or unfinished batch is retried and a finished one is never
// re-sent.
func (s *Service) markCrossChecked(ctx context.Context, facts []Fact) error {
	tag := crossCheckTag(time.Now())
	for _, f := range facts {
		if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET tags = array_append(ARRAY(SELECT t FROM unnest(tags) t WHERE t NOT LIKE $2), $3) WHERE id=$1`, f.ID, "xcc:%", tag); err != nil {
			return err
		}
	}
	return nil
}

// crossCheckBatchSize is the configured facts-per-batch, defaulted and clamped.
func (s *Service) crossCheckBatchSize(ctx context.Context) int {
	n := 0
	if s.settings != nil {
		n = settings.Load(ctx, s.settings, settings.KeyMemory, settings.Memory{}).CrossCheckBatch
	}
	switch {
	case n == 0:
		return crossCheckBatchDef
	case n < crossCheckBatchMin:
		return crossCheckBatchMin
	case n > crossCheckBatchMax:
		return crossCheckBatchMax
	}
	return n
}
