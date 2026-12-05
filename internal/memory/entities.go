package memory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Entities turns facts into a second, coarser graph: named things (people, organisations, products,
// places, events, concepts) and typed relations between them, so "what do I know about X" or "how are X
// and Y related" can be answered without re-reading every fact that happens to mention them. This mirrors
// Reflect's shape closely (an LLM pass over a bank's new facts, watermarked so it only looks at what
// changed) but produces a different kind of node: an entity is a thing, not a belief.
const (
	maxEntityFacts = 60
	maxEntityItems = 12 // entities or relations per pass, so one bad reply cannot flood the graph
)

var entityKinds = map[string]bool{
	"entity": true, "person": true, "organization": true, "product": true, "place": true, "event": true, "concept": true,
}

var entityLinkKinds = map[string]bool{"related": true, "temporal": true, "semantic": true}

const entityPrompt = `You extract entities and relations from an assistant's memory facts, for a knowledge graph.

An entity is a specific, named, concrete thing: a person, an organisation, a product, a place, an event or a durable concept — not a generic noun, not the user themself (the user is implicit, do not create an entity for "the user" or "I"). Reuse an EXISTING ENTITY's exact name when a fact refers to the same thing; do not create a near-duplicate with slightly different wording.

For every entity give: "name" (canonical, short), "kind" (person|organization|product|place|event|concept|entity if unsure), "facts" (ids of facts that mention it).
For every relation give: "a" and "b" (entity names, must be among the entities you listed or already existing), "kind" (temporal: happens before/after/during; semantic: is-a/part-of/owns/works-at/located-in; related: anything else), "label" (a short human-readable phrase, e.g. "works at", "released on", "located in"), "facts" (ids that evidence it).

Rules: never invent facts not grounded in the text; skip trivial or vague entities; at most 12 entities and 12 relations; if nothing qualifies return empty lists.
Answer JSON only: {"entities":[{"name":"...","kind":"...","facts":[1]}],"relations":[{"a":"...","b":"...","kind":"related","label":"...","facts":[1]}]}`

type EntityExtractResult struct {
	Bank       string `json:"bank"`
	Considered int    `json:"considered"`
	Entities   int    `json:"entities"`
	Relations  int    `json:"relations"`
	Merged     int    `json:"merged,omitempty"` // near-duplicate entities folded together this pass, see dedupeEntities
	Skipped    string `json:"skipped,omitempty"`
}

func (r EntityExtractResult) String() string {
	if r.Skipped != "" {
		return fmt.Sprintf("%s: skipped (%s)", r.Bank, r.Skipped)
	}
	s := fmt.Sprintf("%s: %d entities, %d relations (from %d facts)", r.Bank, r.Entities, r.Relations, r.Considered)
	if r.Merged > 0 {
		s += fmt.Sprintf(", %d merged", r.Merged)
	}
	return s
}

// The same entity tends to accumulate near-duplicates over many separate extraction passes: the model sees only a
// flat name list each time ("Euphoria" one pass, "Euphoria Season 3" the next), and "reuse the exact existing name"
// is advice, not a constraint. dedupeEntities folds them back together — canonical name kept as one of the
// duplicates' own wording, the rest recorded as aliases (memory_entities.aliases, otherwise unused) so nothing
// written under an old name goes unmatched later.
const entityDedupPrompt = `You clean up a knowledge graph's entity list: find names that refer to the SAME real-world thing, written differently across separate extraction passes (e.g. "Euphoria" and "Euphoria Season 3", "OpenAI" and "Open AI").

For each group, "keep" is the id of the clearest, most complete/canonical name; "drop" lists the other ids that are the same thing. Never group two names that are merely related or similar-sounding but are actually different things (a show and its sequel, a person and their company). At most 8 groups. If nothing is a clear duplicate, return an empty list.
Answer JSON only: {"merges":[{"keep":1,"drop":[2,3]}]}`

const maxEntityDedupeGroups = 8

// dedupeEntities looks at every live entity in a bank and merges clear near-duplicates: the survivor's mentions,
// links and evidence absorb the dropped ones', its aliases record their names, and it is deleted. Returns how many
// were merged away.
func (s *Service) dedupeEntities(ctx context.Context, bankID int64) int {
	rows, err := s.db.Query(ctx, `SELECT id, name, kind, mentions FROM memory_entities WHERE bank_id=$1 ORDER BY mentions DESC LIMIT 200`, bankID)
	if err != nil {
		return 0
	}
	type er struct {
		id       int64
		name     string
		kind     string
		mentions int
	}
	var ents []er
	byID := map[int64]*er{}
	for rows.Next() {
		var e er
		if rows.Scan(&e.id, &e.name, &e.kind, &e.mentions) == nil {
			ents = append(ents, e)
		}
	}
	rows.Close()
	if len(ents) < 2 {
		return 0
	}
	for i := range ents {
		byID[ents[i].id] = &ents[i]
	}
	var sb strings.Builder
	for _, e := range ents {
		fmt.Fprintf(&sb, "%d: %s (%s, %d mentions)\n", e.id, e.name, e.kind, e.mentions)
	}
	var parsed struct {
		Merges []struct {
			Keep int64 `json:"keep"`
			Drop IDs   `json:"drop"`
		} `json:"merges"`
	}
	if err := s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "entities", "fast"), entityDedupPrompt, sb.String(), &parsed); err != nil {
		return 0
	}
	if len(parsed.Merges) > maxEntityDedupeGroups {
		parsed.Merges = parsed.Merges[:maxEntityDedupeGroups]
	}
	merged := 0
	dropped := map[int64]bool{} // an id already folded away this pass cannot also be a keep or dropped again
	for _, m := range parsed.Merges {
		keep, ok := byID[m.Keep]
		if !ok || dropped[m.Keep] {
			continue
		}
		for _, did := range m.Drop {
			dup, ok := byID[did]
			if !ok || did == m.Keep || dropped[did] || jaccard(strings.ToLower(dup.name), strings.ToLower(keep.name)) < 0.2 {
				continue
			}
			if s.mergeEntity(ctx, keep.id, dup.id, dup.name) == nil {
				dropped[did] = true
				merged++
			}
		}
	}
	return merged
}

// mergeEntity folds dupID into keepID: mentions, links and evidence move over, dupName is recorded as an alias
// (if new), and dupID is deleted (cascading its now-superseded rows).
func (s *Service) mergeEntity(ctx context.Context, keepID, dupID int64, dupName string) error {
	if keepID == dupID {
		return errors.New("cannot merge an entity into itself")
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO memory_entity_mentions(entity_id,fact_id) SELECT $1,fact_id FROM memory_entity_mentions WHERE entity_id=$2 ON CONFLICT DO NOTHING`, keepID, dupID); err != nil {
		return err
	}
	rows, err := s.db.Query(ctx, `SELECT CASE WHEN a=$1 THEN b ELSE a END, kind, label, weight, source FROM memory_entity_links WHERE (a=$1 OR b=$1) AND valid_to IS NULL`, dupID)
	if err != nil {
		return err
	}
	type lk struct {
		other            int64
		kind, label, src string
		weight           float64
	}
	var links []lk
	for rows.Next() {
		var l lk
		if rows.Scan(&l.other, &l.kind, &l.label, &l.weight, &l.src) == nil {
			links = append(links, l)
		}
	}
	rows.Close()
	for _, l := range links {
		if l.other == keepID {
			continue // dup and keep were linked to each other: redundant once merged
		}
		a, b := order(keepID, l.other)
		_, _ = s.db.Exec(ctx, `INSERT INTO memory_entity_links(a,b,kind,label,weight,source) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (a,b) DO NOTHING`,
			a, b, l.kind, l.label, l.weight, l.src)
	}
	_, err = s.db.Exec(ctx, `UPDATE memory_entities SET mentions=mentions+(SELECT mentions FROM memory_entities WHERE id=$2),
		aliases=CASE WHEN $3=ANY(aliases) OR $3=name THEN aliases ELSE array_append(aliases,$3) END,
		first_seen=LEAST(first_seen,(SELECT first_seen FROM memory_entities WHERE id=$2)),
		last_seen=GREATEST(last_seen,(SELECT last_seen FROM memory_entities WHERE id=$2))
		WHERE id=$1`, keepID, dupID, dupName)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM memory_entities WHERE id=$1`, dupID)
	return err
}

// ExtractEntities looks at a bank's facts created since the last pass (or all of them, with force) and
// extracts entities and relations. Idempotent: re-running finds the same entities by name and simply
// adds new mentions/evidence rather than duplicating them.
func (s *Service) ExtractEntities(ctx context.Context, bankID int64, force bool) (EntityExtractResult, error) {
	var res EntityExtractResult
	var b Bank
	var since *time.Time
	if err := s.db.QueryRow(ctx, `SELECT id,kind,name,owner,description,status,created_at,entities_at FROM memory_banks WHERE id=$1`, bankID).
		Scan(&b.ID, &b.Kind, &b.Name, &b.Owner, &b.Description, &b.Status, &b.CreatedAt, &since); err != nil {
		return res, errors.New("memory bank not found")
	}
	res.Bank = b.Label()
	if s.llm.RoleRef(ctx, "fast") == "" {
		res.Skipped = "no fast model configured"
		return res, nil
	}

	q := `SELECT id,text FROM memory_facts WHERE bank_id=$1 AND kind='fact' AND valid_to IS NULL AND status<>'proposed'`
	args := []any{bankID}
	if !force && since != nil {
		q += ` AND created_at > $2`
		args = append(args, *since)
	}
	q += ` ORDER BY id DESC LIMIT ` + fmt.Sprint(maxEntityFacts)
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return res, err
	}
	type fr struct {
		id   int64
		text string
	}
	var facts []fr
	byID := map[int64]bool{}
	for rows.Next() {
		var f fr
		if rows.Scan(&f.id, &f.text) == nil {
			facts = append(facts, f)
			byID[f.id] = true
		}
	}
	rows.Close()
	res.Considered = len(facts)
	if len(facts) == 0 {
		res.Skipped = "no new facts"
		return res, nil
	}

	existing, err := s.entityNames(ctx, bankID)
	if err != nil {
		return res, err
	}

	var sb strings.Builder
	sb.WriteString("FACTS:\n")
	for _, f := range facts {
		fmt.Fprintf(&sb, "%d: %s\n", f.id, f.text)
	}
	sb.WriteString("\nEXISTING ENTITIES:\n")
	if len(existing) == 0 {
		sb.WriteString("(none yet)\n")
	} else {
		sb.WriteString(strings.Join(existing, ", ") + "\n")
	}
	var parsed struct {
		Entities []struct {
			Name  string `json:"name"`
			Kind  string `json:"kind"`
			Facts IDs    `json:"facts"`
		} `json:"entities"`
		Relations []struct {
			A     string `json:"a"`
			B     string `json:"b"`
			Kind  string `json:"kind"`
			Label string `json:"label"`
			Facts IDs    `json:"facts"`
		} `json:"relations"`
	}
	if err := s.llm.CompleteJSON(ctx, s.llm.ActionRef(ctx, "entities", "fast"), entityPrompt, s.guidance(ctx)+"Bank: "+b.Label()+"\n\n"+sb.String(), &parsed); err != nil {
		return res, fmt.Errorf("entity extraction: %w", err)
	}
	if len(parsed.Entities) > maxEntityItems {
		parsed.Entities = parsed.Entities[:maxEntityItems]
	}
	if len(parsed.Relations) > maxEntityItems {
		parsed.Relations = parsed.Relations[:maxEntityItems]
	}

	byName := map[string]int64{}
	for _, e := range parsed.Entities {
		name := strings.TrimSpace(e.Name)
		if name == "" || strings.EqualFold(name, "user") || strings.EqualFold(name, "the user") {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(e.Kind))
		if !entityKinds[kind] {
			kind = "entity"
		}
		ev := validEvidence(e.Facts, byID)
		id, isNew, err := s.upsertEntity(ctx, bankID, name, kind, len(ev))
		if err != nil {
			continue
		}
		byName[strings.ToLower(name)] = id
		if isNew {
			res.Entities++
		}
		for _, fid := range ev {
			_, _ = s.db.Exec(ctx, `INSERT INTO memory_entity_mentions(entity_id,fact_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, id, fid)
		}
	}
	// a relation may reference an entity that already existed before this pass (not just one just created)
	resolve := func(name string) (int64, bool) {
		if id, ok := byName[strings.ToLower(strings.TrimSpace(name))]; ok {
			return id, true
		}
		var id int64
		if err := s.db.QueryRow(ctx, `SELECT id FROM memory_entities WHERE bank_id=$1 AND lower(name)=lower($2)`, bankID, strings.TrimSpace(name)).Scan(&id); err == nil {
			return id, true
		}
		return 0, false
	}
	for _, rl := range parsed.Relations {
		aID, aok := resolve(rl.A)
		bID, bok := resolve(rl.B)
		if !aok || !bok || aID == bID {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(rl.Kind))
		if !entityLinkKinds[kind] {
			kind = "related"
		}
		if s.linkEntities(ctx, aID, bID, kind, strings.TrimSpace(rl.Label), "auto", 0.6) == nil {
			res.Relations++
		}
	}
	res.Merged = s.dedupeEntities(ctx, bankID)
	_, _ = s.db.Exec(ctx, `UPDATE memory_banks SET entities_at=now() WHERE id=$1`, bankID)
	if res.Entities+res.Relations+res.Merged > 0 {
		s.changed()
	}
	return res, nil
}

func (s *Service) entityNames(ctx context.Context, bankID int64) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT name FROM memory_entities WHERE bank_id=$1 ORDER BY mentions DESC LIMIT 200`, bankID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// upsertEntity finds or creates an entity by (bank, name) and bumps its mention stats; isNew reports
// whether this call created it.
func (s *Service) upsertEntity(ctx context.Context, bankID int64, name, kind string, mentionDelta int) (id int64, isNew bool, err error) {
	err = s.db.QueryRow(ctx, `INSERT INTO memory_entities(bank_id,kind,name,mentions,last_seen) VALUES($1,$2,$3,$4,now())
		ON CONFLICT (bank_id,name) DO UPDATE SET
			kind=CASE WHEN memory_entities.kind='entity' THEN EXCLUDED.kind ELSE memory_entities.kind END,
			mentions=memory_entities.mentions+EXCLUDED.mentions, last_seen=now()
		RETURNING id, (xmax=0)`, bankID, kind, name, mentionDelta).Scan(&id, &isNew)
	if err != nil || !isNew {
		return id, isNew, err
	}
	// identity inheritance (identities.go): a new entity with the same name and kind as one in
	// another bank joins that identity immediately, instead of waiting for the next LinkGlobalEntities
	// pass — extraction cannot see other banks' entities, so without this the same recurring name
	// starts a second group every time it lands in a new bank.
	var root int64
	if err := s.db.QueryRow(ctx, `SELECT COALESCE(e.ident,e.id) FROM memory_entities e
		WHERE e.id<>$1 AND e.bank_id<>$2 AND lower(e.name)=lower($3) AND (e.kind=$4 OR e.kind='entity' OR $4='entity')
		ORDER BY e.mentions DESC LIMIT 1`, id, bankID, name, kind).Scan(&root); err == nil && root != id {
		_, _ = s.db.Exec(ctx, `UPDATE memory_entities SET ident=$2 WHERE id=$1`, id, root)
	}
	return id, isNew, err
}

// linkEntities creates or strengthens the relation between two entities (undirected, a<b, one live edge per
// pair — mirrors Link for facts). If the pair already carries a different relation, the old one is archived
// to memory_entity_link_history (valid_to set) rather than silently overwritten, and the new one starts a
// fresh validity window — so "how did this relation change over time" stays answerable. If a "semantic"
// relation (works-at, part-of, owns, located-in, ...) newly connects entity a to a different counterpart
// under the same label, any other CURRENT edge of a sharing that label is treated as superseded (a person
// can work at only one employer at a time) and is closed off too.
func (s *Service) linkEntities(ctx context.Context, a, b int64, kind, label, by string, weight float64) error {
	if a == b {
		return errors.New("an entity cannot be linked to itself")
	}
	a, b = order(a, b)

	var curLabel string
	var found bool
	err := s.db.QueryRow(ctx, `SELECT label FROM memory_entity_links WHERE a=$1 AND b=$2 AND valid_to IS NULL`, a, b).Scan(&curLabel)
	switch {
	case err == nil:
		found = true
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return err
	}

	sameRelation := found && strings.EqualFold(strings.TrimSpace(curLabel), strings.TrimSpace(label))
	if found && !sameRelation && strings.TrimSpace(label) != "" {
		// the pair's relation changed (not merely re-observed): archive the old state, start a new window.
		if _, err := s.db.Exec(ctx, `INSERT INTO memory_entity_link_history(a,b,kind,label,weight,source,valid_from,valid_to,invalidated_by)
			SELECT a,b,kind,label,weight,source,valid_from,now(),'replaced' FROM memory_entity_links WHERE a=$1 AND b=$2 AND valid_to IS NULL`, a, b); err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx, `UPDATE memory_entity_links SET valid_to=now(), invalidated_by='replaced' WHERE a=$1 AND b=$2 AND valid_to IS NULL`, a, b); err != nil {
			return err
		}
		found = false
	}

	if kind == "semantic" && strings.TrimSpace(label) != "" {
		if err := s.invalidateExclusiveEdges(ctx, a, b, label); err != nil {
			return err
		}
	}

	if !found {
		_, err = s.db.Exec(ctx, `INSERT INTO memory_entity_links(a,b,kind,label,weight,source,valid_from,valid_to,invalidated_by)
			VALUES($1,$2,$3,$4,$5,$6,now(),NULL,'')
			ON CONFLICT (a,b) DO UPDATE SET kind=EXCLUDED.kind, label=EXCLUDED.label, source=EXCLUDED.source,
				weight=LEAST(1,GREATEST(memory_entity_links.weight, EXCLUDED.weight)+0.05), valid_from=now(), valid_to=NULL, invalidated_by=''`,
			a, b, kind, label, float32(weight), by)
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE memory_entity_links SET source=$3, weight=LEAST(1,GREATEST(weight,$4)+0.05) WHERE a=$1 AND b=$2 AND valid_to IS NULL`,
		a, b, by, float32(weight))
	return err
}

// invalidateExclusiveEdges closes off any other CURRENT semantic edge that shares entity a (or b) and the
// same normalised label but points at a different counterpart — the newly asserted relation replaces it
// (e.g. the user's "works at" moves from one employer to another). Archived, not deleted.
func (s *Service) invalidateExclusiveEdges(ctx context.Context, a, b int64, label string) error {
	rows, err := s.db.Query(ctx, `SELECT a,b FROM memory_entity_links
		WHERE valid_to IS NULL AND lower(label)=lower($3) AND (a=$1 OR b=$1 OR a=$2 OR b=$2) AND NOT (a=$1 AND b=$2)`,
		a, b, strings.TrimSpace(label))
	if err != nil {
		return err
	}
	type pair struct{ a, b int64 }
	var stale []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.a, &p.b) == nil {
			stale = append(stale, p)
		}
	}
	rows.Close()
	for _, p := range stale {
		// only the shared endpoint makes it exclusive: (a,b) and (p.a,p.b) must overlap in the entity whose
		// relation is being replaced, which the WHERE clause above already guarantees.
		if _, err := s.db.Exec(ctx, `INSERT INTO memory_entity_link_history(a,b,kind,label,weight,source,valid_from,valid_to,invalidated_by)
			SELECT a,b,kind,label,weight,source,valid_from,now(),'contradicted' FROM memory_entity_links WHERE a=$1 AND b=$2 AND valid_to IS NULL`, p.a, p.b); err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx, `UPDATE memory_entity_links SET valid_to=now(), invalidated_by='contradicted' WHERE a=$1 AND b=$2 AND valid_to IS NULL`, p.a, p.b); err != nil {
			return err
		}
	}
	return nil
}

// EntityLinkHistory returns the past validity windows of the relation between two entities, oldest first —
// "how did this relationship change over time".
type EntityLinkState struct {
	Kind          string     `json:"kind"`
	Label         string     `json:"label"`
	Source        string     `json:"source"`
	ValidFrom     time.Time  `json:"valid_from"`
	ValidTo       *time.Time `json:"valid_to,omitempty"`
	InvalidatedBy string     `json:"invalidated_by,omitempty"`
}

func (s *Service) EntityLinkHistory(ctx context.Context, a, b int64) ([]EntityLinkState, error) {
	a, b = order(a, b)
	rows, err := s.db.Query(ctx, `SELECT kind,label,source,valid_from,valid_to,invalidated_by FROM memory_entity_link_history WHERE a=$1 AND b=$2
		UNION ALL
		SELECT kind,label,source,valid_from,valid_to,invalidated_by FROM memory_entity_links WHERE a=$1 AND b=$2 AND valid_to IS NULL
		ORDER BY valid_from`, a, b)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EntityLinkState{}
	for rows.Next() {
		var st EntityLinkState
		if err := rows.Scan(&st.Kind, &st.Label, &st.Source, &st.ValidFrom, &st.ValidTo, &st.InvalidatedBy); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// EntityGraph describes the entity graph for the Memory page, alongside the fact graph.
type EntityNode struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Mentions int       `json:"mentions"`
	LastSeen time.Time `json:"last_seen"`
}

type EntityEdge struct {
	A             int64      `json:"a"`
	B             int64      `json:"b"`
	Kind          string     `json:"kind"`
	Label         string     `json:"label"`
	Weight        float64    `json:"weight"`
	ValidFrom     time.Time  `json:"valid_from"`
	ValidTo       *time.Time `json:"valid_to,omitempty"`
	Retired       bool       `json:"retired,omitempty"`
	InvalidatedBy string     `json:"invalidated_by,omitempty"`
}

type EntityGraphResult struct {
	Nodes []EntityNode `json:"nodes"`
	Edges []EntityEdge `json:"edges"`
	More  int          `json:"more"`
}

// EntityGraph returns up to limit entities (by bank, or every bank when bankID is 0) with the relations
// between them. Only currently-valid relations are included unless history is set, in which case closed-off
// (superseded/contradicted) edges are included too, marked Retired — same convention as Graph's fact history.
func (s *Service) EntityGraph(ctx context.Context, bankID int64, history bool, limit int) (*EntityGraphResult, error) {
	if limit <= 0 || limit > 300 {
		limit = 150
	}
	g := &EntityGraphResult{Nodes: []EntityNode{}, Edges: []EntityEdge{}}
	rows, err := s.db.Query(ctx, `SELECT id,name,kind,mentions,last_seen, count(*) OVER () FROM memory_entities
		WHERE ($1=0 OR bank_id=$1) ORDER BY mentions DESC, id DESC LIMIT $2`, bankID, limit)
	if err != nil {
		return nil, err
	}
	var ids []int64
	total := 0
	for rows.Next() {
		var n EntityNode
		if err := rows.Scan(&n.ID, &n.Name, &n.Kind, &n.Mentions, &n.LastSeen, &total); err != nil {
			rows.Close()
			return nil, err
		}
		g.Nodes = append(g.Nodes, n)
		ids = append(ids, n.ID)
	}
	rows.Close()
	g.More = max(0, total-len(g.Nodes))
	if len(ids) == 0 {
		return g, nil
	}
	erows, err := s.db.Query(ctx, `SELECT a,b,kind,label,weight,valid_from,valid_to,invalidated_by FROM memory_entity_links
		WHERE a=ANY($1) AND b=ANY($1) AND ($2 OR valid_to IS NULL)`, ids, history)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var e EntityEdge
		var w float32
		if erows.Scan(&e.A, &e.B, &e.Kind, &e.Label, &w, &e.ValidFrom, &e.ValidTo, &e.InvalidatedBy) == nil {
			e.Weight = float64(w)
			e.Retired = e.ValidTo != nil
			g.Edges = append(g.Edges, e)
		}
	}
	return g, erows.Err()
}

// EntityFacts lists the facts an entity was mentioned in — "why do you know this".
func (s *Service) EntityFacts(ctx context.Context, entityID int64) ([]Fact, error) {
	// identity-aware: facts mentioning any cross-bank sibling of this entity count too (see
	// identities.go) — a bank-scoped query would hide exactly the facts identity was built for.
	rows, err := s.db.Query(ctx, `SELECT `+factCols+` FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id
		JOIN memory_entity_mentions m ON m.fact_id=f.id WHERE m.entity_id=ANY($1) ORDER BY f.id DESC`, s.identityIDs(ctx, entityID))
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
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, rows.Err()
}

// DefaultEntitiesMin is how many new facts in a bank make an entity-extraction pass worthwhile.
const DefaultEntitiesMin = 8

// EntitiesDue extracts entities in the banks that gathered at least minNew new facts since their last pass
// (at most maxBanks per call), so the entity graph keeps up without anyone pressing a button.
func (s *Service) EntitiesDue(ctx context.Context, minNew, maxBanks int) ([]EntityExtractResult, error) {
	if minNew <= 0 {
		minNew = DefaultEntitiesMin
	}
	rows, err := s.db.Query(ctx, `SELECT b.id FROM memory_banks b WHERE b.status='active' AND
		(SELECT count(*) FROM memory_facts f WHERE f.bank_id=b.id AND f.kind='fact' AND f.valid_to IS NULL AND f.status<>'proposed' AND f.confidence>=0.5
			AND (b.entities_at IS NULL OR f.created_at>b.entities_at)) >= $1
		ORDER BY b.entities_at NULLS FIRST LIMIT $2`, minNew, maxBanks)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var out []EntityExtractResult
	for _, id := range ids {
		r, err := s.ExtractEntities(ctx, id, false)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}
