// Package skills stores SKILL.md skills, discloses only name+description to
// agents (bodies load on demand), imports skills from hubs (GitHub repos) and
// can "adapt" foreign skills so they no longer mention other agent platforms.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/agent"
	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/textmatch"
	"atlas/internal/textutil"
	"atlas/internal/tools"
)

type Skill struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Body        string    `json:"body"`
	Source      string    `json:"source"`
	Adapted     bool      `json:"adapted"`
	Enabled     bool      `json:"enabled"`
	Dir         string    `json:"dir"`
	Original    string    `json:"original,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	Files       []string  `json:"files,omitempty"`
}

type Store struct {
	db      *pgxpool.Pool
	dataDir string
	// Assign pins a skill to agents (it is added to their skill list) and returns the names it really pinned it to; set by the app.
	Assign func(ctx context.Context, skill string, agents []string) []string
	// Rehome swaps merged-away skills for the merged one in every agent's pinned list; LLM judges what to merge. Both set by the app.
	Rehome func(ctx context.Context, from []string, to string)
	LLM    *llm.Router
	// Rerank is the optional cross-encoder stage over the recall shortlist (internal/rerank, R3-rerank
	// today): set by the app when a reranker endpoint is configured, nil keeps Match two-stage-free.
	Rerank func(ctx context.Context, query string, docs []string, topN int) ([]int, error)

	vecMu sync.Mutex
	vecs  map[string][]float32 // skill (name + description) → its normalised embedding
}

// skillMinSim is how alike (embedding cosine) a task and a skill must be. Measured on real tasks with bge-m3: skills that fit a task score
// 0.5–0.67, the ones wrongly pushed on it by shared words (an Avito skill on a torrent task) 0.29–0.42.
const skillMinSim = 0.45

func NewStore(db *pgxpool.Pool, dataDir string) *Store {
	return &Store{db: db, dataDir: filepath.Join(dataDir, "skills")}
}

const cols = `id,name,description,body,source,adapted,enabled,dir,original,created_at`

func (s *Store) scanRows(ctx context.Context, q string, args ...any) ([]Skill, error) {
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Skill
	for rows.Next() {
		var k Skill
		if err := rows.Scan(&k.ID, &k.Name, &k.Description, &k.Body, &k.Source, &k.Adapted, &k.Enabled, &k.Dir, &k.Original, &k.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) List(ctx context.Context) ([]Skill, error) {
	return s.scanRows(ctx, `SELECT `+cols+` FROM skills ORDER BY name`)
}

func (s *Store) Get(ctx context.Context, name string) (*Skill, error) {
	ks, err := s.scanRows(ctx, `SELECT `+cols+` FROM skills WHERE lower(name)=lower($1)`, name)
	if err != nil {
		return nil, err
	}
	if len(ks) == 0 {
		return nil, fmt.Errorf("skill %q not found", name)
	}
	k := ks[0]
	k.Files = listFiles(k.Dir)
	return &k, nil
}

func (s *Store) GetID(ctx context.Context, id int64) (*Skill, error) {
	ks, err := s.scanRows(ctx, `SELECT `+cols+` FROM skills WHERE id=$1`, id)
	if err != nil || len(ks) == 0 {
		return nil, fmt.Errorf("skill not found")
	}
	k := ks[0]
	k.Files = listFiles(k.Dir)
	return &k, nil
}

var nameRe = regexp.MustCompile(`[^a-z0-9._-]+`)

// SafeName normalises a skill name into a directory-safe slug.
func SafeName(n string) string {
	n = strings.Trim(nameRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(n)), "-"), "-.")
	if n == "" {
		n = "skill"
	}
	return n
}

func (s *Store) Save(ctx context.Context, k Skill) (int64, error) {
	k.Name = SafeName(k.Name)
	if strings.TrimSpace(k.Body) == "" {
		return 0, errors.New("skill body is empty")
	}
	if k.Description == "" {
		_, fm := ParseFrontmatter(k.Body)
		k.Description = fm["description"]
	}
	if k.Source == "" {
		k.Source = "local"
	}
	var id int64
	var err error
	if k.ID == 0 {
		err = s.db.QueryRow(ctx, `INSERT INTO skills(name,description,body,source,adapted,enabled,dir,original) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (name) DO UPDATE SET description=EXCLUDED.description, body=EXCLUDED.body, source=EXCLUDED.source, adapted=EXCLUDED.adapted, dir=EXCLUDED.dir, original=EXCLUDED.original
			RETURNING id`, k.Name, k.Description, k.Body, k.Source, k.Adapted, k.Enabled || k.ID == 0, k.Dir, k.Original).Scan(&id)
	} else {
		id = k.ID
		_, err = s.db.Exec(ctx, `UPDATE skills SET name=$2,description=$3,body=$4,source=$5,adapted=$6,enabled=$7,dir=$8,original=$9 WHERE id=$1`,
			k.ID, k.Name, k.Description, k.Body, k.Source, k.Adapted, k.Enabled, k.Dir, k.Original)
	}
	return id, err
}

func (s *Store) Delete(ctx context.Context, id int64) error {
	var dir string
	_ = s.db.QueryRow(ctx, `DELETE FROM skills WHERE id=$1 RETURNING dir`, id).Scan(&dir)
	if dir != "" && strings.HasPrefix(dir, s.dataDir) {
		_ = os.RemoveAll(dir)
	}
	return nil
}

// Summaries implements agent.SkillSource: name+description only. With no explicit
// names it lists up to 12 enabled skills so a skill-rich install stays cheap
// (agents can skill_search for the rest).
func (s *Store) Summaries(ctx context.Context, names []string) []agent.SkillSummary {
	all, err := s.List(ctx)
	if err != nil {
		return nil
	}
	want := map[string]bool{}
	for _, n := range names {
		want[strings.ToLower(n)] = true
	}
	var out []agent.SkillSummary
	for _, k := range all {
		if !k.Enabled {
			continue
		}
		if len(want) > 0 && !want[strings.ToLower(k.Name)] {
			continue
		}
		out = append(out, agent.SkillSummary{Name: k.Name, Description: textutil.Brief(k.Description, 140)})
		if len(want) == 0 && len(out) >= 12 {
			break
		}
	}
	return out
}

// Match returns the enabled skills that fit a piece of work, best first. A skill fits when the work shares at least two meaningful words with
// its name and description (one shared word is how an unrelated skill gets pushed on an agent).
func (s *Store) Match(ctx context.Context, query string, limit int, allow func(name string) bool) []agent.SkillMatch {
	all, err := s.List(ctx)
	if err != nil {
		return nil
	}
	var cand []Skill
	var docs []string
	for _, k := range all {
		if k.Enabled && (allow == nil || allow(k.Name)) {
			cand = append(cand, k)
			docs = append(docs, strings.ReplaceAll(k.Name, "-", " ")+" "+k.Description)
		}
	}
	want := map[string]bool{}
	for _, w := range textmatch.Tokens(query) {
		want[w] = true
	}
	var qv []float32
	if s.LLM != nil && s.LLM.HasEmbedding(ctx) {
		if vs, err := s.LLM.Embed(ctx, s.LLM.RoleRef(ctx, "embedding"), []string{textutil.Cut(query, 700)}); err == nil && len(vs) == 1 {
			qv = memory.Normalize(vs[0])
		}
	}
	var out []agent.SkillMatch
	// With a reranker configured, the recall stage deliberately over-collects: a cross-encoder can only
	// reorder what it is given, so handing it exactly `limit` candidates decides the answer before it
	// runs. The pool stays small — reranking is per-pair work, and 24 skills cover any real shortlist.
	pool := limit
	if s.Rerank != nil && limit < 24 {
		pool = limit * 4
		if pool > 24 {
			pool = 24
		}
	}
	for _, h := range textmatch.Rank(query, docs, pool*2) {
		shared := 0
		seen := map[string]bool{}
		for _, w := range textmatch.Tokens(docs[h.Index]) {
			if want[w] && !seen[w] {
				seen[w] = true
				shared++
			}
		}
		if shared < 2 {
			continue
		}
		k := cand[h.Index]
		score := 0.0
		if qv != nil {
			if v := s.skillVec(ctx, k); v != nil {
				if score = memory.Dot(qv, v); score < skillMinSim {
					continue
				}
			}
		} else if shared < 3 { // no embedding model: shared words alone must be stronger evidence
			continue
		}
		body, _ := ParseFrontmatter(k.Body)
		out = append(out, agent.SkillMatch{Name: k.Name, Description: k.Description, Body: strings.TrimSpace(body), Score: score})
		if len(out) >= pool {
			break
		}
	}
	// The precision stage: hand the recall shortlist to the cross-encoder (R3-rerank behind the
	// standard /rerank shape — see internal/rerank) and keep its order. Any failure keeps the recall
	// order silently: a reranker being down must not make skill search stop working, or even answer
	// slower than it did before the feature existed.
	if s.Rerank != nil && len(out) > 1 {
		poolDocs := make([]string, len(out))
		for i, m := range out {
			poolDocs[i] = m.Name + "\n" + m.Description + "\n" + m.Body
		}
		if order, err := s.Rerank(ctx, query, poolDocs, len(out)); err == nil && len(order) > 0 {
			reranked := make([]agent.SkillMatch, 0, len(order))
			for _, i := range order {
				reranked = append(reranked, out[i])
			}
			out = reranked
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// skillVec is the embedding of a skill's name and description, kept until either changes.
func (s *Store) skillVec(ctx context.Context, k Skill) []float32 {
	key := k.Name + "\x00" + k.Description
	s.vecMu.Lock()
	if v, ok := s.vecs[key]; ok {
		s.vecMu.Unlock()
		return v
	}
	s.vecMu.Unlock()
	vs, err := s.LLM.Embed(ctx, s.LLM.RoleRef(ctx, "embedding"), []string{strings.ReplaceAll(k.Name, "-", " ") + " " + k.Description})
	if err != nil || len(vs) != 1 {
		return nil
	}
	v := memory.Normalize(vs[0])
	s.vecMu.Lock()
	if s.vecs == nil {
		s.vecs = map[string][]float32{}
	}
	s.vecs[key] = v
	s.vecMu.Unlock()
	return v
}

// NoteUse records that a skill was put in front of an agent (how = injected) or loaded by it (loaded).
func (s *Store) NoteUse(ctx context.Context, skill, agentName string, taskID int64, how string) {
	_, _ = s.db.Exec(ctx, `INSERT INTO skill_uses(skill,agent,task_id,how) VALUES($1,$2,$3,$4)`, skill, agentName, taskID, how)
}

func listFiles(dir string) []string {
	if dir == "" {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if rel != "SKILL.md" && len(out) < 60 {
			out = append(out, rel)
		}
		return nil
	})
	return out
}

// ParseFrontmatter splits a SKILL.md into body and the simple key: value frontmatter.
func ParseFrontmatter(md string) (body string, fm map[string]string) {
	fm = map[string]string{}
	md = strings.TrimPrefix(md, "\xef\xbb\xbf")
	if !strings.HasPrefix(md, "---") {
		return md, fm
	}
	rest := md[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return md, fm
	}
	block := rest[:end]
	body = strings.TrimLeft(rest[end+4:], "\r\n")
	lines := strings.Split(block, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if v == ">" || v == "|" || v == ">-" || v == "|-" { // folded/literal block
			var parts []string
			for i+1 < len(lines) && (strings.HasPrefix(lines[i+1], " ") || strings.HasPrefix(lines[i+1], "\t") || strings.TrimSpace(lines[i+1]) == "") {
				i++
				parts = append(parts, strings.TrimSpace(lines[i]))
			}
			v = strings.Join(parts, " ")
		}
		v = strings.Trim(v, `"'`)
		fm[strings.ToLower(k)] = v
	}
	return body, fm
}

// ── tools ───────────────────────────────────────────────────────────────────

func RegisterTools(reg *tools.Registry, s *Store) {
	reg.Register(
		&tools.Tool{
			Name: "skill_search", Category: "skills", Base: true, Risk: tools.RiskRead,
			Description: "Search installed skills by capability. Returns names and one-line descriptions; load one with skill_load.",
			Params:      tools.Obj("query", tools.Str("query", "what you need to do"), tools.Int("limit", "max (default 6)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Query string
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Limit == 0 {
					a.Limit = 6
				}
				// Match is the same semantic+lexical search the agent itself uses to pick skills for a
				// task (query embedding, cached skill vectors, rerank when configured) — the tool used to
				// run a private lexical-only copy of it, which found keywords and missed capabilities.
				matches := s.Match(ctx, a.Query, a.Limit, nil)
				if len(matches) == 0 {
					return "No matching skills.", nil
				}
				var sb strings.Builder
				for _, m := range matches {
					fmt.Fprintf(&sb, "- %s: %s\n", m.Name, textutil.Brief(m.Description, 160))
				}
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "skill_load", Category: "skills", Base: true, Risk: tools.RiskRead,
			Description: "Load a skill's full instructions (progressive disclosure: only names are in your prompt). Optionally read one of its bundled files.",
			Params:      tools.Obj("name", tools.Str("name", "skill name"), tools.Str("file", "optional bundled file path from the skill's file list")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ Name, File string }](raw)
				if err != nil {
					return "", err
				}
				k, err := s.Get(ctx, a.Name)
				if err != nil {
					return "", err
				}
				if !k.Enabled {
					return "", fmt.Errorf("skill %s is disabled", k.Name)
				}
				if a.File != "" {
					p := filepath.Join(k.Dir, filepath.Clean("/"+a.File))
					if !strings.HasPrefix(p, k.Dir) {
						return "", errors.New("invalid file")
					}
					if fi, err := os.Stat(p); err == nil && fi.Size() > 256*1024 {
						return "", fmt.Errorf("%s is too large to load whole (%d KB): read it in parts with file_read or code_shell", a.File, fi.Size()/1024)
					}
					b, err := os.ReadFile(p)
					if err != nil {
						return "", err
					}
					return string(b), nil
				}
				s.NoteUse(ctx, k.Name, env.Agent, env.TaskID, "loaded")
				body, _ := ParseFrontmatter(k.Body)
				out := "# Skill: " + k.Name + "\n" + body
				if len(k.Files) > 0 {
					out += "\n\n[Bundled files in " + k.Dir + ": " + strings.Join(k.Files, ", ") + " — read with skill_load(file=…), or use code_shell/code_python for scripts]"
				}
				return out, nil
			},
		},
		&tools.Tool{
			// Auto like the memory writes: the engine's own distillation jobs (a recurring task becoming
			// a skill, skilluse.go) run unattended — a confirmation nobody answers there denied the write
			// and the whole feature. The injection defence moved inside Run instead: a skill body is
			// injected into future prompts with "follow it", so one distilled from untrusted content is
			// a persistence vector, and a tainted run must not write one.
			Name: "skill_write", Category: "skills", Risk: tools.RiskWrite, Auto: true,
			Description: "Save a local skill from a complete SKILL.md body (YAML frontmatter with name + description, then the procedure). Writing a name that already exists overwrites that skill — use this to correct or extend one, not to fork a near-duplicate. Load it back with skill_load.",
			Params: tools.Obj("body", tools.Str("body", "the complete SKILL.md content: --- frontmatter (name, description) --- then the body"),
				tools.StrList("agents", "the agents that should use this skill (pinned to them: it is offered only to them, so name every agent it fits and no more); leave out for a skill that suits everyone"),
				tools.Str("distinct", "only when a new skill was refused as a near-duplicate and it really is a different procedure: one sentence saying how it differs")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Body     string
					Agents   []string
					Distinct string
				}](raw)
				if err != nil {
					return "", err
				}
				if env.Tainted { // the one thing Auto must not bypass: a skill from a run that read untrusted pages would carry it into every future prompt
					return "", errors.New("this run has read untrusted content, and a skill distilled from it would inject it into future tasks. Write nothing; report the procedure you would have saved and let the user decide")
				}
				_, fm := ParseFrontmatter(a.Body)
				if strings.TrimSpace(fm["name"]) == "" {
					return "", errors.New("the SKILL.md frontmatter needs a name: line")
				}
				name := SafeName(fm["name"])
				if strings.TrimSpace(a.Distinct) == "" {
					if twin := s.nearTwin(ctx, name, fm["description"]); twin != "" {
						return "", fmt.Errorf("a skill that does almost the same already exists: %q. Extend it instead (skill_load it, then skill_write the complete improved body under that same name). If this really is a different procedure, call skill_write again with `distinct` saying how it differs", twin)
					}
				}
				id, err := s.Save(ctx, Skill{Name: fm["name"], Description: fm["description"], Body: a.Body, Source: "local", Enabled: true})
				if err != nil {
					return "", err
				}
				pinned := ""
				if len(a.Agents) > 0 && s.Assign != nil {
					if got := s.Assign(ctx, name, a.Agents); len(got) > 0 {
						pinned = " Pinned to " + strings.Join(got, ", ") + "."
					}
				}
				return fmt.Sprintf("Saved skill %q (#%d). Reusable with skill_load(name=%q).%s", name, id, name, pinned), nil
			},
		},
	)
}

// twinSimilarity is how alike two skills must read (shared words of name and description) for a new one to be refused as a duplicate.
const twinSimilarity = 0.42

func skillWords(name, desc string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(name+" "+desc), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len([]rune(w)) >= 3 {
			out[w] = true
		}
	}
	return out
}

// nearTwin names an enabled local skill, other than one of this very name (that is an edit), that says almost the same as the new one.
func (s *Store) nearTwin(ctx context.Context, name, desc string) string {
	all, err := s.List(ctx)
	if err != nil {
		return ""
	}
	want, best, bestSim := skillWords(name, desc), "", 0.0
	for _, k := range all {
		if !k.Enabled || k.Source != "local" || k.Name == name {
			continue
		}
		have := skillWords(k.Name, k.Description)
		inter := 0
		for w := range want {
			if have[w] {
				inter++
			}
		}
		if u := len(want) + len(have) - inter; u > 0 {
			if sim := float64(inter) / float64(u); sim > bestSim {
				best, bestSim = k.Name, sim
			}
		}
	}
	if bestSim >= twinSimilarity {
		return best
	}
	return ""
}
