// Package kb is the knowledge base: pages the model distils from the user's memory banks on request
// ("a controlled query"), organised in folders. Smart folders carry a query too and the expand pass
// proposes the pages that belong inside them from what memory actually holds. Memory stays the single
// source of truth — a page records the facts it was built from, and the moment one of them is retired,
// corrected or lapses the page is flagged stale and never served as current again until it is rebuilt
// from what is true now.
package kb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/settings"
)

// Folder is a group of pages; a smart one carries a query the expand pass turns into proposed pages.
type Folder struct {
	ID            int64      `json:"id"`
	ParentID      *int64     `json:"parent_id"`
	Name          string     `json:"name"`
	Query         string     `json:"query"`
	Smart         bool       `json:"smart"`
	MaxPages      int        `json:"max_pages"`
	RefreshEveryH int        `json:"refresh_every_h"` // 0 = expanded only when asked from the UI
	ExpandedAt    *time.Time `json:"expanded_at,omitempty"`
}

type Page struct {
	ID          int64      `json:"id"`
	FolderID    *int64     `json:"folder_id"`
	Title       string     `json:"title"`
	Query       string     `json:"query"`
	Body        string     `json:"body,omitempty"`
	Auto        bool       `json:"auto"`   // rebuild automatically when the relevant memory changed
	Status      string     `json:"status"` // empty | generating | ready | error
	Error       string     `json:"error"`
	Sources     []int64    `json:"sources"` // memory fact ids the page was built from
	GeneratedAt *time.Time `json:"generated_at,omitempty"`
	// Stale: a fact the page was written from has since been retired, corrected or has lapsed (derived on
	// read, never stored). A stale page is never served as current; Dropped names the retired sources and
	// ValidUntil is when the earliest volatile source lapses.
	Stale      bool       `json:"stale"`
	Dropped    []int64    `json:"dropped,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// Config is stored under settings key "kb".
type Config struct {
	Enabled     bool   `json:"enabled"`
	RegenEveryH int    `json:"regen_every_h"` // minimum age before an automatic rebuild
	MinChanges  int    `json:"min_changes"`   // relevant facts added/retired since the last build
	SmartExpand bool   `json:"smart_expand"`  // smart folders may create new pages
	Model       string `json:"model"`         // model or list that writes pages; empty = the fast (auxiliary) role
}

func DefaultConfig() Config {
	return Config{Enabled: true, RegenEveryH: 24, MinChanges: 3, SmartExpand: true}
}

type Service struct {
	DB       *pgxpool.Pool
	Memory   *memory.Service
	LLM      *llm.Router
	Settings *settings.Store
	// Banks names the memory banks pages are distilled from (nil → every active bank the memory system
	// exposes, the user's own bank among them: the same default banks memory_find falls back to).
	Banks func(ctx context.Context) []string
	Emit  func(typ string, data any)
	Logf  func(level, source, format string, args ...any)

	genMu sync.Mutex // one generation at a time keeps local models responsive
}

func (s *Service) emit(t string, d any) {
	if s.Emit != nil {
		s.Emit(t, d)
	}
}

func (s *Service) logf(level, f string, a ...any) {
	if s.Logf != nil {
		s.Logf(level, "kb", f, a...)
	}
}

func (s *Service) cfg(ctx context.Context) Config {
	return settings.Load(ctx, s.Settings, "kb", DefaultConfig())
}

// jobTimeout bounds one model completion. Local reasoning models are slow, so it is generous;
// the point is only to not hang forever.
const jobTimeout = 90 * time.Minute

// model is the model reference the writer uses: the configured one, else the fast/auxiliary role
// (which itself falls back to the chat model when no fast model is set).
func (s *Service) model(ctx context.Context) string {
	if m := strings.TrimSpace(s.cfg(ctx).Model); m != "" {
		return m
	}
	return s.LLM.RoleRef(ctx, "fast")
}

// bankSpecs are the memory banks pages are distilled from.
func (s *Service) bankSpecs(ctx context.Context) []string {
	if s.Banks != nil {
		return s.Banks(ctx)
	}
	bs, err := s.Memory.Banks(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, b := range bs {
		if b.Status == "active" {
			out = append(out, b.Label())
		}
	}
	return out
}

// ── store ────────────────────────────────────────────────────────────────────

const pageCols = `id,folder_id,title,query,auto,status,error,sources,generated_at,updated_at`

func scanPage(r pgx.Row) (Page, error) {
	var p Page
	err := r.Scan(&p.ID, &p.FolderID, &p.Title, &p.Query, &p.Auto, &p.Status, &p.Error, &p.Sources, &p.GeneratedAt, &p.UpdatedAt)
	if p.Sources == nil {
		p.Sources = []int64{}
	}
	return p, err
}

const folderCols = `id,parent_id,name,query,smart,max_pages,refresh_every_h,expanded_at`

func scanFolder(r pgx.Row) (Folder, error) {
	var f Folder
	err := r.Scan(&f.ID, &f.ParentID, &f.Name, &f.Query, &f.Smart, &f.MaxPages, &f.RefreshEveryH, &f.ExpandedAt)
	return f, err
}

// Tree returns every folder and page (without bodies). folder, when set, narrows the pages to that one
// folder (the left-hand list loads everything at once; the filter serves a focused look).
func (s *Service) Tree(ctx context.Context, folder *int64) (map[string]any, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+folderCols+` FROM kb_folders ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	folders := []Folder{}
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		folders = append(folders, f)
	}
	rows.Close()
	q := `SELECT ` + pageCols + ` FROM kb_pages`
	args := []any{}
	if folder != nil {
		q += ` WHERE folder_id=$1`
		args = append(args, *folder)
	}
	q += ` ORDER BY lower(title)`
	prow, err := s.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer prow.Close()
	pages := []Page{}
	for prow.Next() {
		p, err := scanPage(prow)
		if err != nil {
			return nil, err
		}
		pages = append(pages, p)
	}
	prow.Close()
	for i := range pages {
		s.judge(ctx, &pages[i])
	}
	return map[string]any{"folders": folders, "pages": pages}, nil
}

func (s *Service) GetPage(ctx context.Context, id int64) (Page, error) {
	p, err := scanPage(s.DB.QueryRow(ctx, `SELECT `+pageCols+` FROM kb_pages WHERE id=$1`, id))
	if err != nil {
		return p, err
	}
	_ = s.DB.QueryRow(ctx, `SELECT body FROM kb_pages WHERE id=$1`, id).Scan(&p.Body)
	s.judge(ctx, &p)
	return p, nil
}

// judge fills in the derived freshness of a page from the health of the facts it was built from.
func (s *Service) judge(ctx context.Context, p *Page) {
	if p.Status != "ready" || len(p.Sources) == 0 {
		return
	}
	h := s.Memory.SourceHealth(ctx, p.Sources)
	p.Dropped = append(append(append([]int64{}, h.Retired...), h.Missing...), h.Stale...)
	p.ValidUntil = h.ValidUntil
	p.Stale = h.Broken() || (h.ValidUntil != nil && !h.ValidUntil.After(time.Now()))
}

func (s *Service) FindPage(ctx context.Context, title string) (Page, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `SELECT id FROM kb_pages WHERE lower(title)=lower($1) ORDER BY id LIMIT 1`, strings.TrimSpace(title)).Scan(&id)
	if err != nil {
		return Page{}, fmt.Errorf("no knowledge page titled %q", title)
	}
	return s.GetPage(ctx, id)
}

// SavePage upserts a page's metadata: folder, title, query, auto-rebuild. On create, a non-empty Body is
// stored as user-origin content; afterwards the body belongs to the writer alone (see Generate and WriteBody).
func (s *Service) SavePage(ctx context.Context, p Page) (int64, error) {
	p.Title, p.Query = strings.TrimSpace(p.Title), strings.TrimSpace(p.Query)
	if p.Title == "" {
		return 0, errors.New("title is required")
	}
	if p.FolderID != nil && *p.FolderID == 0 {
		p.FolderID = nil
	}
	var id int64
	var err error
	if p.ID == 0 {
		var status string
		switch {
		case strings.TrimSpace(p.Body) != "":
			status = "ready" // user-origin content: ready as it stands
		case p.Query != "":
			status = "empty" // awaiting its first build
		default:
			status = "" // a hand-filed page with no query: metadata only, nothing to generate
		}
		err = s.DB.QueryRow(ctx, `INSERT INTO kb_pages(folder_id,title,query,body,auto,status,generated_at)
			VALUES($1,$2,$3,$4,$5,$6,CASE WHEN $4<>'' THEN now() ELSE NULL END) RETURNING id`,
			p.FolderID, p.Title, p.Query, p.Body, p.Auto, status).Scan(&id)
	} else {
		id = p.ID
		_, err = s.DB.Exec(ctx, `UPDATE kb_pages SET folder_id=$2,title=$3,query=$4,auto=$5,updated_at=now() WHERE id=$1`,
			p.ID, p.FolderID, p.Title, p.Query, p.Auto)
	}
	if err == nil {
		s.emit("kb.update", map[string]any{"page": id})
	}
	return id, err
}

// WriteBody stores user-origin content (an edit from the UI, kb_write): the page keeps the facts it rests
// on, so they still decide its freshness, but the prose is the user's until the next rebuild replaces it.
func (s *Service) WriteBody(ctx context.Context, id int64, body string) error {
	status := "ready"
	if strings.TrimSpace(body) == "" {
		status = "empty"
	}
	if _, err := s.DB.Exec(ctx, `UPDATE kb_pages SET body=$2, status=$3, error='', updated_at=now() WHERE id=$1`, id, body, status); err != nil {
		return err
	}
	s.emit("kb.update", map[string]any{"page": id})
	return nil
}

// WritePage files a page of user-origin content (kb_write): created if missing, body always set, and never
// rebuilt automatically — what the user said is kept until someone asks for a refresh.
func (s *Service) WritePage(ctx context.Context, title, body, folder string) (int64, error) {
	if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" {
		return 0, errors.New("title and body are required")
	}
	if p, err := s.FindPage(ctx, title); err == nil {
		if folder != "" {
			if fid, err := s.EnsureFolder(ctx, folder); err == nil && fid != 0 {
				p.FolderID = &fid
			}
		}
		if _, err := s.SavePage(ctx, Page{ID: p.ID, FolderID: p.FolderID, Title: p.Title, Query: p.Query, Auto: p.Auto}); err != nil {
			return 0, err
		}
		return p.ID, s.WriteBody(ctx, p.ID, body)
	}
	fid, err := s.EnsureFolder(ctx, folder)
	if err != nil {
		return 0, err
	}
	var f *int64
	if fid != 0 {
		f = &fid
	}
	return s.SavePage(ctx, Page{FolderID: f, Title: title, Auto: false, Body: body})
}

// EnsureFolder resolves a folder by name under the top level, creating it when missing; 0 = no folder.
func (s *Service) EnsureFolder(ctx context.Context, name string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	var id int64
	err := s.DB.QueryRow(ctx, `SELECT id FROM kb_folders WHERE lower(name)=lower($1) AND parent_id IS NULL ORDER BY id LIMIT 1`, name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	return s.SaveFolder(ctx, Folder{Name: name})
}

func (s *Service) DeletePage(ctx context.Context, id int64) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM kb_pages WHERE id=$1`, id)
	s.emit("kb.update", nil)
	return err
}

func (s *Service) SaveFolder(ctx context.Context, f Folder) (int64, error) {
	f.Name = strings.TrimSpace(f.Name)
	if f.Name == "" {
		return 0, errors.New("folder name is required")
	}
	if f.ParentID != nil && f.ID != 0 && *f.ParentID == f.ID {
		return 0, errors.New("a folder cannot contain itself")
	}
	if f.ParentID != nil && *f.ParentID == 0 {
		f.ParentID = nil
	}
	if f.Smart && f.MaxPages < 1 {
		f.MaxPages = 6
	}
	f.Query = strings.TrimSpace(f.Query)
	var id int64
	var err error
	if f.ID == 0 {
		err = s.DB.QueryRow(ctx, `INSERT INTO kb_folders(parent_id,name,query,smart,max_pages,refresh_every_h) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`,
			f.ParentID, f.Name, f.Query, f.Smart, f.MaxPages, f.RefreshEveryH).Scan(&id)
	} else {
		id = f.ID
		_, err = s.DB.Exec(ctx, `UPDATE kb_folders SET parent_id=$2,name=$3,query=$4,smart=$5,max_pages=$6,refresh_every_h=$7 WHERE id=$1`,
			f.ID, f.ParentID, f.Name, f.Query, f.Smart, f.MaxPages, f.RefreshEveryH)
	}
	if err == nil {
		s.emit("kb.update", nil)
	}
	return id, err
}

func (s *Service) DeleteFolder(ctx context.Context, id int64) error {
	// pages of the folder (and subfolders) are removed with it
	_, err := s.DB.Exec(ctx, `WITH RECURSIVE t AS (SELECT id FROM kb_folders WHERE id=$1 UNION ALL SELECT f.id FROM kb_folders f JOIN t ON f.parent_id=t.id)
		DELETE FROM kb_pages WHERE folder_id IN (SELECT id FROM t)`, id)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `DELETE FROM kb_folders WHERE id=$1`, id)
	s.emit("kb.update", nil)
	return err
}

// ── generation ──────────────────────────────────────────────────────────────

const composePrompt = `You write a page of a personal knowledge base in Markdown, using ONLY the numbered memory facts provided.
- Start with a one-paragraph summary, then organised sections with ## headings; use tables or lists where they help.
- Cite the supporting facts inline like [#12]. Never state anything the facts do not support.
- Each fact may carry a bracketed note about how far to trust it. Say plainly when you rely on a fact marked disputed, unverified or "may go stale", and never present a "needs review" conclusion as settled.
- If facts conflict, prefer the newest and mention the change. Add a short "Open questions" section listing what is missing.
- Write in the language the facts are in. No preamble, output the page only.
- Never invent details. URLs, numbers, dates and names may appear only if they are written in a fact. If the query asks for something the facts do not contain (for example links), write "not in memory" for it and list it under "Open questions". Never use placeholder addresses such as example.com.`

var urlRe = regexp.MustCompile(`https?://[^\s<>()\[\]"'` + "`" + `]+`)

// dropInventedLinks removes URLs from body that no source fact contains. Small models asked for a
// list of links that memory does not hold will happily make some up; a fabricated link is worse than
// a missing one. It returns the cleaned text and how many links it removed.
func dropInventedLinks(body, facts string) (string, int) {
	n := 0
	out := urlRe.ReplaceAllStringFunc(body, func(u string) string {
		clean := strings.TrimRight(u, ".,;:!?")
		if strings.Contains(facts, clean) || strings.Contains(facts, strings.TrimRight(clean, "/")) {
			return u
		}
		n++
		return "(link not in memory)" + u[len(clean):]
	})
	if n > 0 {
		out += fmt.Sprintf("\n\n> [!WARNING]\n> %d link(s) in this page were not backed by memory and were removed. Memory holds the titles but not the addresses.", n)
	}
	return out, n
}

func factLines(fs []memory.Fact) string {
	var sb strings.Builder
	for _, f := range fs {
		fmt.Fprintf(&sb, "#%d (%s, %s) %s%s\n", f.ID, f.Bank, f.CreatedAt.Format("2006-01-02"), f.Text, memory.FactFlags(f))
	}
	return sb.String()
}

// orNone keeps an empty fact list from reading as an omission in a prompt.
func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(nothing)\n"
	}
	return s
}

// Generate (re)builds a page from memory. It returns once the page is stored.
func (s *Service) Generate(ctx context.Context, id int64) error {
	p, err := s.GetPage(ctx, id)
	if err != nil {
		return err
	}
	if p.Query == "" {
		return errors.New("this page has no query to build from")
	}
	// claim the page in the store: more than one Service may share the tables (the RPCs build a thin
	// handle per call, the app keeps a long-lived one), so a generating mark younger than the rebuild
	// cool-off means somebody else is already writing this page
	tag, err := s.DB.Exec(ctx, `UPDATE kb_pages SET status='generating', error='', updated_at=now()
		WHERE id=$1 AND (status IS DISTINCT FROM 'generating' OR updated_at < now() - interval '10 minutes')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("this page is already being generated")
	}
	s.emit("kb.update", map[string]any{"page": id, "status": "generating"})
	s.genMu.Lock()
	defer s.genMu.Unlock()

	set := func(status, errMsg string) {
		_, _ = s.DB.Exec(ctx, `UPDATE kb_pages SET status=$2, error=$3, updated_at=now() WHERE id=$1`, id, status, errMsg)
		s.emit("kb.update", map[string]any{"page": id, "status": status})
	}

	fail := func(err error) error {
		set("error", err.Error())
		s.logf("warn", "page %q failed: %v", p.Title, err)
		return err
	}
	find := func() ([]memory.Fact, error) {
		return s.Memory.Find(ctx, memory.FindReq{Query: p.Query, Banks: s.bankSpecs(ctx), K: 40})
	}
	facts, err := find()
	if err != nil {
		return fail(err)
	}
	var body string
	var src []int64
	for attempt := 0; ; attempt++ {
		switch {
		case len(facts) == 0:
			body = "_Memory holds nothing about this yet._\n\nTalk to your assistant about it, or wait until memory learns more and refresh then."
		case !s.LLM.HasChat(ctx):
			return fail(errors.New("no chat model configured"))
		default:
			cctx, cancel := context.WithTimeout(ctx, jobTimeout)
			out, err := s.LLM.Complete(cctx, s.model(ctx), composePrompt, "Page title: "+p.Title+"\nQuery: "+p.Query+"\n\nMemory facts:\n"+factLines(facts), false)
			cancel()
			if err != nil {
				return fail(err)
			}
			body = strings.TrimSpace(out)
			if cleaned, n := dropInventedLinks(body, factLines(facts)); n > 0 {
				s.logf("warn", "page %q: removed %d link(s) not found in memory", p.Title, n)
				body = cleaned
			}
		}
		src = make([]int64, len(facts))
		for i, f := range facts {
			src[i] = f.ID
		}
		// the page is written from facts that can change while a slow local model is writing: read them again before
		// committing, and write once more from what is true NOW rather than store a page that is stale on arrival
		if attempt == 0 && s.Memory.SourceHealth(ctx, src).Broken() {
			s.logf("info", "page %q: a source changed while it was being written; writing it again", p.Title)
			if facts, err = find(); err != nil {
				return fail(err)
			}
			continue
		}
		break
	}
	_, err = s.DB.Exec(ctx, `UPDATE kb_pages SET body=$2, sources=$3, status='ready', error='', generated_at=now(), updated_at=now() WHERE id=$1`, id, body, src)
	if err != nil {
		return fail(err)
	}
	s.emit("kb.update", map[string]any{"page": id, "status": "ready"})
	return nil
}

// ── smart folders ────────────────────────────────────────────────────────────

// Expand lets a smart folder propose the pages that belong inside it and creates the missing ones.
// The proposal is one model call; the created pages land empty and are built like any other page
// (the UI generates them right away, the due pass does on its own tick). genMu is not held here:
// Generate claims it per page, which is enough even when several folders expand at once.
func (s *Service) Expand(ctx context.Context, folderID int64) ([]Page, error) {
	f, err := scanFolder(s.DB.QueryRow(ctx, `SELECT `+folderCols+` FROM kb_folders WHERE id=$1`, folderID))
	if err != nil {
		return nil, err
	}
	q := strings.TrimSpace(f.Query)
	if q == "" {
		return nil, errors.New("this folder has no query to expand")
	}
	if !s.LLM.HasChat(ctx) {
		return nil, errors.New("no chat model configured")
	}
	facts, err := s.Memory.Find(ctx, memory.FindReq{Query: q, Banks: s.bankSpecs(ctx), K: 30})
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `SELECT title FROM kb_pages WHERE folder_id=$1`, folderID)
	if err != nil {
		return nil, err
	}
	var have []string
	for rows.Next() {
		var t string
		_ = rows.Scan(&t)
		have = append(have, t)
	}
	rows.Close()
	maxPages := f.MaxPages
	if maxPages < 1 {
		maxPages = 6
	}
	cctx, cancel := context.WithTimeout(ctx, jobTimeout)
	out, err := s.LLM.Complete(cctx, s.model(ctx), fmt.Sprintf(`You organise a personal knowledge-base folder. The folder "%s" is described as: %s
Propose up to %d distinct pages that belong in it, based on what memory actually knows. Each page has a short "title" and a "query" (a precise request for what the page should cover). Do not repeat existing pages: %s
Answer JSON only: {"pages":[{"title":"","query":""}]}`, f.Name, q, maxPages, strings.Join(have, "; ")), "Relevant memory facts:\n"+orNone(factLines(facts)), true)
	cancel()
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Pages []struct{ Title, Query string } `json:"pages"`
	}
	if err := json.Unmarshal([]byte(llm.ExtractJSON(out)), &parsed); err != nil {
		return nil, fmt.Errorf("unusable proposal: %w", err)
	}
	exists := map[string]bool{}
	for _, h := range have {
		exists[strings.ToLower(h)] = true
	}
	var created []Page
	for _, pg := range parsed.Pages {
		t := strings.TrimSpace(pg.Title)
		if t == "" || strings.TrimSpace(pg.Query) == "" || exists[strings.ToLower(t)] || len(created)+len(have) >= maxPages {
			continue
		}
		exists[strings.ToLower(t)] = true
		id, err := s.SavePage(ctx, Page{FolderID: &folderID, Title: t, Query: pg.Query, Auto: true})
		if err != nil {
			continue
		}
		pp, _ := s.GetPage(ctx, id)
		created = append(created, pp)
	}
	_, _ = s.DB.Exec(ctx, `UPDATE kb_folders SET expanded_at=now() WHERE id=$1`, folderID)
	s.emit("kb.update", nil)
	return created, nil
}

// ExpandDue re-expands the smart folders whose own refresh cadence lapsed: one pass of the
// scheduler (like RefreshDue, which the app runs right after it), at most two folders per tick
// so a fleet of local-model folders cannot jam a pass. Created pages land empty and are left
// for the RefreshDue pass to build. It returns how many folders were expanded.
func (s *Service) ExpandDue(ctx context.Context) int {
	if cfg := s.cfg(ctx); !cfg.Enabled || !cfg.SmartExpand || !s.LLM.HasChat(ctx) {
		return 0
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM kb_folders WHERE smart AND query<>'' AND refresh_every_h>0
		AND (expanded_at IS NULL OR expanded_at < now() - refresh_every_h * interval '1 hour')`)
	if err != nil {
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	n := 0
	for _, id := range ids {
		if n >= 2 { // spread the work across scheduler ticks
			return n
		}
		if _, err := s.Expand(ctx, id); err != nil {
			s.logf("warn", "smart folder %d: %v", id, err)
			continue
		}
		n++
	}
	return n
}

// ── automatic regeneration ──────────────────────────────────────────────────

// changes counts how much relevant memory moved since the page was built: facts that entered the
// top results plus source facts that were retired or deleted.
func (s *Service) changes(ctx context.Context, p Page) int {
	facts, err := s.Memory.Find(ctx, memory.FindReq{Query: p.Query, Banks: s.bankSpecs(ctx), K: 40})
	if err != nil {
		return 0
	}
	old := map[int64]bool{}
	for _, id := range p.Sources {
		old[id] = true
	}
	n := 0
	for _, f := range facts {
		if !old[f.ID] {
			n++
		}
	}
	var live int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM memory_facts WHERE id=ANY($1) AND valid_to IS NULL`, p.Sources).Scan(&live)
	return n + (len(p.Sources) - live)
}

// RefreshDue rebuilds the pages whose memory moved enough: one pass of what was prism's internal
// regeneration loop, exported so the app's scheduler can call it (prism ran it every 10 minutes).
// Stale pages are rebuilt regardless of age: a page rests on specific facts, and when one was retired,
// corrected or lapsed the page must not stay wrong. It returns how many pages were rebuilt.
func (s *Service) RefreshDue(ctx context.Context) int {
	cfg := s.cfg(ctx)
	if !cfg.Enabled || !s.LLM.HasChat(ctx) {
		return 0
	}
	age := time.Duration(max(cfg.RegenEveryH, 1)) * time.Hour
	rows, err := s.DB.Query(ctx, `SELECT `+pageCols+` FROM kb_pages WHERE auto AND query<>'' AND status<>'generating' ORDER BY generated_at NULLS FIRST`)
	if err != nil {
		return 0
	}
	var due []Page
	for rows.Next() {
		if p, err := scanPage(rows); err == nil {
			due = append(due, p)
		}
	}
	rows.Close()
	built := 0
	for _, p := range due {
		if built >= 3 { // spread the work over several passes
			return built
		}
		s.judge(ctx, &p)
		switch {
		case p.GeneratedAt == nil:
		case p.Stale && time.Since(*p.GeneratedAt) >= 15*time.Minute:
			// a fact the page rests on was retired, corrected or lapsed: rebuild now, not after the usual age / change count
		case time.Since(*p.GeneratedAt) < age:
			continue
		case s.changes(ctx, p) < max(cfg.MinChanges, 1):
			continue
		}
		if err := s.Generate(ctx, p.ID); err == nil {
			built++
		}
	}
	return built
}
