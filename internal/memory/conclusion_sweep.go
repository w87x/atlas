package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Only same-bank, same-kind level-one beliefs are compared. Similarity selects candidates;
// a model must explicitly confirm equivalence before any evidence-preserving merge.
const conclusionSweepPrompt = `You are comparing pairs of memory conclusions. Answer same only when both express the same claim, including subject, scope, certainty, negation, values and timing, and neither adds a meaningful detail. Otherwise answer distinct. Never merge a newer changed claim into an older one. When in doubt choose distinct. Answer JSON: {"pairs":[{"n":1,"verdict":"same|distinct","keep":123}]}.`

type conclusionCandidate struct {
	id, bank                     int64
	text, source, model          string
	tags                         []string
	vec                          []float32
	pinned, confirmed, retirable bool
}
type conclusionPair struct {
	a, b conclusionCandidate
	sim  float64
}
type conclusionMergeOp struct {
	Keep  int64   `json:"keep"`
	Drop  int64   `json:"drop"`
	Added []int64 `json:"added"`
}

func (s *Service) conclusionPairs(ctx context.Context) ([]conclusionPair, error) {
	rows, err := s.db.Query(ctx, `SELECT f.id,f.bank_id,f.text,f.source,f.embed_model,f.tags,f.embedding,f.pinned,f.confirmation<>'unconfirmed',
 (NOT f.pinned AND f.confirmation='unconfirmed'
 AND NOT EXISTS(SELECT 1 FROM memory_fact_banks mb WHERE mb.fact_id=f.id)
 AND NOT EXISTS(SELECT 1 FROM memory_links l JOIN memory_facts o ON o.id=CASE WHEN l.a=f.id THEN l.b ELSE l.a END
 WHERE (l.a=f.id OR l.b=f.id) AND (l.kind<>'evidence' OR l.source<>'auto' OR o.kind<>'fact')))
 FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id
 WHERE f.kind='conclusion' AND f.source NOT IN ('synthesis','principle') AND f.valid_to IS NULL AND f.status='active' AND b.status='active'
 ORDER BY f.id DESC LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	var cs []conclusionCandidate
	for rows.Next() {
		var c conclusionCandidate
		var emb []byte
		if err := rows.Scan(&c.id, &c.bank, &c.text, &c.source, &c.model, &c.tags, &emb, &c.pinned, &c.confirmed, &c.retirable); err != nil {
			rows.Close()
			return nil, err
		}
		c.vec = decodeVec(emb)
		sort.Strings(c.tags)
		cs = append(cs, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	seen := map[[2]int64]bool{}
	rows, err = s.db.Query(ctx, `SELECT a,b FROM memory_sweep_pairs`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, b int64
		if err = rows.Scan(&a, &b); err != nil {
			rows.Close()
			return nil, err
		}
		seen[[2]int64{a, b}] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var pairs []conclusionPair
	for i, a := range cs {
		for _, b := range cs[i+1:] {
			if a.bank != b.bank || a.source != b.source || strings.Join(a.tags, "\x00") != strings.Join(b.tags, "\x00") || !a.retirable && !b.retirable {
				continue
			}
			x, y := order(a.id, b.id)
			if seen[[2]int64{x, y}] {
				continue
			}
			sim := 0.0
			if strings.EqualFold(strings.Join(strings.Fields(a.text), " "), strings.Join(strings.Fields(b.text), " ")) {
				sim = 1
			} else if a.model == b.model && len(a.vec) > 0 && len(a.vec) == len(b.vec) {
				sim = Dot(a.vec, b.vec)
			}
			if sim >= sweepMinSim {
				pairs = append(pairs, conclusionPair{a, b, sim})
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].sim > pairs[j].sim })
	return pairs, nil
}

// SweepConclusions proposes equivalent conclusions and optionally merges safe pairs. Dry runs never mark pairs or mutate data.
func (s *Service) SweepConclusions(ctx context.Context, dry bool) (SweepResult, error) {
	res := SweepResult{Dry: dry}
	pairs, err := s.conclusionPairs(ctx)
	if err != nil {
		return res, err
	}
	if len(pairs) == 0 {
		res.Skipped = "no look-alike conclusions left to judge"
		return res, nil
	}
	if s.llm.RoleRef(ctx, "chat") == "" && s.llm.RoleRef(ctx, "fast") == "" {
		res.Skipped = "no model configured"
		return res, nil
	}
	if len(pairs) > sweepBatch {
		res.Left = len(pairs) - sweepBatch
		pairs = pairs[:sweepBatch]
	}
	res.Pairs = len(pairs)
	var prompt strings.Builder
	for i, p := range pairs {
		fmt.Fprintf(&prompt, "PAIR %d\n%d: %s\n%d: %s\n", i+1, p.a.id, p.a.text, p.b.id, p.b.text)
	}
	var reply struct {
		Pairs []struct {
			N       int    `json:"n"`
			Verdict string `json:"verdict"`
			Keep    int64  `json:"keep"`
		} `json:"pairs"`
	}
	if err = s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "memory_sweep_conclusions", "chat"), conclusionSweepPrompt, s.guidance(ctx)+prompt.String(), &reply); err != nil {
		return res, err
	}
	used := map[int]bool{}
	for _, v := range reply.Pairs {
		if v.N < 1 || v.N > len(pairs) || used[v.N] {
			continue
		}
		used[v.N] = true
		p := pairs[v.N-1]
		verdict := strings.ToLower(strings.TrimSpace(v.Verdict))
		if verdict == "distinct" {
			res.Distinct++
			if !dry {
				x, y := order(p.a.id, p.b.id)
				_, err = s.db.Exec(ctx, `INSERT INTO memory_sweep_pairs(a,b,verdict) VALUES($1,$2,'distinct') ON CONFLICT DO NOTHING`, x, y)
				if err != nil {
					return res, err
				}
			}
			continue
		}
		if verdict != "same" || (v.Keep != p.a.id && v.Keep != p.b.id) {
			continue
		}
		keep, drop := p.a, p.b
		if v.Keep == p.b.id {
			keep, drop = drop, keep
		}
		if !drop.retirable {
			keep, drop = drop, keep
		}
		// An existing non-evidence link must never be silently changed into evidence.
		var conflict bool
		err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_links d JOIN memory_links k
          ON k.a=LEAST($1,CASE WHEN d.a=$2 THEN d.b ELSE d.a END)
         AND k.b=GREATEST($1,CASE WHEN d.a=$2 THEN d.b ELSE d.a END)
         WHERE (d.a=$2 OR d.b=$2) AND d.kind='evidence' AND k.kind<>'evidence')`, keep.id, drop.id).Scan(&conflict)
		if err != nil {
			return res, err
		}
		if conflict {
			continue
		}
		item := SweepItem{Keep: keep.id, Drop: drop.id, KeepText: keep.text, DropText: drop.text, Sim: p.sim, Verdict: "same"}
		if !dry {
			ok, err := s.mergeConclusion(ctx, keep.id, drop.id)
			if err != nil {
				return res, err
			}
			if !ok {
				continue
			}
			item.Applied = true
			res.Merged++
		}
		res.Items = append(res.Items, item)
	}
	if res.Merged > 0 {
		s.changed()
	}
	return res, nil
}

// A merge and its undo record commit together. Any non-evidence link, derived dependent,
// shared-bank placement or protected row prevents retirement rather than silently losing context.
func (s *Service) mergeConclusion(ctx context.Context, keep, drop int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	locked, err := tx.Query(ctx, `SELECT id FROM memory_facts WHERE id=ANY($1) ORDER BY id FOR UPDATE`, []int64{keep, drop})
	if err != nil {
		return false, err
	}
	for locked.Next() {
	}
	err = locked.Err()
	locked.Close()
	if err != nil {
		return false, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_facts k JOIN memory_facts d ON d.id=$2
 WHERE k.id=$1 AND k.kind='conclusion' AND d.kind='conclusion' AND k.bank_id=d.bank_id AND k.source=d.source AND k.tags=d.tags
 AND k.valid_to IS NULL AND d.valid_to IS NULL AND k.status='active' AND d.status='active' AND NOT d.pinned AND d.confirmation='unconfirmed'
 AND NOT EXISTS(SELECT 1 FROM memory_fact_banks WHERE fact_id=d.id)
 AND NOT EXISTS(SELECT 1 FROM memory_links l JOIN memory_facts other ON other.id=CASE WHEN l.a=d.id THEN l.b ELSE l.a END
 WHERE (l.a=d.id OR l.b=d.id) AND (l.kind<>'evidence' OR l.source<>'auto' OR other.kind<>'fact')))`, keep, drop).Scan(&same)
	if err != nil || !same {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT CASE WHEN a=$1 THEN b ELSE a END,weight,note FROM memory_links WHERE (a=$1 OR b=$1) AND kind='evidence'`, drop)
	if err != nil {
		return false, err
	}
	type ev struct {
		id     int64
		weight float32
		note   string
	}
	var evidence []ev
	for rows.Next() {
		var e ev
		if err = rows.Scan(&e.id, &e.weight, &e.note); err != nil {
			rows.Close()
			return false, err
		}
		evidence = append(evidence, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	op := conclusionMergeOp{Keep: keep, Drop: drop}
	source := fmt.Sprintf("conclusion-sweep:%d", drop)
	for _, e := range evidence {
		a, b := order(keep, e.id)
		var kind string
		err = tx.QueryRow(ctx, `SELECT kind FROM memory_links WHERE a=$1 AND b=$2`, a, b).Scan(&kind)
		if err == nil {
			if kind != "evidence" {
				return false, nil
			}
			continue
		}
		if err != pgx.ErrNoRows {
			return false, err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO memory_links(a,b,kind,weight,note,source) VALUES($1,$2,'evidence',$3,$4,$5) ON CONFLICT DO NOTHING`, a, b, e.weight, e.note, source)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return false, nil
		}
		op.Added = append(op.Added, e.id)
	}
	tag, err := tx.Exec(ctx, `UPDATE memory_facts SET valid_to=now(),superseded_by=$2 WHERE id=$1 AND valid_to IS NULL AND NOT pinned AND confirmation='unconfirmed'`, drop, keep)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, nil
	}
	data, err := json.Marshal(op)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_ops(kind,summary,payload) VALUES('conclusion_sweep',$1,$2)`, fmt.Sprintf("merged duplicate conclusion #%d into #%d", drop, keep), data)
	if err != nil {
		return false, err
	}
	a, b := order(keep, drop)
	_, err = tx.Exec(ctx, `INSERT INTO memory_sweep_pairs(a,b,verdict) VALUES($1,$2,'merged') ON CONFLICT DO NOTHING`, a, b)
	if err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) undoConclusionSweep(ctx context.Context, op conclusionMergeOp) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE memory_facts SET valid_to=NULL,superseded_by=NULL WHERE id=$1 AND superseded_by=$2`, op.Drop, op.Keep)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "conclusion changed since the merge; left untouched", nil
	}
	source := fmt.Sprintf("conclusion-sweep:%d", op.Drop)
	for _, id := range op.Added {
		a, b := order(op.Keep, id)
		if _, err = tx.Exec(ctx, `DELETE FROM memory_links WHERE a=$1 AND b=$2 AND kind='evidence' AND source=$3`, a, b, source); err != nil {
			return "", err
		}
	}
	a, b := order(op.Keep, op.Drop)
	if _, err = tx.Exec(ctx, `UPDATE memory_sweep_pairs SET verdict='undone' WHERE a=$1 AND b=$2`, a, b); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return "duplicate conclusion restored", nil
}
