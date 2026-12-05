package memory

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Bank routing — the deterministic half of bank assignment.
//
// Distillation and agents both name banks as free text, and the same topic returning with a
// slightly different name ("GLM", "GLM-5.3", "glm 5") forks one topic into several banks. The
// extraction prompt lists existing banks to discourage that, but a prompt can only ask;
// AutoMergeBanks and DedupeBanks exist as after-the-fact cleanup because it keeps happening
// anyway. This is prevention instead: before a fact creates a NEW project/domain bank, an
// existing bank that is plainly the same topic wins.
//
// Personal banks (user, profile:<agent>) pass through untouched: routing those is a semantic
// judgement about whose fact it is, which only the caller can make.
//
// The decision is three-tiered, cheap first:
//  1. name variants — the proposed name equals an existing bank's once case, punctuation and
//     spacing are folded. EnsureBank keys on the raw string, so even "GLM" vs "glm" forks a
//     bank today; this tier needs no model at all.
//  2. a clear content match — the fact's embedding sits at or above clearSnapCos from an
//     existing bank's centroid (recent facts, embedded by the same model as the new fact, so
//     switching embedding models cannot produce garbage similarities).
//  3. an ambiguous content match — between maybeSnapCos and clearSnapCos the embeddings alone
//     don't decide, so the fast model is asked once, and the verdict is remembered for the
//     name pair (a recurring variant like "glm 5.3" ≈ "GLM" never re-asks).
//
// Any failure returns the proposal unchanged: routing is an improvement, never a gate.

const (
	// clearSnapCos is the cosine at which a new fact's embedding and a bank centroid are the
	// same topic beyond reasonable doubt (near-paraphrase). Above it no model is consulted.
	clearSnapCos = 0.78
	// maybeSnapCos is the cosine at which a bank is similar enough to be worth asking about
	// but not similar enough to decide alone. Below it the proposed bank is simply new.
	maybeSnapCos = 0.55
	// centroidTTL is how long bank centroids are reused between stores: they move slowly, and
	// a merge or rename only makes them stale for a few minutes. Entries for banks that have
	// since disappeared are never looked up (callers match them against a fresh bank listing).
	centroidTTL = 10 * time.Minute
	// routeCandidates caps how many similar banks the confirmation call is asked to choose
	// among, keeping that prompt small.
	routeCandidates = 4
)

// routeConfirmPrompt asks the fast model to settle what embeddings alone cannot: whether a
// proposed bank name is really one more spelling of one existing bank's topic.
const routeConfirmPrompt = `You manage the memory banks of a personal assistant. You will be shown a bank name that is about to be created for a new fact, and one existing bank. Answer whether they cover the SAME real-world topic — different versions or variants of one product, model, project or subject count as the same; a genuinely different subject does not.
Answer JSON only: {"same":true} or {"same":false}`

// confirmRoute asks the fast model whether one candidate bank is the same topic as the proposed
// one. A failure answers false (the fact is stored as proposed): a routing confirmation that
// cannot run must not block or fail the store.
func (s *Service) confirmRoute(ctx context.Context, proposed, fact string, cand Bank) bool {
	candLine := cand.Label()
	if cand.Description != "" {
		candLine += " — " + cand.Description
	}
	var parsed struct {
		Same bool `json:"same"`
	}
	user := fmt.Sprintf("New bank: %q\nFact: %s\nExisting bank: %s", proposed, fact, candLine)
	if err := s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "memory_route", "fast"), routeConfirmPrompt, user, &parsed); err != nil {
		return false
	}
	return parsed.Same
}

// normBankName folds case, punctuation and spacing so "GLM-5.3", "glm 5.3" and "Glm_5_3"
// collide. Only letters and digits survive, in lower case.
func normBankName(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// routeBank decides where a fact really belongs when its caller proposes a project or domain
// bank. It returns the spec to store under, and from is the proposed spec when routing moved
// the fact to a different bank (so callers can leave an audit trail); "" means unchanged.
func (s *Service) routeBank(ctx context.Context, proposed, agent, factText string) (spec, from string) {
	kind, name, _, err := ParseSpec(proposed, agent)
	if err != nil || (kind != KindProject && kind != KindDomain) {
		return proposed, ""
	}
	banks, err := s.Banks(ctx)
	if err != nil {
		return proposed, ""
	}
	// tier 1: the same bank, written differently — canonical spelling, not a reroute
	want := normBankName(name)
	var candidates []Bank
	for _, b := range banks {
		if b.Kind != kind || b.Status != "active" {
			continue // personal banks and cross-kind banks are not candidates: an ongoing task
			// ("project:GLM research") and general knowledge ("domain:GLM") stay separate here;
			// AutoMergeBanks already knows how to marry the two kinds when both exist.
		}
		if normBankName(b.Name) == want {
			return b.Label(), ""
		}
		candidates = append(candidates, b)
	}
	if len(candidates) == 0 || strings.TrimSpace(factText) == "" {
		return proposed, ""
	}
	// tiers 2 and 3: content similarity. The embedding is computed here even though Store embeds
	// the same text again a moment later — only new project/domain bank names pay for it, and an
	// extraction call (a full model round trip) dwarfs one embedding either way.
	emb, model := s.embedOne(ctx, factText)
	vec := decodeVec(emb)
	if len(vec) == 0 || model == "" {
		return proposed, ""
	}
	centroids := s.bankCentroids(ctx, model)
	type scored struct {
		bank Bank
		sim  float64
	}
	var near []scored
	for _, b := range candidates {
		c, ok := centroids[b.ID]
		if !ok {
			continue
		}
		if sim := Dot(vec, c); sim >= maybeSnapCos {
			near = append(near, scored{bank: b, sim: sim})
		}
	}
	if len(near) == 0 {
		return proposed, ""
	}
	// tier 2: a clear match needs no second opinion
	for _, n := range near {
		if n.sim >= clearSnapCos {
			return n.bank.Label(), proposed
		}
	} // tier 3: ask once, remember the answer for this name pair
	if s.llm.RoleRef(ctx, "fast") == "" {
		return proposed, "" // no fast model configured: never guess past the embeddings
	}
	// best-first, capped: the confirmation reads them as choices
	for i := 1; i < len(near); i++ {
		for j := i; j > 0 && near[j].sim > near[j-1].sim; j-- {
			near[j], near[j-1] = near[j-1], near[j]
		}
	}
	if len(near) > routeCandidates {
		near = near[:routeCandidates]
	}
	for _, n := range near {
		key := want + "\x00" + n.bank.Label()
		s.routeMu.Lock()
		verdict, asked := s.routeVerdicts[key]
		s.routeMu.Unlock()
		if asked {
			if verdict {
				return n.bank.Label(), proposed
			}
			continue
		}
		same := s.confirmRoute(ctx, name, factText, n.bank)
		s.routeMu.Lock()
		s.routeVerdicts[key] = same
		s.routeMu.Unlock()
		if same {
			return n.bank.Label(), proposed
		}
	}
	return proposed, ""
}

// bankCentroids averages each active project/domain bank's recent fact embeddings into one
// normalized vector per bank, considering only facts embedded by the given model. Cached for
// centroidTTL; see the constant for why staleness is harmless.
func (s *Service) bankCentroids(ctx context.Context, model string) map[int64][]float32 {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	if s.routeCentroids != nil && s.routeCentroidsModel == model && time.Since(s.routeCentroidsAt) < centroidTTL {
		return s.routeCentroids
	}
	rows, err := s.db.Query(ctx, `SELECT b.id, f.embedding FROM memory_banks b
		JOIN LATERAL (SELECT embedding FROM memory_facts WHERE bank_id=b.id AND valid_to IS NULL AND embedding IS NOT NULL AND embed_model=$1 ORDER BY id DESC LIMIT 100) f ON true
		WHERE b.status='active' AND b.kind IN ('project','domain')`, model)
	if err != nil {
		return map[int64][]float32{}
	}
	defer rows.Close()
	out := map[int64][]float32{}
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			continue
		}
		v := decodeVec(raw)
		if len(v) == 0 {
			continue
		}
		c := out[id]
		if c == nil {
			c = make([]float32, len(v))
			out[id] = c
		}
		for i, x := range v {
			c[i] += x
		}
	}
	for id, c := range out {
		out[id] = normalize(c)
	}
	s.routeCentroids, s.routeCentroidsAt, s.routeCentroidsModel = out, time.Now(), model
	return out
}

// storeRouted routes a fact's bank proposal and stores it, leaving an audit trail when routing
// moved the fact to a different bank than proposed — visible on the Memory page like any other
// move, so a wrong snap can be spotted and undone.
func (s *Service) storeRouted(ctx context.Context, r StoreReq) (*StoreResult, error) {
	spec, from := s.routeBank(ctx, r.Bank, r.Agent, r.Text)
	if from != "" {
		r.Bank = spec
	}
	res, err := s.Store(ctx, r)
	if err == nil && from != "" && res != nil && !res.Duplicate {
		_, _ = s.db.Exec(ctx, `INSERT INTO memory_audit(actor,action,fact_id,detail) VALUES('system','move',$1,$2)`,
			res.Fact.ID, fmt.Sprintf("routed at store: proposed %s, filed in %s", from, spec))
	}
	return res, err
}
