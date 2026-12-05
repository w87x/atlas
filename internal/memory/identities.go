package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Global entity identity — the same real-world thing extracted in two banks used to become two
// entities (UNIQUE (bank_id, name), per-bank extraction, per-bank dedupe): "GLM-5.3" the model
// in domain:LLM models and "GLM 5.3" the choice in project:Workstation were unrelated rows. The
// memory_entities.ident column now points a member at its canonical row (COALESCE(ident, id) is
// the identity group), and this file keeps the groups true:
//
//   - LinkGlobalEntities is the deterministic pass: same normalized name and kind in more than
//     one bank (or a case-variant within one bank) is the same thing beyond reasonable doubt, no
//     model involved. Same-bank duplicates are merged outright (mergeEntity); cross-bank ones
//     are identity-linked, keeping each bank's own graph intact for its bank-scoped views.
//   - AutoLinkIdentities is the model pass for what names alone cannot decide: "GLM-5.3" here,
//     "GLM 5.3" there. It mirrors AutoMergeBanks — suggest groups with the fast model, apply
//     them, log them — and runs only when extraction produced something new.
//   - upsertEntity inherits an existing identity at write time, so a recurring name joins its
//     group immediately instead of waiting for the next maintenance pass.

// normEntityName folds case, punctuation and spacing so "GLM-5.3", "GLM 5.3" and "glm_5_3"
// collide — the same rule as bank routing's normBankName.
func normEntityName(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// identityIDs returns the entity and every cross-bank sibling identity-linked to it.
func (s *Service) identityIDs(ctx context.Context, id int64) []int64 {
	ids := []int64{id}
	rows, err := s.db.Query(ctx, `WITH g AS (SELECT COALESCE(ident,id) AS grp FROM memory_entities WHERE id=$1)
		SELECT id FROM memory_entities, g WHERE COALESCE(ident,id)=g.grp AND id<>$1`, id)
	if err != nil {
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var x int64
		if rows.Scan(&x) == nil {
			ids = append(ids, x)
		}
	}
	return ids
}

type entityRow struct {
	id       int64
	bankID   int64
	kind     string
	name     string
	mentions int
	ident    *int64
}

// root is the identity group the row belongs to: the canonical it points at, or itself.
func (e entityRow) root() int64 {
	if e.ident != nil {
		return *e.ident
	}
	return e.id
}

// LinkGlobalEntities runs the deterministic identity pass: entities with the same normalized
// name and kind in more than one bank are linked to one canonical row (most mentions wins, ties
// go to the oldest); case-variants within one bank are merged outright. Returns how many rows
// were linked or merged. Idempotent: re-running finds the same groups already formed and stops.
func (s *Service) LinkGlobalEntities(ctx context.Context) (int, error) {
	rows, err := s.db.Query(ctx, `SELECT id,bank_id,kind,name,mentions,ident FROM memory_entities ORDER BY id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var all []entityRow
	for rows.Next() {
		var e entityRow
		if rows.Scan(&e.id, &e.bankID, &e.kind, &e.name, &e.mentions, &e.ident) == nil {
			all = append(all, e)
		}
	}
	// group by normalized name+kind — the key that means "the same named thing"
	type groupKey struct {
		name string
		kind string
	}
	groups := map[groupKey][]entityRow{}
	var keys []groupKey
	for _, e := range all {
		k := groupKey{normEntityName(e.name), e.kind}
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], e)
	}
	linked := 0
	for _, k := range keys {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		// already one identity (every member shares a root and the root is among them): done
		roots := map[int64]bool{}
		for _, e := range g {
			roots[e.root()] = true
		}
		if len(roots) == 1 {
			continue
		}
		// fold same-bank duplicates into that bank's best row first, so each bank contributes
		// at most one row to the identity group
		byBank := map[int64][]entityRow{}
		for _, e := range g {
			byBank[e.bankID] = append(byBank[e.bankID], e)
		}
		var members []entityRow
		for _, rs := range byBank {
			best := rs[0]
			for _, e := range rs[1:] {
				if e.mentions > best.mentions {
					best = e
				}
			}
			for _, e := range rs {
				if e.id != best.id {
					if err := s.mergeEntity(ctx, best.id, e.id, e.name); err == nil {
						linked++
					}
				}
			}
			members = append(members, best)
		}
		if len(members) < 2 {
			continue
		}
		// canonical: most mentions, ties to the oldest
		sort.Slice(members, func(i, j int) bool {
			if members[i].mentions != members[j].mentions {
				return members[i].mentions > members[j].mentions
			}
			return members[i].id < members[j].id
		})
		for _, m := range members[1:] {
			if _, err := s.db.Exec(ctx, `UPDATE memory_entities SET ident=$2 WHERE id=$1 AND (ident IS DISTINCT FROM $2)`, m.id, members[0].id); err == nil {
				linked++
			}
		}
	}
	if linked > 0 {
		s.changed()
	}
	return linked, nil
}

// IdentityGroup is a model-suggested group of cross-bank entities that are the same real-world
// thing under different names — applied by AutoLinkIdentities.
type IdentityGroup struct {
	IDs IDs `json:"ids"`
}

// suggestIdentityGroups asks the fast model which unlinked entities across banks are the same
// real thing under different names. Invented ids and groups under 2 members are dropped.
func (s *Service) suggestIdentityGroups(ctx context.Context) ([]IdentityGroup, error) {
	if s.llm.RoleRef(ctx, "fast") == "" {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT e.id, e.name, e.kind, b.kind, b.name, e.mentions FROM memory_entities e
		JOIN memory_banks b ON b.id=e.bank_id WHERE e.ident IS NULL ORDER BY e.mentions DESC LIMIT 120`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	valid := map[int64]bool{}
	var sb strings.Builder
	n := 0
	for rows.Next() {
		var id, mentions int64
		var name, kind, bkind, bname string
		if rows.Scan(&id, &name, &kind, &bkind, &bname, &mentions) != nil {
			continue
		}
		valid[id] = true
		fmt.Fprintf(&sb, "%d: %s (%s, %s:%s, %d mentions)\n", id, name, kind, bkind, bname, mentions)
		n++
	}
	if n < 2 {
		return nil, nil
	}
	var parsed struct {
		Groups []IdentityGroup `json:"groups"`
	}
	prompt := `You manage the entity list of a personal assistant's memory. Entities were extracted per bank, so the same real-world thing can appear more than once under different names (e.g. "GLM-5.3" in one bank and "GLM 5.3" in another). Below are entities not yet linked to any identity, with their bank.

Group entities that are clearly the SAME real-world thing across banks. Do NOT group entities that are merely similar or related but different things (a person and their company, a product and its maker, a show and its season). Only groups of 2 or more; most entities stand alone.
Answer JSON only: {"groups":[{"ids":[1,2]}]}`
	if err := s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "entity_identity", "fast"), prompt, sb.String(), &parsed); err != nil {
		return nil, err
	}
	var out []IdentityGroup
	for _, g := range parsed.Groups {
		if len(g.IDs) < 2 {
			continue
		}
		ok := true
		for _, id := range g.IDs {
			if !valid[id] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, g)
		}
	}
	return out, nil
}

// AutoLinkIdentities applies model-suggested cross-bank identity groups (see
// suggestIdentityGroups): the most-mentioned member becomes the canonical, the rest point at
// it. Returns the applied groups so the caller can log them.
func (s *Service) AutoLinkIdentities(ctx context.Context) ([]IdentityGroup, error) {
	groups, err := s.suggestIdentityGroups(ctx)
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	var applied []IdentityGroup
	for _, g := range groups {
		var rows []entityRow
		complete := true
		for _, id := range g.IDs {
			var e entityRow
			if err := s.db.QueryRow(ctx, `SELECT id,bank_id,kind,name,mentions FROM memory_entities WHERE id=$1`, id).
				Scan(&e.id, &e.bankID, &e.kind, &e.name, &e.mentions); err != nil {
				complete = false
				break
			}
			rows = append(rows, e)
		}
		if !complete || len(rows) < 2 {
			continue
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].mentions != rows[j].mentions {
				return rows[i].mentions > rows[j].mentions
			}
			return rows[i].id < rows[j].id
		})
		for _, m := range rows[1:] {
			if _, err := s.db.Exec(ctx, `UPDATE memory_entities SET ident=$2 WHERE id=$1`, m.id, rows[0].id); err != nil {
				continue
			}
		}
		applied = append(applied, g)
	}
	if len(applied) > 0 {
		s.changed()
	}
	return applied, nil
}

// RelatedByIdentity returns facts that mention the identity siblings of the entities the given
// facts mention — the cross-bank recall that plain similarity search misses, because the
// sibling bank's facts share neither wording nor bank with the query. Capped, newest first.
func (s *Service) RelatedByIdentity(ctx context.Context, factIDs []int64, exclude map[int64]bool, limit int) []Fact {
	if len(factIDs) == 0 || limit <= 0 {
		return nil
	}
	rows, err := s.db.Query(ctx, `WITH ents AS (
			SELECT DISTINCT COALESCE(e.ident, e.id) AS grp FROM memory_entity_mentions m
			JOIN memory_entities e ON e.id=m.entity_id WHERE m.fact_id = ANY($1))
		SELECT f.id FROM memory_entity_mentions m
		JOIN memory_entities e ON e.id=m.entity_id
		JOIN ents ON COALESCE(e.ident, e.id)=ents.grp
		JOIN memory_facts f ON f.id=m.fact_id
		WHERE f.valid_to IS NULL AND NOT (f.id = ANY($1))
		ORDER BY f.id DESC LIMIT $2`, factIDs, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil || exclude[id] {
			continue
		}
		if f, err := s.GetFact(ctx, id); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// EntityLookup finds an entity by name (or alias) across every bank and returns its identity:
// the canonical name, kind, and every fact mentioning any member of its identity group. This is
// the agent-facing "what do I know about X" across banks — entity extraction's payoff.
func (s *Service) EntityLookup(ctx context.Context, name string) (canonical string, kind string, facts []Fact, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", nil, fmt.Errorf("empty entity name")
	}
	var id int64
	if err := s.db.QueryRow(ctx, `SELECT id FROM memory_entities WHERE lower(name)=lower($1) ORDER BY mentions DESC LIMIT 1`, name).Scan(&id); err != nil {
		if err := s.db.QueryRow(ctx, `SELECT id FROM memory_entities WHERE $1=ANY(aliases) ORDER BY mentions DESC LIMIT 1`, name).Scan(&id); err != nil {
			return "", "", nil, fmt.Errorf("no entity named %q in memory", name)
		}
	}
	// whichever member matched, the group's canonical is what we report (ident points at it)
	if err := s.db.QueryRow(ctx, `SELECT COALESCE(ident,id) FROM memory_entities WHERE id=$1`, id).Scan(&id); err != nil {
		return "", "", nil, err
	}
	if err := s.db.QueryRow(ctx, `SELECT name, kind FROM memory_entities WHERE id=$1`, id).Scan(&canonical, &kind); err != nil {
		return "", "", nil, err
	}
	// EntityFacts is identity-aware: one call already covers every member of the group
	facts, err = s.EntityFacts(ctx, id)
	if err != nil {
		return "", "", nil, err
	}
	return canonical, kind, facts, nil
}
