// Package memory implements atlas's banked long-term memory: user, profile,
// project and domain banks of ranked facts, plus a raw bank that is distilled
// into facts. Facts are never edited in place when the world changes; a newer
// fact supersedes the old one (kept, with validity interval) so history stays.
package memory

import (
	"atlas/internal/redact"
	"atlas/internal/textutil"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/db"
	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/textmatch"
)

const (
	KindUser    = "user"
	KindProfile = "profile"
	KindProject = "project"
	KindDomain  = "domain"
)

type Bank struct {
	ID          int64     `json:"id"`
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Owner       string    `json:"owner"`
	Description string    `json:"description"`
	Status      string    `json:"status"`
	Facts       int       `json:"facts"`
	CreatedAt   time.Time `json:"created_at"`
}

// Label is the addressable form: "user", "profile:Scout", "project:Price check".
func (b Bank) Label() string {
	if b.Kind == KindUser {
		return "user"
	}
	return b.Kind + ":" + b.Name
}

type Fact struct {
	ID           int64      `json:"id"`
	BankID       int64      `json:"bank_id"`
	Bank         string     `json:"bank"`
	Text         string     `json:"text"`
	Tags         []string   `json:"tags"`
	Rank         float64    `json:"rank"`
	Hits         int        `json:"hits"`
	Confidence   float64    `json:"confidence"`
	Source       string     `json:"source"`
	Supersedes   *int64     `json:"supersedes,omitempty"`
	SupersededBy *int64     `json:"superseded_by,omitempty"`
	ValidFrom    time.Time  `json:"valid_from"`
	ValidTo      *time.Time `json:"valid_to,omitempty"`
	LastUsed     *time.Time `json:"last_used,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	Embedded     bool       `json:"embedded"`
	Links        int        `json:"links"`
	// Kind is "fact" or "conclusion" (a belief derived from several facts; see Reflect). Proof counts the facts
	// a conclusion rests on; Stale marks one whose evidence has since been retired.
	Kind  string  `json:"kind"`
	Proof int     `json:"proof,omitempty"`
	Stale bool    `json:"stale,omitempty"`
	Score float64 `json:"score,omitempty"`
	// Rel is the raw retrieval relevance of this fact to the query that found it (cosine similarity, or
	// the lexical stand-in), BEFORE usage-rank weighting — Score mixes the two. Only the finder sets it;
	// it is what lets a caller tell a real match from a popular fact that merely cleared the bar.
	Rel float64 `json:"rel,omitempty"`
	// Origins are the web sites (registrable domains) a fact was learned from. The same fact found on several
	// independent sites is trusted more (see corroborated).
	Origins []string `json:"origins,omitempty"`
	// Via is set on facts that were not matched by the query themselves but reached through a link from this fact.
	Via *int64 `json:"via,omitempty"`
	// TaskID is the task/conversation this fact was stored during or extracted from, when known — "why do
	// you remember this" (see task_get_transcript for the fuller record, and internal/db/migrations/021).
	TaskID int64 `json:"task_id,omitempty"`
	// Pinned exempts a fact from Prune's auto-archival and from rank's time-decay in retrieval scoring.
	Pinned bool `json:"pinned"`
	// Status is the claim's lifecycle state: proposed (waiting for a curator), active, contested (a live fact
	// contradicts it), or — once retired — superseded, retracted or expired. Confirmation says who vouches for it.
	Status       string `json:"status"`
	Confirmation string `json:"confirmation"`
	// AlsoIn lists the other banks this fact is visible in (it lives in Bank).
	AlsoIn []string `json:"also_in,omitempty"`
	// Subject/Predicate/Object/Qualifiers are the optional structure of a fact that is a plain statement
	// ("Synology DS923" · "is the user's" · "NAS"); empty for free text. See BundleFacts.
	Subject    string            `json:"subject,omitempty"`
	Predicate  string            `json:"predicate,omitempty"`
	Object     string            `json:"object,omitempty"`
	Qualifiers map[string]string `json:"qualifiers,omitempty"`
	// ExpiresAt is when a volatile fact (a price, an availability) stops being served; nil = lasts.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// ValueRatio is how durable/reusable this fact is likely to be (a standing attribute vs. a one-off
	// event), set at extraction time — see StoreReq.ValueRatio. Folds into Find's ranking weight; does not
	// affect pruning, which stays driven by actual usage/staleness.
	ValueRatio float64 `json:"value_ratio"`
}

type Service struct {
	db       *pgxpool.Pool
	llm      *llm.Router
	settings *settings.Store
	OnChange func() // notify the UI
	// OnNew fires when something that background maintenance might act on arrived (a fact changed, a raw
	// message was queued); the app uses it to run its pass soon instead of waiting for the next timer tick.
	OnNew func()
	// ChatProject names the project bank a web chat is focused on ("" when none); set by the app. Distillation uses
	// it to file facts about the work in that project by default.
	ChatProject func(ctx context.Context, channel, topic string) string
	// AskUser delivers a genuinely important open question deep analysis raised (see analyze.go's "question"
	// insights) the same way a briefing is delivered — title, full body (with its supporting facts) and 1-5
	// importance — but as its own kind, so it can get its own Telegram topic. Set by the app; nil skips it
	// (the question still exists as an insight, just without the proactive push).
	AskUser func(ctx context.Context, bank, title, body string, importance int) error
	// Transcript renders the transcript of the task that stored a fact (dreaming verifies a fact
	// against the very conversation it was extracted from). ok=false means the task has no
	// readable transcript (it is gone, or it never had a session) — dreaming marks such facts
	// instead of retrying forever; err means the read failed and they retry next pass. Set by the
	// app; nil skips dreaming entirely.
	Transcript func(ctx context.Context, taskID int64) (text string, tainted bool, ok bool, err error)
	// VectorOn makes similarity search run inside Postgres (pgvector) instead of in-process.
	VectorOn bool

	// bank-routing state (routing.go): cached bank centroids with the model that made them,
	// and remembered confirmations for proposed-name/existing-bank pairs.
	routeMu             sync.Mutex
	routeCentroids      map[int64][]float32
	routeCentroidsAt    time.Time
	routeCentroidsModel string
	routeVerdicts       map[string]bool
}

func New(db *pgxpool.Pool, r *llm.Router, st *settings.Store) *Service {
	return &Service{db: db, llm: r, settings: st, routeVerdicts: map[string]bool{}}
}

// ── banks ───────────────────────────────────────────────────────────────────

// ParseSpec resolves "user", "profile", "profile:Name", "project:X", "domain:Y".
// agent is used for a bare "profile".
func ParseSpec(spec, agent string) (kind, name, owner string, err error) {
	spec = strings.TrimSpace(spec)
	k, n, has := strings.Cut(spec, ":")
	k = strings.ToLower(strings.TrimSpace(k))
	n = strings.TrimSpace(n)
	switch k {
	case KindUser:
		return KindUser, "user", "", nil
	case KindProfile:
		if !has || n == "" {
			n = agent
		}
		if n == "" {
			return "", "", "", errors.New("profile bank needs an agent name")
		}
		return KindProfile, n, n, nil
	case KindProject, KindDomain:
		if n == "" {
			return "", "", "", fmt.Errorf("%s bank needs a name (%s:<name>)", k, k)
		}
		return k, n, "", nil
	}
	return "", "", "", fmt.Errorf("unknown bank %q: use user, profile, project:<name> or domain:<name>", spec)
}

func (s *Service) EnsureBank(ctx context.Context, kind, name, owner, desc string) (*Bank, error) {
	// bank labels are replayed into prompts (recall lines, namedBanks) and the UI: keep them short
	// enough that they cannot smuggle instructions in, wherever they were created from
	name, desc = textutil.Cut(name, 120), textutil.Cut(desc, 300)
	var b Bank
	err := s.db.QueryRow(ctx, `INSERT INTO memory_banks(kind,name,owner,description) VALUES($1,$2,$3,$4)
		ON CONFLICT (kind,name,owner) DO UPDATE SET status = CASE WHEN memory_banks.status='archived' THEN 'active' ELSE memory_banks.status END
		RETURNING id,kind,name,owner,description,status,created_at`, kind, name, owner, desc).
		Scan(&b.ID, &b.Kind, &b.Name, &b.Owner, &b.Description, &b.Status, &b.CreatedAt)
	return &b, err
}

func (s *Service) BankBySpec(ctx context.Context, spec, agent string, create bool) (*Bank, error) {
	kind, name, owner, err := ParseSpec(spec, agent)
	if err != nil {
		return nil, err
	}
	if create {
		return s.EnsureBank(ctx, kind, name, owner, "")
	}
	var b Bank
	err = s.db.QueryRow(ctx, `SELECT id,kind,name,owner,description,status,created_at FROM memory_banks WHERE kind=$1 AND name=$2 AND owner=$3`, kind, name, owner).
		Scan(&b.ID, &b.Kind, &b.Name, &b.Owner, &b.Description, &b.Status, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("memory bank %q does not exist", spec)
	}
	return &b, err
}

func (s *Service) Banks(ctx context.Context) ([]Bank, error) {
	rows, err := s.db.Query(ctx, `SELECT b.id,b.kind,b.name,b.owner,b.description,b.status,b.created_at,
		(SELECT count(*) FROM memory_facts f WHERE (f.bank_id=b.id OR f.id IN (SELECT fact_id FROM memory_fact_banks WHERE bank_id=b.id)) AND f.valid_to IS NULL)
		FROM memory_banks b ORDER BY b.kind, b.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bank
	for rows.Next() {
		var b Bank
		if err := rows.Scan(&b.ID, &b.Kind, &b.Name, &b.Owner, &b.Description, &b.Status, &b.CreatedAt, &b.Facts); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Service) SaveBank(ctx context.Context, b Bank) (int64, error) {
	if b.ID == 0 {
		nb, err := s.EnsureBank(ctx, b.Kind, b.Name, b.Owner, b.Description)
		if err != nil {
			return 0, err
		}
		return nb.ID, nil
	}
	_, err := s.db.Exec(ctx, `UPDATE memory_banks SET name=$2, description=$3, status=$4 WHERE id=$1`, b.ID, b.Name, b.Description, b.Status)
	return b.ID, err
}

func (s *Service) DeleteBank(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM memory_banks WHERE id=$1 AND kind<>'user'`, id)
	return err
}

// ── facts ───────────────────────────────────────────────────────────────────

var factCols = `f.id,f.bank_id,b.kind||CASE WHEN b.kind='user' THEN '' ELSE ':'||b.name END,f.text,f.tags,f.rank,f.hits,f.confidence,f.source,
	f.supersedes,f.superseded_by,f.valid_from,f.valid_to,f.last_used,f.created_at,f.embedding IS NOT NULL,
	(SELECT count(*) FROM memory_links lk WHERE lk.a=f.id OR lk.b=f.id),
	f.kind,
	CASE WHEN f.kind='conclusion' THEN (SELECT count(*) FROM memory_links e JOIN memory_facts x ON x.id=CASE WHEN e.a=f.id THEN e.b ELSE e.a END
		WHERE (e.a=f.id OR e.b=f.id) AND e.kind='evidence' AND x.kind='fact') ELSE 0 END,
	` + staleConclusionExpr("f") + `,
	f.origins,f.task_id,f.pinned,f.value_ratio,f.status,f.confirmation,f.expires_at,f.subject,f.predicate,f.object,f.qualifiers,
	ARRAY(SELECT mb.kind||CASE WHEN mb.kind='user' THEN '' ELSE ':'||mb.name END FROM memory_fact_banks fb JOIN memory_banks mb ON mb.id=fb.bank_id WHERE fb.fact_id=f.id ORDER BY mb.id),
	EXISTS(SELECT 1 FROM memory_links ck JOIN memory_facts co ON co.id=CASE WHEN ck.a=f.id THEN ck.b ELSE ck.a END
		WHERE (ck.a=f.id OR ck.b=f.id) AND ck.kind='contradicts' AND co.valid_to IS NULL AND co.status<>'proposed')`

func scanFact(r pgx.Row) (Fact, error) { return scanFactX(r) }

// scanFactX scans a factCols row followed by extra destinations (columns a query appends after factCols).
func scanFactX(r pgx.Row, extra ...any) (Fact, error) {
	var f Fact
	var rk, cf, vr float32
	var taskID *int64
	var contested bool
	dest := append([]any{&f.ID, &f.BankID, &f.Bank, &f.Text, &f.Tags, &rk, &f.Hits, &cf, &f.Source,
		&f.Supersedes, &f.SupersededBy, &f.ValidFrom, &f.ValidTo, &f.LastUsed, &f.CreatedAt, &f.Embedded, &f.Links, &f.Kind, &f.Proof, &f.Stale, &f.Origins,
		&taskID, &f.Pinned, &vr, &f.Status, &f.Confirmation, &f.ExpiresAt, &f.Subject, &f.Predicate, &f.Object, &f.Qualifiers, &f.AlsoIn, &contested}, extra...)
	err := r.Scan(dest...)
	f.Rank, f.Confidence, f.ValueRatio = float64(rk), float64(cf), float64(vr)
	if taskID != nil {
		f.TaskID = *taskID
	}
	f.Status = effectiveStatus(f.Status, f.ValidTo, f.SupersededBy, contested)
	return f, err
}

func (s *Service) Facts(ctx context.Context, bankID int64, q string, history bool, limit, offset int) ([]Fact, error) {
	return s.FactsKind(ctx, bankID, "", q, history, limit, offset)
}

// FactsKind is Facts limited to one kind ("fact" or "conclusion"; empty = both).
func (s *Service) FactsKind(ctx context.Context, bankID int64, kind, q string, history bool, limit, offset int) ([]Fact, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	sql := `SELECT ` + factCols + ` FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id WHERE ($1=0 OR f.bank_id=$1 OR f.id IN (SELECT fact_id FROM memory_fact_banks WHERE bank_id=$1))`
	if kind == "fact" || kind == ConclusionKind {
		sql += ` AND f.kind='` + kind + `'`
	}
	if !history {
		sql += ` AND f.valid_to IS NULL`
	}
	args := []any{bankID}
	if q = strings.TrimSpace(q); q != "" {
		args = append(args, "%"+strings.ToLower(q)+"%")
		sql += fmt.Sprintf(` AND lower(f.text) LIKE $%d`, len(args))
	}
	args = append(args, limit, offset)
	sql += fmt.Sprintf(` ORDER BY f.rank DESC, f.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args))
	rows, err := s.db.Query(ctx, sql, args...)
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

func (s *Service) GetFact(ctx context.Context, id int64) (Fact, error) {
	return scanFact(s.db.QueryRow(ctx, `SELECT `+factCols+` FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id WHERE f.id=$1`, id))
}

// UpdateFact edits a fact. Changing only tags/rank updates the row in place — that's metadata, not a claim
// about the world. Changing the TEXT is a correction and must preserve history rather than silently
// overwrite it: the old row is superseded (valid_to/superseded_by set, exactly like Store()'s own supersede
// path) and a new row takes its place. This also means any conclusion resting on the old text is
// automatically flagged for review the next time it's read — factCols' "stale" column is a live computation
// off valid_to, so superseding is enough; nothing extra needs to run reflection eagerly.
func (s *Service) UpdateFact(ctx context.Context, id int64, text *string, tags []string, rank, valueRatio *float64) (*Fact, error) {
	cur, err := s.GetFact(ctx, id)
	if err != nil {
		return nil, err
	}
	if rank != nil && math.Abs(*rank-cur.Rank) > 0.001 { // a hand-set rank is remembered so the UI can tell it from a learned one
		base := cur.Tags
		if tags != nil {
			base = tags
		}
		if !slices.Contains(base, "user-rank") {
			tags = append(append([]string{}, base...), "user-rank")
		}
	}
	newText := strings.TrimSpace(firstNonEmptyStr(text, cur.Text))
	if text != nil && newText != "" && normFactText(newText) != normFactText(cur.Text) {
		newTags := cur.Tags
		if tags != nil {
			newTags = tags
		}
		newRank := cur.Rank
		if rank != nil {
			newRank = *rank
		}
		newValue := cur.ValueRatio
		if valueRatio != nil {
			newValue = *valueRatio
		}
		emb, model := s.embedOne(ctx, newText)
		var taskID any
		if cur.TaskID != 0 {
			taskID = cur.TaskID
		}
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		var newID int64
		if s.VectorOn {
			err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,rank,embedding,vec,confidence,source,supersedes,pinned,task_id,embed_model,value_ratio)
				VALUES($1,$2,$3,$4,$5,$6::vector,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
				cur.BankID, newText, newTags, float32(newRank), emb, s.vecArg(emb), float32(cur.Confidence), cur.Source, id, cur.Pinned, taskID, model, float32(newValue)).Scan(&newID)
		} else {
			err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,rank,embedding,confidence,source,supersedes,pinned,task_id,embed_model,value_ratio)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`,
				cur.BankID, newText, newTags, float32(newRank), emb, float32(cur.Confidence), cur.Source, id, cur.Pinned, taskID, model, float32(newValue)).Scan(&newID)
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE memory_facts SET valid_to=now(), superseded_by=$2, status='superseded' WHERE id=$1`, id, newID); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		s.audit(ctx, "user", "retain", newID, fmt.Sprintf("edit of #%d", id))
		s.audit(ctx, "user", "supersede", id, fmt.Sprintf("replaced by #%d (edited)", newID))
		s.changed()
		f, err := s.GetFact(ctx, newID)
		return &f, err
	}
	if tags != nil {
		if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET tags=$2 WHERE id=$1`, id, tags); err != nil {
			return nil, err
		}
	}
	if rank != nil {
		if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET rank=$2 WHERE id=$1`, id, float32(*rank)); err != nil {
			return nil, err
		}
	}
	if valueRatio != nil {
		if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET value_ratio=$2 WHERE id=$1`, id, float32(*valueRatio)); err != nil {
			return nil, err
		}
	}
	s.changed()
	f, err := s.GetFact(ctx, id)
	return &f, err
}

func firstNonEmptyStr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

// SetPinned marks a fact as the user's own standing say that it matters — exempt from Prune's auto-archival
// and from rank's time-decay in retrieval scoring (see effRank), whatever usage does or doesn't happen to it.
func (s *Service) SetPinned(ctx context.Context, id int64, pinned bool) error {
	_, err := s.db.Exec(ctx, `UPDATE memory_facts SET pinned=$2 WHERE id=$1`, id, pinned)
	s.changed()
	return err
}

// MarkOutdated retires a fact with no replacement — "this is no longer true/relevant" without correcting it
// to something else (that's UpdateFact's job). It stays inspectable with history, just excluded from normal
// (non-history) retrieval, same as any other superseded fact.
func (s *Service) MarkOutdated(ctx context.Context, id int64) error {
	return s.Retract(ctx, "user", id, "marked outdated")
}

// FadeDays is how long a fact the user finds uninteresting lasts before it expires on its own.
const FadeDays = 7

// Fade is "not interesting": the fact is not wrong, just not worth keeping. It drops to the bottom of the ranking at once (so it stops
// being recalled) and expires by itself after FadeDays; a sooner expiry already set is kept. Pinned and user-confirmed facts are refused.
func (s *Service) Fade(ctx context.Context, id int64) error {
	var pinned, confirmed bool
	if err := s.db.QueryRow(ctx, `SELECT pinned, confirmation='user_confirmed' FROM memory_facts WHERE id=$1 AND valid_to IS NULL`, id).Scan(&pinned, &confirmed); err != nil {
		return errors.New("that fact is not current")
	}
	if pinned || confirmed {
		return errors.New("you pinned or confirmed this fact: unpin it first, or retire it")
	}
	if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET rank=0.05, expires_at=LEAST(COALESCE(expires_at,'infinity'), now()+make_interval(days=>$2)) WHERE id=$1`, id, FadeDays); err != nil {
		return err
	}
	s.audit(ctx, "user", "fade", id, fmt.Sprintf("not interesting: expires within %d days", FadeDays))
	s.changed()
	return nil
}

func (s *Service) DeleteFact(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM memory_facts WHERE id=$1`, id)
	s.changed()
	return err
}

func (s *Service) MoveFact(ctx context.Context, id, bankID int64) error {
	_, err := s.db.Exec(ctx, `UPDATE memory_facts SET bank_id=$2 WHERE id=$1`, id, bankID)
	if err == nil {
		_, _ = s.db.Exec(ctx, `DELETE FROM memory_fact_banks WHERE fact_id=$1 AND bank_id=$2`, id, bankID)
		s.audit(ctx, "user", "move", id, fmt.Sprintf("to bank %d", bankID))
	}
	s.changed()
	return err
}

func (s *Service) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
	s.nudge()
}

func (s *Service) nudge() {
	if s.OnNew != nil {
		s.OnNew()
	}
}

// vecArg converts a stored embedding to the pgvector literal argument (nil when unavailable).
func (s *Service) vecArg(emb []byte) any {
	if !s.VectorOn || emb == nil {
		return nil
	}
	lit := db.VectorLiteral(decodeVec(emb))
	if lit == "" {
		return nil
	}
	return lit
}

// embedModel is the current embedding model's reference (e.g. "embed"), used as an identity tag on every
// vector so a later switch of embedding model can't have its vectors silently compared against the old
// model's as if they lived in the same space — matching dimensions alone does not make that true.
func (s *Service) embedModel(ctx context.Context) string {
	return s.llm.RoleRef(ctx, "embedding")
}

func (s *Service) embedOne(ctx context.Context, text string) (emb []byte, model string) {
	model = s.embedModel(ctx)
	if model == "" {
		return nil, ""
	}
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	v, err := s.llm.Embed(ectx, model, []string{text})
	if err != nil || len(v) == 0 {
		return nil, ""
	}
	return encodeVec(normalize(v[0])), model
}

func (s *Service) setEmbedding(ctx context.Context, id int64, text string, emb []byte, model string) error {
	if s.VectorOn {
		_, err := s.db.Exec(ctx, `UPDATE memory_facts SET text=$2, embedding=$3, vec=$4::vector, embed_model=$5 WHERE id=$1`, id, text, emb, s.vecArg(emb), model)
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE memory_facts SET text=$2, embedding=$3, embed_model=$4 WHERE id=$1`, id, text, emb, model)
	return err
}

// ── storing ─────────────────────────────────────────────────────────────────

type StoreReq struct {
	Bank       string // spec
	Agent      string // resolves bare "profile"
	Text       string
	Tags       []string
	Source     string
	Confidence float64
	// Origin is the site (registrable domain) the fact was learned from, when it came from the web; SourceRef is the
	// exact page. Together they become a supporting entry in the evidence ledger.
	Origin    string
	SourceRef string
	// TaskID is the task/conversation this fact is being stored during, when known (0 = none) — see
	// Fact.TaskID.
	TaskID int64
	// ValueRatio is how durable/reusable this fact is likely to be, 0..1 (0 = leave at the default/derived
	// value below). Left to the caller to estimate — the raw-message distillation prompt classifies it
	// per fact; a fact the user typed in directly is taken at their word as valuable regardless of what's
	// passed here (see the Source=="user" override in Store).
	ValueRatio float64
	// Subject, Predicate, Object (and Qualifiers) give the fact a structure when it is a plain statement; all three
	// are needed, else the fact stays free text.
	Subject, Predicate, Object string
	Qualifiers                 map[string]string
	// Propose files the fact as a proposal (status proposed): it is stored and visible to a curator but never
	// retrieved, and it retires nothing, until someone promotes it (Promote). Used for what a probationary agent
	// wants to put into a shared bank.
	Propose bool
	// TTLDays makes a volatile fact (a price, an availability, a "currently…" state) retire itself after that
	// many days (0 = never expires).
	TTLDays int
}

type StoreResult struct {
	Fact       Fact    `json:"fact"`
	Duplicate  bool    `json:"duplicate"`
	Superseded []int64 `json:"superseded,omitempty"`
	// Corroborated: this was a known web-learned fact and the new report raised its confidence.
	Corroborated bool `json:"corroborated,omitempty"`
	// Rejected: the user already said this is false (Fact is that rejected fact); nothing was stored.
	Rejected bool `json:"rejected,omitempty"`
}

var (
	dupSim     = 0.96
	relatedSim = 0.6
)

// Store adds a fact, deduplicating and superseding contradicted facts.
func (s *Service) Store(ctx context.Context, r StoreReq) (*StoreResult, error) {
	r.Text = strings.TrimSpace(r.Text)
	if r.Text == "" {
		return nil, errors.New("empty fact")
	}
	if found, bad := redact.Has(r.Text); bad {
		return nil, fmt.Errorf("this looks like it holds %s: credentials are never stored in memory (memory is replayed into prompts, some of which go to cloud models). Store what it is for — \"the Jackett API key is kept in the NAS's password manager\" — not the secret itself", found[0])
	}
	if r.Confidence == 0 {
		r.Confidence = 0.7
	}
	switch {
	case r.Source == "user" || r.Source == "user (confirmed)": // the user's own word, taken as durably valuable
		r.ValueRatio = 0.95
	case r.ValueRatio <= 0 || r.ValueRatio > 1:
		r.ValueRatio = 0.5
	}
	bank, err := s.BankBySpec(ctx, r.Bank, r.Agent, true)
	if err != nil {
		return nil, err
	}
	if rf, hit := s.rejectedMatch(ctx, bank.ID, r.Text); hit { // the user already said this is false: do not learn it again
		_, _ = s.db.Exec(ctx, `UPDATE memory_facts SET last_used=now() WHERE id=$1`, rf.ID) // it was asked for again: its forgetting clock restarts
		return &StoreResult{Fact: *rf, Duplicate: true, Rejected: true}, nil
	}
	emb, embModel := s.embedOne(ctx, r.Text)
	vec := decodeVec(emb)

	// neighbours in the same bank: vector-nearest ∪ text-nearest ∪ the top-ranked facts, not a flat
	// popularity pre-filter (see gatherCandidates) — a rarely-used but near-identical fact must still be
	// found, whether the question is "is this a duplicate?" or "is this a correction of something older?".
	var pgSims map[int64]float64
	if s.VectorOn && vec != nil {
		pgSims = s.vecSims(ctx, []int64{bank.ID}, false, vec, 20)
	}
	cands, err := s.gatherCandidates(ctx, []int64{bank.ID}, false, r.Text, pgSims)
	if err != nil {
		return nil, err
	}
	type near struct {
		c   cand
		sim float64
	}
	var ns []near
	for _, c := range cands {
		var sim float64
		if pgSims != nil {
			if v, ok := pgSims[c.id]; ok {
				sim = v
			} else {
				sim = jaccard(r.Text, c.text) * 0.8
			}
		} else if vec != nil && c.vec != nil {
			sim = Dot(vec, c.vec)
		} else {
			sim = jaccard(r.Text, c.text)
			if sim < 0.5 { // lexical overlap is a weak proxy: scale it down
				sim *= 0.8
			}
		}
		if sim >= relatedSim || (vec == nil && sim >= 0.35) {
			ns = append(ns, near{c, sim})
		}
	}
	sort.Slice(ns, func(i, j int) bool { return ns[i].sim > ns[j].sim })
	if len(ns) > 4 {
		ns = ns[:4]
	}
	// Only an EXACT match (case/whitespace-insensitive) is merged automatically. A fact can be highly similar
	// to an existing one — the same sentence with a changed price, date or preference — and similarity alone
	// cannot tell a duplicate from a correction; that decision goes to the classifier below, which sees both
	// texts. Skipping it here would risk silently reinforcing a now-wrong fact instead of superseding it.
	if len(ns) > 0 && normFactText(ns[0].c.text) == normFactText(r.Text) {
		cor := s.reinforce(ctx, ns[0].c.id, r)
		f, err := s.GetFact(ctx, ns[0].c.id)
		return &StoreResult{Fact: f, Duplicate: true, Corroborated: cor}, err
	}
	var supersede []int64
	if len(ns) > 0 && !r.Propose && s.llm.RoleRef(ctx, "fast") != "" { // a proposal must not retire live facts before anyone approved it
		valid := make(map[int64]bool, len(ns))
		var lines []string
		for _, n := range ns {
			valid[n.c.id] = true
			lines = append(lines, fmt.Sprintf(`%d: %s`, n.c.id, n.c.text))
		}
		out, err := s.llm.Complete(ctx, s.llm.ActionRef(ctx, "memory_dedupe", "fast"), `You maintain a memory of facts. Given NEW and existing OLD facts, decide for each OLD fact its relation to NEW:
"same" (NEW adds nothing), "update" (NEW replaces or corrects OLD, e.g. a changed preference), "contradiction" (both cannot be true, NEW is more recent) or "unrelated".
Answer JSON only: {"relations":[{"id":<old id>,"relation":"same|update|contradiction|unrelated"}]}`,
			"NEW: "+r.Text+"\nOLD:\n"+strings.Join(lines, "\n"), true)
		if err == nil {
			var parsed struct {
				Relations []struct {
					ID       int64  `json:"id"`
					Relation string `json:"relation"`
				} `json:"relations"`
			}
			if json.Unmarshal([]byte(llm.ExtractJSON(out)), &parsed) == nil {
				for _, rel := range parsed.Relations {
					if !valid[rel.ID] { // the model must only judge the candidates it was actually shown
						continue
					}
					switch rel.Relation {
					case "same":
						cor := s.reinforce(ctx, rel.ID, r)
						f, gerr := s.GetFact(ctx, rel.ID)
						return &StoreResult{Fact: f, Duplicate: true, Corroborated: cor}, gerr
					case "update", "contradiction":
						supersede = append(supersede, rel.ID)
					}
				}
			}
		}
	}
	// no classifier available and nothing was an exact match: store as a new fact rather than guessing whether
	// a merely-similar candidate is a duplicate or a correction (relatedSim alone is not proof of either).

	tags := r.Tags
	if tags == nil {
		tags = []string{}
	}
	origins := []string{}
	if r.Origin != "" {
		origins = append(origins, r.Origin)
	}
	// insert + supersede updates happen in one transaction: a crash or error partway must never leave a new
	// fact recorded while its predecessors are still (or only partly) marked live.
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var id int64
	var ruleSup, ruleCon []int64 // facts replaced / disputed by a single-valued predicate rule
	var sup *int64
	if len(supersede) > 0 {
		sup = &supersede[0]
	}
	var taskID any
	if r.TaskID != 0 {
		taskID = r.TaskID
	}
	if s.VectorOn {
		err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,embedding,vec,confidence,source,supersedes,origins,embed_model,task_id,value_ratio)
			VALUES($1,$2,$3,$4,$5::vector,$6,$7,$8,$9,$10,$11,$12) RETURNING id`,
			bank.ID, r.Text, tags, emb, s.vecArg(emb), float32(r.Confidence), r.Source, sup, origins, embModel, taskID, float32(r.ValueRatio)).Scan(&id)
	} else {
		err = tx.QueryRow(ctx, `INSERT INTO memory_facts(bank_id,text,tags,embedding,confidence,source,supersedes,origins,embed_model,task_id,value_ratio)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
			bank.ID, r.Text, tags, emb, float32(r.Confidence), r.Source, sup, origins, embModel, taskID, float32(r.ValueRatio)).Scan(&id)
	}
	if err != nil {
		return nil, err
	}
	for _, old := range supersede {
		if _, err := tx.Exec(ctx, `UPDATE memory_facts SET valid_to=now(), superseded_by=$2, status='superseded' WHERE id=$1 AND valid_to IS NULL`, old, id); err != nil {
			return nil, err
		}
	}
	if r.Propose {
		if _, err := tx.Exec(ctx, `UPDATE memory_facts SET status='proposed' WHERE id=$1`, id); err != nil {
			return nil, err
		}
	}
	if sub, pred, obj := strings.TrimSpace(r.Subject), strings.TrimSpace(r.Predicate), strings.TrimSpace(r.Object); sub != "" && pred != "" && obj != "" {
		q := r.Qualifiers
		if q == nil {
			q = map[string]string{}
		}
		if _, err := tx.Exec(ctx, `UPDATE memory_facts SET subject=$2,predicate=$3,object=$4,qualifiers=$5 WHERE id=$1`, id, sub, pred, obj, q); err != nil {
			return nil, err
		}
		ruleSup, ruleCon, err = s.applyCardinality(ctx, tx, id)
		if err != nil {
			return nil, err
		}
	}
	if r.TTLDays > 0 {
		if _, err := tx.Exec(ctx, `UPDATE memory_facts SET expires_at=now()+make_interval(days=>$2) WHERE id=$1`, id, r.TTLDays); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.settleCardinality(ctx, s.db, id, ruleSup, ruleCon)
	retired := map[int64]bool{}
	for _, old := range append(append([]int64{}, supersede...), ruleSup...) {
		retired[old] = true
	}
	var close []neighbour
	for _, n := range ns {
		if !retired[n.c.id] {
			close = append(close, neighbour{n.c.id, n.sim})
		}
	}
	if r.Origin != "" {
		_ = s.AddEvidence(ctx, Evidence{FactID: id, SourceRef: firstNonEmptyStr(&r.SourceRef, r.Origin), Group: r.Origin, Supports: true})
	}
	if r.Propose {
		s.audit(ctx, firstNonEmptyStr(&r.Agent, "system"), "propose", id, r.Source)
	} else {
		s.audit(ctx, firstNonEmptyStr(&r.Agent, "system"), "retain", id, r.Source)
	}
	for _, old := range supersede {
		s.audit(ctx, firstNonEmptyStr(&r.Agent, "system"), "supersede", old, fmt.Sprintf("replaced by #%d", id))
	}
	s.autoLink(ctx, id, bank.ID, r.Text, vec, close)
	f, err := s.GetFact(ctx, id)
	s.changed()
	return &StoreResult{Fact: f, Superseded: append(append([]int64{}, supersede...), ruleSup...)}, err
}

type cand struct {
	id       int64
	bankID   int64
	text     string
	vec      []float32
	model    string // the embedding model that produced vec ("" = unlabeled legacy row)
	rank     float64
	lastUsed *time.Time
	created  time.Time
	hits     int
	conf     float64
	pinned   bool
	value    float64
	// contested: a live fact contradicts this one; userConfirmed: the user vouched for it
	contested, userConfirmed bool
	// stale: a conclusion with a retired premise somewhere beneath it
	stale bool
}

// vecSims asks pgvector for the nearest facts to qv: id → cosine similarity.
// vecSims asks pgvector for the nearest facts to qv, restricted to vectors from the current embedding model
// (or with no recorded model — legacy rows from before this tracking existed). Matching dimensions alone
// does not make two models' vectors comparable, so a bare dimension check is not enough once a fact could
// have been embedded by a different model than the one now configured.
func (s *Service) vecSims(ctx context.Context, bankIDs []int64, history bool, qv []float32, limit int) map[int64]float64 {
	out := map[int64]float64{}
	lit := db.VectorLiteral(qv)
	if lit == "" {
		return out
	}
	model := s.embedModel(ctx)
	rows, err := s.db.Query(ctx, `SELECT id, 1 - (vec <=> $1::vector) FROM memory_facts
		WHERE (bank_id=ANY($2) OR id IN (SELECT fact_id FROM memory_fact_banks WHERE bank_id=ANY($2))) AND ($3 OR valid_to IS NULL) AND status<>'proposed' AND vec IS NOT NULL AND vector_dims(vec)=$4 AND (embed_model='' OR embed_model=$6)
		ORDER BY vec <=> $1::vector LIMIT $5`, lit, bankIDs, history, len(qv), limit, model)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var sim float64
		if rows.Scan(&id, &sim) == nil {
			out[id] = sim
		}
	}
	return out
}

// candidates is the "floor": the highest-ranked/most-recently-used facts, capped at limit. On its own this
// is a popularity pre-filter (see gatherCandidates for why that alone is not enough); it exists so a vague
// query, or a bank with no strong text/vector match at all, still behaves the way it always has.
func (s *Service) candidates(ctx context.Context, bankIDs []int64, history bool, limit int) ([]cand, error) {
	emb := "embedding"
	if s.VectorOn {
		emb = "NULL::bytea" // similarity is computed by Postgres; don't ship vectors
	}
	sql := `SELECT id,bank_id,text,` + emb + `,rank,last_used,created_at,hits,confidence,embed_model,pinned,value_ratio,` + candExtra + ` FROM memory_facts WHERE (bank_id=ANY($1) OR id IN (SELECT fact_id FROM memory_fact_banks WHERE bank_id=ANY($1)))`
	if !history {
		sql += ` AND valid_to IS NULL`
	}
	sql += ` AND status<>'proposed' ORDER BY rank DESC, id DESC LIMIT $2`
	rows, err := s.db.Query(ctx, sql, bankIDs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCands(rows)
}

// candidatesByIDs fetches full candidate rows for an exact id list (the union gatherCandidates assembles).
func (s *Service) candidatesByIDs(ctx context.Context, ids []int64) ([]cand, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	emb := "embedding"
	if s.VectorOn {
		emb = "NULL::bytea"
	}
	rows, err := s.db.Query(ctx, `SELECT id,bank_id,text,`+emb+`,rank,last_used,created_at,hits,confidence,embed_model,pinned,value_ratio,`+candExtra+` FROM memory_facts WHERE id=ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCands(rows)
}

// candExtra: whether the user vouched for the fact, and whether a live fact contradicts it.
var candExtra = `confirmation='user_confirmed',EXISTS(SELECT 1 FROM memory_links ck JOIN memory_facts co ON co.id=CASE WHEN ck.a=memory_facts.id THEN ck.b ELSE ck.a END WHERE (ck.a=memory_facts.id OR ck.b=memory_facts.id) AND ck.kind='contradicts' AND co.valid_to IS NULL AND co.status<>'proposed'),` + staleConclusionExpr("memory_facts")

func scanCands(rows pgx.Rows) ([]cand, error) {
	var out []cand
	for rows.Next() {
		var c cand
		var emb []byte
		var rk, cf, vr float32
		if err := rows.Scan(&c.id, &c.bankID, &c.text, &emb, &rk, &c.lastUsed, &c.created, &c.hits, &cf, &c.model, &c.pinned, &vr, &c.userConfirmed, &c.contested, &c.stale); err != nil {
			return nil, err
		}
		c.vec, c.rank, c.conf, c.value = decodeVec(emb), float64(rk), float64(cf), float64(vr)
		out = append(out, c)
	}
	return out, rows.Err()
}

const (
	candTextLimit = 300 // best matches from Postgres's own text index (tsv)
	candRankFloor = 300 // the "floor" component: highest-ranked/most-used facts regardless of match
	candMaxTotal  = 1200
)

// gatherCandidates builds the candidate pool for near-neighbour search (Store's dedup/correction check) and
// retrieval (Find) from the union of three DB-side sources, instead of one popularity pre-filter capped at a
// fixed size: the nearest by vector (pgSims, already computed by the caller), the best by Postgres's own
// text index, and a smaller "floor" of the highest-ranked/most-recently-used facts. A fact outside the old
// flat top-N-by-rank window could never be found even when it was an excellent vector or text match for the
// query — that was the actual bug; this fixes it by letting relevance (not popularity) decide who is even in
// the running, while the floor keeps existing "browse by rank" behaviour for queries with no strong match.
func (s *Service) gatherCandidates(ctx context.Context, bankIDs []int64, history bool, query string, pgSims map[int64]float64) ([]cand, error) {
	seen := map[int64]bool{}
	order := make([]int64, 0, candMaxTotal)
	add := func(ids []int64) {
		for _, id := range ids {
			if !seen[id] && len(order) < candMaxTotal {
				seen[id] = true
				order = append(order, id)
			}
		}
	}
	if len(pgSims) > 0 {
		vids := make([]int64, 0, len(pgSims))
		for id := range pgSims {
			vids = append(vids, id)
		}
		add(vids)
	}
	add(s.textCandidateIDs(ctx, bankIDs, history, query, candTextLimit))
	floor, err := s.candidates(ctx, bankIDs, history, candRankFloor)
	if err != nil {
		return nil, err
	}
	floorIDs := make([]int64, len(floor))
	for i, c := range floor {
		floorIDs[i] = c.id
	}
	add(floorIDs)
	return s.candidatesByIDs(ctx, order)
}

// textCandidateIDs finds facts via Postgres's own generated tsvector column and its GIN index (memory_facts_tsv_idx)
// — a real DB-side relevance search, rather than downloading every candidate row to rank in Go with the
// in-process textmatch package (which is still used afterwards to SCORE this now-focused set consistently).
func (s *Service) textCandidateIDs(ctx context.Context, bankIDs []int64, history bool, query string, limit int) []int64 {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	sql := `SELECT f.id FROM memory_facts f, plainto_tsquery('simple', $1) q WHERE (f.bank_id=ANY($2) OR f.id IN (SELECT fact_id FROM memory_fact_banks WHERE bank_id=ANY($2))) AND f.status<>'proposed' AND f.tsv @@ q`
	if !history {
		sql += ` AND f.valid_to IS NULL`
	}
	sql += ` ORDER BY ts_rank(f.tsv, q) DESC LIMIT $3`
	rows, err := s.db.Query(ctx, sql, q, bankIDs, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// normFactText normalizes a fact's text for exact-duplicate comparison (case and whitespace only — this is
// deliberately NOT fuzzy; anything more forgiving belongs to the same/update/contradiction classifier).
func normFactText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func jaccard(a, b string) float64 {
	ta, tb := textmatch.Tokens(a), textmatch.Tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	set := map[string]bool{}
	for _, t := range ta {
		set[t] = true
	}
	inter := 0
	seen := map[string]bool{}
	for _, t := range tb {
		if set[t] && !seen[t] {
			inter++
			seen[t] = true
		}
	}
	union := len(set)
	for _, t := range tb {
		if !set[t] {
			union++
			set[t] = true
		}
	}
	return float64(inter) / float64(union)
}

// ── retrieval ───────────────────────────────────────────────────────────────

type FindReq struct {
	Query   string
	Banks   []string // specs; empty → caller-provided defaults are expected
	Agent   string
	K       int
	History bool // include superseded facts
	MinRel  float64
	NoLinks bool // do not follow links to related facts
	Deep    bool // rerank the best candidates with the fast model (slower, more precise)
	// Scope names the task (or chat-day) this retrieval serves: a fact is reinforced at most once per scope, so
	// being retrieved again and again does not by itself raise its rank. Empty = reinforce on every call.
	Scope string
	// NoReinforce: a read-only look (coverage checks); nothing is reinforced and no links are strengthened.
	NoReinforce bool
}

// effRank applies time decay to a fact's rank: unused facts fade slowly (half-life 120 days). A pinned fact
// is exempt entirely — the user's own standing say that it matters, not something usage should erode.
func effRank(rank float64, last *time.Time, created time.Time, pinned bool) float64 {
	if pinned {
		return math.Max(0.3, rank)
	}
	ref := created
	if last != nil {
		ref = *last
	}
	days := time.Since(ref).Hours() / 24
	return math.Max(0.3, rank*math.Pow(0.5, days/120))
}

// lexCovRef is the query-coverage (idf-weighted, see textmatch.Hit.Cov) a fact must carry to earn
// full lexical credit in Find. Below it credit falls proportionally — one common word shared with
// an eight-word query is no longer a match that beats the relevance bar.
const lexCovRef = 0.35

// relevanceGate collapses the usage-rank/confidence boost toward irrelevance: a marginal hit must not
// ride its popularity past a real match. At the relevance bar the gate is 0.6 (the boost cut to almost
// nothing); a match a third above the bar earns it whole. This is what kept surfacing a well-worn
// irrelevant fact — same subject as the query, nothing to do with it — for every loosely-related search.
func relevanceGate(rel, minRel float64) float64 {
	return 0.6 + 0.4*math.Min(1, math.Max(0, (rel-minRel)/0.3))
}

// Find retrieves the best facts across banks: cosine similarity when embeddings
// are available (BM25 otherwise), weighted by decayed usage rank.
// scoredIdx is a candidate (index into the candidate list) with its final score.
type scoredIdx struct {
	i     int
	score float64
}

func (s *Service) Find(ctx context.Context, r FindReq) ([]Fact, error) {
	if r.K <= 0 || r.K > 50 {
		r.K = 8
	}
	if r.MinRel == 0 {
		r.MinRel = 0.28
	}
	s.sweepExpired(ctx)
	var ids []int64
	for _, spec := range r.Banks {
		b, err := s.BankBySpec(ctx, spec, r.Agent, false)
		if err != nil {
			continue // unknown banks are simply empty
		}
		ids = append(ids, b.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var qv []float32
	if s.llm.HasEmbedding(ctx) {
		ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if v, err := s.llm.Embed(ectx, "", []string{r.Query}); err == nil && len(v) > 0 {
			qv = normalize(v[0])
		}
		cancel()
	}
	var pgSims map[int64]float64
	if s.VectorOn && qv != nil {
		pgSims = s.vecSims(ctx, ids, r.History, qv, 300)
	}
	// candidates come from relevance (vector-nearest ∪ text-index-nearest), not a popularity pre-filter — a
	// fact outside the old top-N-by-rank window could never be found even as a strong match (see gatherCandidates).
	cands, err := s.gatherCandidates(ctx, ids, r.History, r.Query, pgSims)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	rel := make([]float64, len(cands))
	// lexical relevance for facts without vectors (or all, when no query vector) — scored in-process on this
	// now DB-narrowed candidate set, same as before; only which facts get here has changed.
	docs := make([]string, len(cands))
	for i, c := range cands {
		docs[i] = c.text
	}
	lex := map[int]float64{}
	if hits := textmatch.Rank(r.Query, docs, 0); len(hits) > 0 {
		top := hits[0].Score
		for _, h := range hits {
			// The lexical lane used to be top-normalized only: the best weak match always scored 1.0,
			// so a popularity-floor fact sharing one common word with a thin new-conversation query
			// sailed past the relevance bar on rank alone — the "facts that have nothing to do with
			// this chat" effect. Credit now scales with absolute coverage (the fraction of the
			// query's idf mass the fact carries): full credit at lexCovRef, proportional below, so
			// the lexical lane can still find exact names and ids but can no longer promote a
			// fact that touches one common token of an otherwise unrelated query.
			lex[h.Index] = (h.Score / top) * math.Min(1, h.Cov/lexCovRef)
		}
	}
	sem := make([]float64, len(cands)) // -1: no semantic signal for this fact
	for i, c := range cands {
		sem[i] = -1
		switch {
		case pgSims != nil:
			if v, ok := pgSims[c.id]; ok {
				sem[i] = v
				rel[i] = math.Max(v, 0.6*lex[i])
			} else {
				rel[i] = 0.75 * lex[i]
			}
		case qv != nil && c.vec != nil:
			sem[i] = Dot(qv, c.vec)
			rel[i] = math.Max(sem[i], 0.6*lex[i])
		default:
			rel[i] = 0.75 * lex[i]
		}
	}
	// Reciprocal rank fusion of the semantic and the keyword ranking among the facts that pass the relevance bar:
	// a fact that both signals like beats one that only a single signal loves, whatever their raw scales.
	fused := fuseRanks(rel, sem, lex, r.MinRel)
	var sc []scoredIdx
	for i, c := range cands {
		if rel[i] < r.MinRel {
			continue
		}
		w := 0.8 + 0.2*math.Min(effRankConfirmed(c.rank, c.lastUsed, c.created, c.pinned, c.userConfirmed), 3)
		w *= 0.85 + 0.15*c.conf/0.7
		w *= relevanceGate(rel[i], r.MinRel)
		if c.contested {
			w *= contestedWeight
		}
		if c.stale {
			w *= staleWeight
		}
		w *= 0.9 + 0.1*c.value // durable facts (a standing attribute) edge out equally-relevant transient ones
		sc = append(sc, scoredIdx{i, (0.55*rel[i] + 0.45*fused[i]) * w})
	}
	sort.Slice(sc, func(a, b int) bool { return sc[a].score > sc[b].score })
	if r.Deep && len(sc) > 1 { // let the model reorder the best few by real usefulness for the query
		sc = s.rerank(ctx, r.Query, cands, sc, r.K)
	}
	if len(sc) > r.K {
		if r.Deep { // the model already chose the order; just cut
			sc = sc[:r.K]
		} else { // drop near-duplicates so the K slots carry different information
			sc = mmrSelect(cands, sc, r.K)
		}
	}
	if len(sc) == 0 {
		return nil, nil
	}
	pick := make([]int64, len(sc))
	scores := map[int64]float64{}
	for i, x := range sc {
		pick[i] = cands[x.i].id
		scores[pick[i]] = x.score
	}
	var linked []Fact
	if !r.History && !r.NoReinforce {
		s.strengthen(ctx, s.reinforceUse(ctx, pick, r.Scope))
		if !r.NoLinks {
			linked = s.expand(ctx, scores, ids, min(maxExpansion, max(1, r.K/2)))
		}
	}
	rows, err := s.db.Query(ctx, `SELECT `+factCols+` FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id WHERE f.id=ANY($1)`, pick)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]Fact{}
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		byID[f.ID] = f
	}
	var out []Fact
	for _, x := range sc {
		f := byID[cands[x.i].id]
		f.Score = math.Round(x.score*1000) / 1000
		f.Rel = math.Round(rel[x.i]*1000) / 1000
		out = append(out, f)
	}
	return append(out, linked...), rows.Err()
}

// Feedback nudges a fact's rank: useful facts are surfaced more, wrong ones fade.
func (s *Service) Feedback(ctx context.Context, id int64, useful bool) error {
	d := 0.4
	if !useful {
		d = -0.6
	}
	_, err := s.db.Exec(ctx, `UPDATE memory_facts SET rank=GREATEST(0.05,LEAST(rank+$2,5)), last_used=now() WHERE id=$1`, id, float32(d))
	return err
}

// Reindex re-embeds every fact (after switching embedding models).
func (s *Service) Reindex(ctx context.Context) (int, error) {
	if !s.llm.HasEmbedding(ctx) {
		return 0, errors.New("no embedding model configured")
	}
	rows, err := s.db.Query(ctx, `SELECT id,text FROM memory_facts ORDER BY id`)
	if err != nil {
		return 0, err
	}
	type it struct {
		id   int64
		text string
	}
	var items []it
	for rows.Next() {
		var x it
		if err := rows.Scan(&x.id, &x.text); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, x)
	}
	rows.Close()
	n := 0
	for i := 0; i < len(items); i += 32 {
		end := min(i+32, len(items))
		texts := make([]string, 0, end-i)
		for _, x := range items[i:end] {
			texts = append(texts, x.text)
		}
		model := s.embedModel(ctx)
		vs, err := s.llm.Embed(ctx, model, texts)
		if err != nil {
			return n, err
		}
		for j, v := range vs {
			if err := s.setEmbedding(ctx, items[i+j].id, items[i+j].text, encodeVec(normalize(v)), model); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
