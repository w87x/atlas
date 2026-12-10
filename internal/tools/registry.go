package tools

import (
	"context"
	"crypto/sha1"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/llm"
	"atlas/internal/textmatch"
)

// State is the user-controlled state of a tool.
type State struct {
	Enabled bool
	Armed   bool // armed tools run without confirmation in auto-mode
}

type Registry struct {
	master atomic.Bool // master arm: every enabled tool runs without asking (taint rules still apply)
	// ignoreTaint lets the master arm also skip the extra prompts that untrusted content (web pages, mail…)
	// causes. Off by default: it removes the main defence against prompt injection.
	ignoreTaint atomic.Bool
	db          *pgxpool.Pool
	mu          sync.RWMutex
	tools       map[string]*Tool
	state       map[string]stateRow
	// Embed, when set by the app, embeds texts with the embedding-role model (bge-m3 today) and turns
	// Search into semantic+lexical fusion — the same max(cosine, 0.6·lexical) language memory Find and
	// skill Match already speak, so all three searches rank alike. Nil (tests, or no model configured)
	// keeps Search exactly the lexical ranker it always was.
	Embed Embedder
	// embedIdx caches the tool-card vectors between searches: cards are embedded once per registry
	// content, not once per query — the fingerprint is the joined card text, so a registration or
	// description change rebuilds it and a toggle does not (the card text does not move).
	embedMu  sync.Mutex
	embedIdx cardIndex
}

// Embedder embeds a batch of texts, one vector per text, normalized. Any error means "no semantic
// signal": the caller falls back to the lexical path without a word.
type Embedder func(ctx context.Context, texts []string) ([][]float32, error)

type cardIndex struct {
	fp   string
	vecs [][]float32
}

type stateRow struct {
	enabled bool
	armed   *bool
}

func NewRegistry(db *pgxpool.Pool) *Registry {
	return &Registry{db: db, tools: map[string]*Tool{}, state: map[string]stateRow{}}
}

// Load reads persisted tool settings.
func (r *Registry) Load(ctx context.Context) error {
	rows, err := r.db.Query(ctx, `SELECT name, enabled, armed FROM tool_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	st := map[string]stateRow{}
	for rows.Next() {
		var n string
		var s stateRow
		if err := rows.Scan(&n, &s.enabled, &s.armed); err != nil {
			return err
		}
		st[n] = s
	}
	r.mu.Lock()
	r.state = st
	r.mu.Unlock()
	return rows.Err()
}

func (r *Registry) Register(ts ...*Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range ts {
		if t.Source == "" {
			t.Source = "builtin"
		}
		r.tools[t.Name] = t
	}
}

// RegisterUnique atomically installs a set of tools without replacing another tool.
func (r *Registry) RegisterUnique(ts ...*Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]bool, len(ts))
	for _, t := range ts {
		if seen[t.Name] {
			return fmt.Errorf("duplicate tool name %q in the same source", t.Name)
		}
		seen[t.Name] = true
		if old, ok := r.tools[t.Name]; ok {
			return fmt.Errorf("tool name %q already belongs to %s", t.Name, old.Source)
		}
	}
	for _, t := range ts {
		if t.Source == "" {
			t.Source = "builtin"
		}
		r.tools[t.Name] = t
	}
	return nil
}

// UnregisterSource drops every tool registered from source (e.g. "mcp:github").
func (r *Registry) UnregisterSource(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for n, t := range r.tools {
		if t.Source == source {
			delete(r.tools, n)
		}
	}
}

func (r *Registry) Get(name string) (*Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

func (r *Registry) All() []*Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Tool, 0, len(r.tools))
	for _, t := range r.tools {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *Registry) State(name string) State {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t := r.tools[name]
	s := State{Enabled: true}
	if t != nil {
		s.Armed = t.Risk == RiskRead || t.Auto
	}
	if row, ok := r.state[name]; ok {
		s.Enabled = row.enabled
		if row.armed != nil {
			s.Armed = *row.armed
		}
	}
	if r.master.Load() {
		s.Armed = true
	}
	return s
}

// SearchDisabled ranks DISABLED tools against a query, for honest discovery: a disabled tool
// must be distinguishable from one that does not exist. Without this a model hunting for a
// capability it cannot see gets "No matching tools" — true, and useless — and rephrases the
// search forever instead of reporting that the tool is switched off. Lexical ranking only:
// the embed cache covers the enabled catalog, and the disabled report is a rare fallback path.
func (r *Registry) SearchDisabled(query string, limit int) []*Tool {
	var cand []*Tool
	var docs []string
	for _, t := range r.All() {
		if r.State(t.Name).Enabled {
			continue
		}
		cand = append(cand, t)
		docs = append(docs, strings.ReplaceAll(t.Name, "_", " ")+" "+t.Category+" "+t.Description)
	}
	return pickHits(cand, textmatch.Rank(query, docs, limit))
}

// SetState persists on/off and safe/armed for a tool (nil leaves a field unchanged).
func (r *Registry) SetState(ctx context.Context, name string, enabled, armed *bool) error {
	cur := r.State(name)
	if enabled != nil {
		cur.Enabled = *enabled
	}
	if armed != nil {
		cur.Armed = *armed
	}
	if _, err := r.db.Exec(ctx, `INSERT INTO tool_settings(name,enabled,armed) VALUES($1,$2,$3)
		ON CONFLICT (name) DO UPDATE SET enabled=EXCLUDED.enabled, armed=EXCLUDED.armed`, name, cur.Enabled, cur.Armed); err != nil {
		return err
	}
	a := cur.Armed
	r.mu.Lock()
	r.state[name] = stateRow{enabled: cur.Enabled, armed: &a}
	r.mu.Unlock()
	return nil
}

func (t *Tool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: t.Name, Description: t.Description, Parameters: t.Params}
}

// Search ranks enabled tools against the query. With an Embedder set it fuses the semantic cosine
// with the lexical rank (the memory Find formula: a fact both signals like beats one either loves);
// without one, or on any embedding failure, it is exactly the lexical ranker it always was — search
// must keep working offline, deterministically, with no model configured.
func (r *Registry) Search(ctx context.Context, query string, limit int) []*Tool {
	all := r.All()
	var cand []*Tool
	var docs []string
	for _, t := range all {
		if !r.State(t.Name).Enabled {
			continue
		}
		cand = append(cand, t)
		docs = append(docs, strings.ReplaceAll(t.Name, "_", " ")+" "+t.Category+" "+t.Description)
	}
	hits := textmatch.Rank(query, docs, limit)
	if r.Embed == nil || len(cand) == 0 {
		return pickHits(cand, hits)
	}
	qv, err := r.Embed(ctx, []string{query})
	if err != nil || len(qv) != 1 {
		return pickHits(cand, hits) // no semantic signal this instant: lexical, unchanged
	}
	cards := r.cardVecs(ctx, docs)
	if cards == nil {
		return pickHits(cand, hits) // card embed failed: no semantic signal, lexical unchanged
	}
	q := normalize(qv[0])
	lex := map[int]float64{}
	for _, h := range hits {
		lex[h.Index] = h.Score
	}
	var top float64
	for _, v := range lex {
		if v > top {
			top = v
		}
	}
	type fused struct {
		i  int
		sc float64
	}
	order := make([]fused, 0, len(cand))
	for i := range cand {
		ln := 0.0
		if top > 0 {
			ln = lex[i] / top
		}
		sc := 0.75 * ln
		if cards != nil && cards[i] != nil {
			sc = math.Max(dot(q, cards[i]), 0.6*ln)
		}
		order = append(order, fused{i, sc})
	}
	sort.Slice(order, func(a, b int) bool { return order[a].sc > order[b].sc })
	out := make([]*Tool, 0, limit)
	for _, f := range order {
		out = append(out, cand[f.i])
		if len(out) >= limit {
			break
		}
	}
	return out
}

func pickHits(cand []*Tool, hits []textmatch.Hit) []*Tool {
	out := make([]*Tool, 0, len(hits))
	for _, h := range hits {
		out = append(out, cand[h.Index])
	}
	return out
}

// cardVecs embeds the search cards once per registry content and caches them. The fingerprint is the
// joined card text: a re-registration or a changed description rebuilds; enabling or disabling does
// not (enabled sets are filtered before this, the vectors are per-card, index-aligned to docs).
func (r *Registry) cardVecs(ctx context.Context, docs []string) [][]float32 {
	fp := cardFingerprint(docs)
	r.embedMu.Lock()
	defer r.embedMu.Unlock()
	if r.embedIdx.fp == fp && len(r.embedIdx.vecs) == len(docs) {
		return r.embedIdx.vecs
	}
	vecs, err := r.Embed(ctx, docs)
	if err != nil || len(vecs) != len(docs) {
		return nil // broken halfway is fine: the caller treats a missing vector as lexical-only for that card
	}
	for i, v := range vecs {
		if len(v) == 0 {
			vecs[i] = nil
			continue
		}
		vecs[i] = normalize(v)
	}
	r.embedIdx = cardIndex{fp: fp, vecs: vecs}
	return vecs
}

func cardFingerprint(docs []string) string {
	h := sha1.Sum([]byte(strings.Join(docs, "\x00")))
	return string(h[:])
}

// normalize and dot are local twins of the memory package's vec helpers — tools cannot import memory
// (memory's own tools registration imports tools; the cycle is real), and the math is five lines.
func normalize(v []float32) []float32 {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n == 0 {
		return v
	}
	inv := float32(1 / math.Sqrt(n))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

func dot(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return -1
	}
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// Describe renders a tool with its parameters for tool_search results.
func Describe(t *Tool) string {
	return fmt.Sprintf("- %s [%s]: %s\n  params: %s", t.Name, t.Risk, t.Description, string(t.Params))
}

// SetMaster switches the master arm (all tools armed) on or off.
func (r *Registry) SetMaster(on bool) { r.master.Store(on) }

// Master reports the master arm state.
func (r *Registry) Master() bool { return r.master.Load() }

// SetIgnoreTaint sets whether the master arm also skips taint prompts (only effective while the master arm is on).
func (r *Registry) SetIgnoreTaint(on bool) { r.ignoreTaint.Store(on) }

// IgnoreTaint reports whether untrusted content no longer causes prompts: master arm on AND the option chosen.
func (r *Registry) IgnoreTaint() bool { return r.master.Load() && r.ignoreTaint.Load() }
