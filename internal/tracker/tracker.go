// Package tracker is the trackers feature of the memory model: named tables of
// typed rows an agent refreshes by submitting snapshots. One snapshot is one
// atomic, idempotent run — a complete one marks rows it did not see *missing*
// ("not observed", never "ceased to exist": rows stay), a partial one leaves
// absent rows alone — and the diff between snapshots becomes row events.
// Alerts are deterministic three-valued conditions on the typed columns,
// evaluated inside the same transaction and never by a model: they fire only
// on a real transition (false→true, unknown→true) and never treat an unobserved
// value as false, so an agent that could not read a column this round leaves
// the alert state alone instead of clearing it.
//
// Everything a snapshot does — row writes, events, alert transitions —
// happens in one transaction, and the Notify/Brief callbacks and the
// OnEvents hook run only after it commits; a notification — and a dispatched
// event just as much — therefore always names something that is durably true.
package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/db"
	"atlas/internal/textutil"
)

// Column is one typed column of a tracker; the key column is one of them.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"` // "text" | "number" | "bool"; the key column is one of the columns
}

// Tracker is a named table of rows: its schema plus which column is the key.
type Tracker struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	KeyCol      string    `json:"key"`
	Columns     []Column  `json:"columns"` // includes the key column
	UpdatedAt   time.Time `json:"updated_at"`
}

// View is a tracker with the numbers the list page wants in one query.
type View struct {
	Tracker
	Rows        int        `json:"rows"` // live (non-missing) rows
	MissingRows int        `json:"missing_rows"`
	Alerts      int        `json:"alerts"` // alert count on this tracker
	LastEventAt *time.Time `json:"last_event_at"`
}

// RowInput is one row in a submitted snapshot: the key plus raw values for the
// non-key columns, coerced before anything is stored.
type RowInput struct {
	Key    string         `json:"key"`
	Values map[string]any `json:"values"` // column name → raw value, for the NON-key columns
}

// Row is one stored tracker row. Values holds the coerced non-key columns; a
// column absent from it is unobserved (kept from the previous round, never
// null).
type Row struct {
	Key          string         `json:"key"`
	Values       map[string]any `json:"values"` // coerced values, includes non-key columns
	Missing      bool           `json:"missing"`
	MissingSince *time.Time     `json:"missing_since"`
	FirstSeen    time.Time      `json:"first_seen"`
	LastSeen     *time.Time     `json:"last_seen"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// Event is one thing a snapshot observed happening to a row — or one alert
// firing. Detail is the one human line the briefing and notifications carry.
type Event struct {
	ID        int64          `json:"id"`
	Kind      string         `json:"kind"` // "added" | "changed" | "missing" | "back" | "alert"
	Key       string         `json:"key"`
	Detail    string         `json:"detail"` // one human line, e.g. "price: 599 → 649" or "nvr: ms 14 > 10 (was 8)"
	Data      map[string]any `json:"data"`   // e.g. {"ms": {"from": 8, "to": 14}} or for alerts {"value": 14, "target": 10}
	CreatedAt time.Time      `json:"created_at"`
}

// Alert is one deterministic condition on a typed column. State is three-valued
// — "unknown" until the column is observed, and unobserved rounds never move
// it — so the first real observation that the condition holds can fire.
type Alert struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Key         string     `json:"key"` // empty = all rows
	Column      string     `json:"column"`
	Op          string     `json:"op"`    // number: eq ne lt le gt ge · text: eq ne contains · bool: eq
	Value       string     `json:"value"` // text-encoded comparison value, coerced at evaluation
	State       string     `json:"state"` // "unknown" | "false" | "true"
	FiredCount  int        `json:"fired_count"`
	LastFiredAt *time.Time `json:"last_fired_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

// FiredAlert is one alert that fired in a snapshot, with the line it fired on.
type FiredAlert struct {
	Alert  Alert  `json:"alert"`
	Detail string `json:"detail"`
}

// SnapResult is the receipt of one snapshot run.
type SnapResult struct {
	Added   int          `json:"added"`
	Changed int          `json:"changed"`
	Missing int          `json:"missing"`
	Back    int          `json:"back"`
	Errors  []string     `json:"errors"`
	Fired   []FiredAlert `json:"fired"`
}

// Service stores trackers and runs their snapshots. A single Service is safe
// for concurrent use: it holds no state beyond the pool.
type Service struct {
	DB *pgxpool.Pool
	// OnChange tells clients to reload committed tracker state, even when a snapshot has no differences.
	OnChange func(id int64)
	// Notify and Brief receive one call per fired alert; title "Tracker <name>: <alert name>",
	// body the one-line detail. Brief also receives the alert's stable subject key, so the app
	// can supersede the still-unread briefing an earlier firing of the same alert filed.
	// Either may be nil: firing works regardless.
	Notify func(title, body string)
	Brief  func(subject, title, body string)
	// OnEvents is the app's event dispatch — event-triggered intents hang
	// off it. One synchronous call per committed run, after its transaction
	// commits (never inside it: a dispatched intent must act on a durably
	// true fact, like a notification), with every event that run produced
	// in creation order: added/changed/missing/back from the rows,
	// "removed" from RemoveRow, and the alert events a snapshot fired.
	// Nil means "not installed" (runs work regardless), and a run that
	// produced no events never calls it.
	OnEvents func(t *Tracker, events []Event)
}

// New returns a tracker service keeping its tables in db.
func New(db *pgxpool.Pool) *Service {
	return &Service{DB: db}
}

// Column types and the operators each accepts. Anything else is rejected at
// creation (types) or when the alert is added (operators), so the evaluation
// loop only ever sees the well-formed combinations.
const (
	typeText   = "text"
	typeNumber = "number"
	typeBool   = "bool"
	typeHref   = "href"  // an absolute http(s) link — the UI renders it as one
	typeImage  = "image" // an absolute http(s) image URL — the UI renders a thumbnail, click for the full image
)

var opsByType = map[string][]string{
	typeNumber: {"eq", "ne", "lt", "le", "gt", "ge"},
	typeText:   {"eq", "ne", "contains"},
	typeBool:   {"eq"},
	typeHref:   {"eq", "ne", "contains"},
	typeImage:  {"eq", "ne", "contains"},
}

// sqler is the slice of pgx the loaders need; both the pool and a transaction
// satisfy it, so evaluate-seeding reads and in-transaction reads share code.
type sqler interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// typeOf returns the declared type of a column name, or "" when the tracker has
// no such column.
func (t *Tracker) typeOf(name string) (string, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c.Type, true
		}
	}
	return "", false
}

// ── schema ───────────────────────────────────────────────────────────────────

const trackerCols = `id, name, description, key_col, columns, updated_at`

func scanTracker(r interface{ Scan(dest ...any) error }) (*Tracker, error) {
	var t Tracker
	var cols []byte
	if err := r.Scan(&t.ID, &t.Name, &t.Description, &t.KeyCol, &cols, &t.UpdatedAt); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(cols, &t.Columns)
	if t.Columns == nil {
		t.Columns = []Column{}
	}
	return &t, nil
}

// Create stores a new tracker. The name and every column name are trimmed (a
// schema full of trailing spaces would be a forever-bug), column names must be
// unique, types must be one of text, number, bool, href or image, and the key
// column must be among the columns — the rest of the package indexes by it.
func (s *Service) Create(ctx context.Context, name, description, keyCol string, cols []Column) (*Tracker, error) {
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if name == "" {
		return nil, errors.New("tracker name is required")
	}
	if len(cols) < 1 {
		return nil, errors.New("a tracker needs at least one column")
	}
	keyCol = strings.TrimSpace(keyCol)
	seen := map[string]bool{}
	for i := range cols {
		cols[i].Name = strings.TrimSpace(cols[i].Name)
		if cols[i].Name == "" {
			return nil, fmt.Errorf("tracker %q: column %d has no name", name, i+1)
		}
		if seen[cols[i].Name] {
			return nil, fmt.Errorf("tracker %q: duplicate column %q", name, cols[i].Name)
		}
		seen[cols[i].Name] = true
		if !validType(cols[i].Type) {
			return nil, fmt.Errorf("tracker %q: column %q has unknown type %q (text, number, bool, href or image)", name, cols[i].Name, cols[i].Type)
		}
	}
	if !seen[keyCol] {
		return nil, fmt.Errorf("tracker %q: key column %q is not among the columns", name, keyCol)
	}
	var dup bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trackers WHERE name = $1)`, name).Scan(&dup); err != nil {
		return nil, err
	}
	if dup {
		return nil, fmt.Errorf("tracker %q already exists", name)
	}
	schema, err := json.Marshal(cols)
	if err != nil {
		return nil, err
	}
	t, err := scanTracker(s.DB.QueryRow(ctx, `
		INSERT INTO trackers (name, description, key_col, columns) VALUES ($1, $2, $3, $4)
		RETURNING `+trackerCols, name, description, keyCol, schema))
	if err != nil {
		if db.IsUnique(err) { // a concurrent create beat us to the name
			return nil, fmt.Errorf("tracker %q already exists", name)
		}
		return nil, err
	}
	s.changed(t.ID)
	return t, nil
}

func (s *Service) changed(id int64) {
	if s.OnChange == nil {
		return
	}
	defer func() { _ = recover() }()
	s.OnChange(id)
}

// validType guards the column types a tracker may declare; the list is one
// with coerceValue's switch and opsByType, so every well-formed schema has
// coercion rules and comparison operators.
func validType(typ string) bool {
	return typ == typeText || typ == typeNumber || typ == typeBool || typ == typeHref || typ == typeImage
}

// ByName loads a tracker by its (case-sensitive) name.
func (s *Service) ByName(ctx context.Context, name string) (*Tracker, error) {
	t, err := scanTracker(s.DB.QueryRow(ctx, `SELECT `+trackerCols+` FROM trackers WHERE name = $1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tracker %q not found", name)
	}
	return t, err
}

// ByID loads a tracker by id.
func (s *Service) ByID(ctx context.Context, id int64) (*Tracker, error) {
	t, err := scanTracker(s.DB.QueryRow(ctx, `SELECT `+trackerCols+` FROM trackers WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tracker id %d not found", id)
	}
	return t, err
}

// RemoveTracker deletes the tracker; rows, events and alerts cascade. The rows
// stop being interesting as a set, so nothing is kept missing — the events are
// history, not the table, and they go too.
func (s *Service) RemoveTracker(ctx context.Context, t *Tracker) error {
	tag, err := s.DB.Exec(ctx, `DELETE FROM trackers WHERE id = $1`, t.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("tracker id %d not found", t.ID)
	}
	s.changed(t.ID)
	return nil
}

// ── coercion ────────────────────────────────────────────────────────────────

// coerceValue coerces one raw value to the column's type. Numbers accept JSON
// numbers and numeric strings, bools accept bool, 1/0 numbers and
// "true"/"false", text accepts text — a text column holds text, and the tool
// layer that marshals agent input can always quote a number. Everything else
// is a row error, not a silent stringification.
func coerceValue(typ string, v any) (any, error) {
	switch typ {
	case typeNumber:
		switch n := v.(type) {
		case float64:
			return n, nil
		case float32:
			return float64(n), nil
		case int:
			return float64(n), nil
		case int64:
			return float64(n), nil
		case json.Number:
			if f, err := n.Float64(); err == nil {
				return f, nil
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
				return f, nil
			}
		}
		return nil, fmt.Errorf("not a number: %v", v)
	case typeBool:
		switch b := v.(type) {
		case bool:
			return b, nil
		case float64:
			if b == 1 {
				return true, nil
			}
			if b == 0 {
				return false, nil
			}
		case int:
			if b == 1 {
				return true, nil
			}
			if b == 0 {
				return false, nil
			}
		case string:
			switch strings.ToLower(strings.TrimSpace(b)) {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
		}
		return nil, fmt.Errorf("not a bool: %v", v)
	case typeText:
		if s, ok := v.(string); ok {
			return s, nil
		}
		return nil, fmt.Errorf("not text: %v", v)
	case typeHref, typeImage:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("not a link: %v", v)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return "", nil // empty = "no link", an observed absence like text's
		}
		if u, err := url.ParseRequestURI(s); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("not an absolute http(s) link: %q", s)
		}
		return s, nil
	}
	return nil, fmt.Errorf("unknown column type %q", typ)
}

// renderVal renders a value for a human detail line: numbers plain, bools
// plain, text quoted (the delimiter keeps "a → b" readable), an absent value
// as "none".
func renderVal(v any) string {
	switch x := v.(type) {
	case nil:
		return "none"
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case string:
		return strconv.Quote(x)
	default:
		return fmt.Sprint(x)
	}
}

// equalVal compares a stored (jsonb-decoded) value with a coerced one.
func equalVal(a, b any) bool {
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case nil:
		return b == nil
	}
	return false
}

// opSymbol renders an operator for a detail line: "nvr: ms 14 > 10" reads.
var opSymbols = map[string]string{
	"eq": "=", "ne": "!=", "lt": "<", "le": "<=", "gt": ">", "ge": ">=",
}

// opHolds evaluates a well-formed (column-type, op) pair against a coerced
// value and target. It assumes the pair was validated at AlertAdd; an
// ill-formed combination simply does not hold.
func opHolds(op string, v, target any) bool {
	switch tv := target.(type) {
	case float64:
		f, ok := v.(float64)
		if !ok {
			return false
		}
		switch op {
		case "eq":
			return f == tv
		case "ne":
			return f != tv
		case "lt":
			return f < tv
		case "le":
			return f <= tv
		case "gt":
			return f > tv
		case "ge":
			return f >= tv
		}
	case bool:
		b, ok := v.(bool)
		return ok && op == "eq" && b == tv
	case string:
		s, ok := v.(string)
		if !ok {
			return false
		}
		switch op {
		case "eq":
			return s == tv
		case "ne":
			return s != tv
		case "contains":
			return strings.Contains(s, tv)
		}
	}
	return false
}

// ── snapshot ─────────────────────────────────────────────────────────────────

// rowState is the in-transaction picture of one stored row: its coerced values
// and whether it is missing. The snapshot keeps this map in step with its
// writes so alert evaluation sees exactly what will commit.
type rowState struct {
	values  map[string]any
	missing bool
}

// loadStates reads the tracker's rows. With lock=true the read takes the row
// locks (SELECT … FOR UPDATE) so two overlapping snapshots of one tracker
// serialize instead of racing each other's diff.
func loadStates(ctx context.Context, q sqler, trackerID int64, lock bool) (map[string]rowState, error) {
	query := `SELECT key, "values", missing FROM tracker_rows WHERE tracker_id = $1`
	if lock {
		query += ` FOR UPDATE`
	}
	rows, err := q.Query(ctx, query, trackerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]rowState{}
	for rows.Next() {
		var key string
		var vals []byte
		var missing bool
		if err := rows.Scan(&key, &vals, &missing); err != nil {
			return nil, err
		}
		var m map[string]any
		_ = json.Unmarshal(vals, &m)
		if m == nil {
			m = map[string]any{}
		}
		out[key] = rowState{values: m, missing: missing}
	}
	return out, rows.Err()
}

// inputRow is one row of the submitted snapshot after coercion: either usable
// values, or the reason it is rejected.
type inputRow struct {
	key  string
	vals map[string]any
	err  string
}

// prepare coerces and deduplicates the input rows. Rules that shape the result
// of a bumpy submit (documented rather than hidden):
//   - an empty key rejects that one row (named by its position);
//   - the key column appearing in Values is ignored — the row's Key is the key;
//   - a null value is unobserved, like an absent one;
//   - a row naming a column the tracker does not have, or a value that cannot
//     be coerced, is rejected whole — recorded in Errors, not half-applied —
//     and the rest of the snapshot proceeds;
//   - a key submitted twice keeps its last occurrence.
//
// Rejected keys still count as seen: a complete snapshot does not vanish a
// row whose update failed — the error is the agent's to fix, not the stored
// row's to suffer.
func prepare(t *Tracker, rows []RowInput) (in []inputRow, seen map[string]bool, errs []string) {
	seen = map[string]bool{}
	for _, r := range rows {
		e := inputRow{key: strings.TrimSpace(r.Key), vals: map[string]any{}}
		if e.key == "" {
			e.err = "empty key"
		} else {
			var unknown []string
			var bad []string
			for name, raw := range r.Values {
				if raw == nil || name == t.KeyCol {
					continue
				}
				typ, ok := t.typeOf(name)
				if !ok {
					unknown = append(unknown, name)
					continue
				}
				v, err := coerceValue(typ, raw)
				if err != nil {
					bad = append(bad, fmt.Sprintf("column %q: %v", name, err))
					continue
				}
				e.vals[name] = v
			}
			sort.Strings(unknown) // stable message regardless of map order
			if len(unknown) > 0 {
				quoted := make([]string, len(unknown))
				for i, u := range unknown {
					quoted[i] = strconv.Quote(u)
				}
				e.err = "unknown column " + strings.Join(quoted, ", ")
			} else if len(bad) > 0 {
				e.err = strings.Join(bad, "; ")
			}
		}
		seen[e.key] = true
		if i, dup := index(in, e.key); dup {
			in[i] = e // last occurrence wins
		} else {
			in = append(in, e)
		}
	}
	for _, e := range in {
		if e.err != "" {
			errs = append(errs, fmt.Sprintf("row %q: %s", e.key, e.err))
		}
	}
	return in, seen, errs
}

func index(in []inputRow, key string) (int, bool) {
	for i := range in {
		if in[i].key == key {
			return i, true
		}
	}
	return 0, false
}

// diff is one observed column that differs from the stored value.
type diff struct {
	col  string
	from any
	to   any
}

// rowDiffs compares the coerced input with the stored values, in schema order,
// over the columns this submit actually observed. Columns absent from the
// input are unobserved — kept, never diffed.
func rowDiffs(t *Tracker, stored, observed map[string]any) []diff {
	var out []diff
	for _, c := range t.Columns {
		if c.Name == t.KeyCol {
			continue
		}
		v, ok := observed[c.Name]
		if !ok {
			continue
		}
		old, had := stored[c.Name]
		if !had || !equalVal(old, v) {
			out = append(out, diff{col: c.Name, from: old, to: v})
		}
	}
	return out
}

func diffLine(ds []diff) string {
	parts := make([]string, len(ds))
	for i, d := range ds {
		parts[i] = fmt.Sprintf("%s: %s → %s", d.col, renderVal(d.from), renderVal(d.to))
	}
	return strings.Join(parts, "; ")
}

func diffData(ds []diff) map[string]any {
	data := map[string]any{}
	for _, d := range ds {
		data[d.col] = map[string]any{"from": d.from, "to": d.to}
	}
	return data
}

// merge overlays the observed columns on the stored ones, so an unobserved
// column keeps its previous value instead of being nulled out.
func merge(stored, observed map[string]any) map[string]any {
	out := make(map[string]any, len(stored)+len(observed))
	for k, v := range stored {
		out[k] = v
	}
	for k, v := range observed {
		out[k] = v
	}
	return out
}

// addEventRet writes one event — row or alert — and returns it with its id
// and created_at: every caller wants the event back (the snapshot batches the
// run's events for OnEvents; RemoveRow hands its caller the event it made).
func addEventRet(ctx context.Context, tx pgx.Tx, trackerID int64, kind, key, detail string, data map[string]any) (*Event, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var ev Event
	err = tx.QueryRow(ctx, `
		INSERT INTO tracker_events (tracker_id, kind, key, detail, data)
		VALUES ($1, $2, $3, $4, $5) RETURNING id, created_at`,
		trackerID, kind, key, detail, b).Scan(&ev.ID, &ev.CreatedAt)
	if err != nil {
		return nil, err
	}
	ev.Kind, ev.Key, ev.Detail, ev.Data = kind, key, detail, data
	return &ev, nil
}

// Snapshot applies one submitted snapshot in a single transaction: coerced row
// foldAt is the row count at which one run's missing (or pure-back) events collapse into a single
// summary event. A row or two going missing is news; five or more at once is a scrape that broke —
// and a flaky source oscillates, marking a batch missing and returning it unchanged, over and
// over. Per-row events for that bloat the tracker's events window (and the table under it) and
// push out the changes the list exists to show. The rows themselves still carry the per-row truth
// (missing, missing_since), so folding loses nothing; the keys ride along in the event's data.
const foldAt = 5

// writes, the events they produce, missing-marking for a complete snapshot,
// and the alert transitions — all or nothing. Identical re-submissions
// produce zero events. The Notify and Brief callbacks run after the commit,
// one call per fired alert; OnEvents runs there too, once, with every event
// the run produced.
func (s *Service) Snapshot(ctx context.Context, t *Tracker, rows []RowInput, complete bool) (SnapResult, error) {
	res := SnapResult{Errors: []string{}, Fired: []FiredAlert{}}
	// batch is every event this run creates, collected in creation order —
	// OnEvents gets the run's whole story once, after the commit.
	var batch []Event
	var pureBacks []string // rows returning unchanged — see foldAt
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer tx.Rollback(ctx)

	// Serialize snapshots even when no rows exist yet, and record every successful observation,
	// including an unchanged or empty snapshot. The update rolls back if the snapshot fails.
	tag, err := tx.Exec(ctx, `UPDATE trackers SET updated_at=clock_timestamp() WHERE id=$1`, t.ID)
	if err != nil {
		return res, err
	}
	if tag.RowsAffected() == 0 {
		return res, fmt.Errorf("tracker id %d not found", t.ID)
	}

	// The state this run diffs against — and the state its alerts evaluate —
	// must be the same thing, so the read takes the rows' locks and both
	// passes work on this map, kept in step with the writes.
	cur, err := loadStates(ctx, tx, t.ID, true)
	if err != nil {
		return res, err
	}
	prev := map[string]map[string]any{} // values at entry, for alert "was" context
	for k, st := range cur {
		prev[k] = st.values
	}

	in, seen, errs := prepare(t, rows)
	res.Errors = append(res.Errors, errs...)

	for _, e := range in {
		if e.err != "" {
			continue // already recorded; the rest of the snapshot proceeds
		}
		st, exists := cur[e.key]
		if !exists {
			_, err := tx.Exec(ctx, `
				INSERT INTO tracker_rows (tracker_id, key, "values") VALUES ($1, $2, $3)`,
				t.ID, e.key, mustJSON(e.vals))
			if err != nil {
				return res, err
			}
			ev, err := addEventRet(ctx, tx, t.ID, "added", e.key, "added", e.vals)
			if err != nil {
				return res, err
			}
			batch = append(batch, *ev)
			res.Added++
			cur[e.key] = rowState{values: e.vals}
			continue
		}
		diffs := rowDiffs(t, st.values, e.vals)
		merged := merge(st.values, e.vals)
		var kind, detail string
		data := map[string]any{}
		switch {
		case st.missing && len(diffs) > 0:
			kind, detail, data = "back", "back; "+diffLine(diffs), diffData(diffs)
		case st.missing:
			kind, detail = "back", "back"
		case len(diffs) > 0:
			kind, detail, data = "changed", diffLine(diffs), diffData(diffs)
		}
		if kind == "" {
			// identical re-observation: no event, but the row was seen now
			if _, err := tx.Exec(ctx, `UPDATE tracker_rows SET last_seen = now() WHERE tracker_id = $1 AND key = $2`, t.ID, e.key); err != nil {
				return res, err
			}
		} else {
			if _, err := tx.Exec(ctx, `
				UPDATE tracker_rows SET "values" = $1, missing = false, missing_since = NULL,
					last_seen = now(), updated_at = now()
				WHERE tracker_id = $2 AND key = $3`, mustJSON(merged), t.ID, e.key); err != nil {
				return res, err
			}
			if kind == "back" && len(diffs) == 0 {
				// a pure back (returned with nothing changed — the usual shape of a scrape
				// hiccup recovering) writes its event after the loop: in bulk it folds (see
				// foldAt), a handful still gets one line each
				pureBacks = append(pureBacks, e.key)
			} else {
				ev, err := addEventRet(ctx, tx, t.ID, kind, e.key, detail, data)
				if err != nil {
					return res, err
				}
				batch = append(batch, *ev)
				if kind == "changed" {
					res.Changed++
				} else {
					res.Back++
				}
			}
		}
		cur[e.key] = rowState{values: merged}
	}

	// the pure backs, folded or not (see foldAt): keys sorted so one run's event order is
	// reproducible, the same contract the missing-marking below keeps
	sort.Strings(pureBacks)
	res.Back += len(pureBacks)
	if len(pureBacks) >= foldAt {
		ev, err := addEventRet(ctx, tx, t.ID, "back", "", fmt.Sprintf("%d rows back (unchanged)", len(pureBacks)), map[string]any{"keys": pureBacks})
		if err != nil {
			return res, err
		}
		batch = append(batch, *ev)
	} else {
		for _, k := range pureBacks {
			ev, err := addEventRet(ctx, tx, t.ID, "back", k, "back", map[string]any{})
			if err != nil {
				return res, err
			}
			batch = append(batch, *ev)
		}
	}

	// A complete snapshot marks rows it did not see missing — never deletes
	// them. Keys sorted so the event order of one run is reproducible; at
	// foldAt or more rows the events collapse into one summary line (see
	// foldAt) whose data carries the keys.
	if complete {
		var toMissing []string
		for k, st := range cur {
			if !st.missing && !seen[k] {
				toMissing = append(toMissing, k)
			}
		}
		sort.Strings(toMissing)
		for _, k := range toMissing {
			if _, err := tx.Exec(ctx, `
				UPDATE tracker_rows SET missing = true, missing_since = now(), updated_at = now()
				WHERE tracker_id = $1 AND key = $2`, t.ID, k); err != nil {
				return res, err
			}
			cur[k] = rowState{values: cur[k].values, missing: true}
		}
		res.Missing += len(toMissing)
		if len(toMissing) >= foldAt {
			ev, err := addEventRet(ctx, tx, t.ID, "missing", "", fmt.Sprintf("%d rows missing", len(toMissing)), map[string]any{"keys": toMissing})
			if err != nil {
				return res, err
			}
			batch = append(batch, *ev)
		} else {
			for _, k := range toMissing {
				ev, err := addEventRet(ctx, tx, t.ID, "missing", k, "missing", map[string]any{})
				if err != nil {
					return res, err
				}
				batch = append(batch, *ev)
			}
		}
	}

	alertEvents, err := s.evaluateAlerts(ctx, tx, t, cur, prev, &res)
	if err != nil {
		return res, err
	}
	batch = append(batch, alertEvents...) // alert events are part of the run's story
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	for _, f := range res.Fired { // after the commit: a notification names a durable fact
		title := "Tracker " + t.Name + ": " + f.Alert.Name
		if s.Notify != nil {
			s.Notify(title, f.Detail)
		}
		if s.Brief != nil {
			s.Brief(alertSubject(t, f.Alert.Name), title, f.Detail)
		}
	}
	// and after it too, once, the whole batch — rows and alerts — for the
	// app to dispatch intents off the run as it happened.
	s.dispatchEvents(t, batch)
	s.changed(t.ID)
	return res, nil
}

// alertSubject is the stable key one tracker alert's briefings report on: one alert, one subject,
// so an alert that fires again supersedes the still-unread briefing the earlier firing filed.
func alertSubject(t *Tracker, alert string) string {
	return "tracker:" + strconv.FormatInt(t.ID, 10) + ":" + alert
}

// dispatchEvents is the guarded OnEvents call, the way Notify and Brief are
// guarded: nil (hook not installed) or an empty batch is simply a no-op, and
// a panicking dispatcher is survived and logged — the run is committed
// already, and a broken listener must not turn a durable success into a
// crash in whoever ran it.
func (s *Service) dispatchEvents(t *Tracker, events []Event) {
	if s.OnEvents == nil || len(events) == 0 {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tracker %q: OnEvents panicked: %v", t.Name, r)
		}
	}()
	s.OnEvents(t, events)
}

func mustJSON(v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// ── alerts ──────────────────────────────────────────────────────────────────

const alertCols = `id, name, key, "column", op, value, state, fired_count, last_fired_at, created_at`

func scanAlert(r interface{ Scan(dest ...any) error }) (Alert, error) {
	var a Alert
	err := r.Scan(&a.ID, &a.Name, &a.Key, &a.Column, &a.Op, &a.Value, &a.State, &a.FiredCount, &a.LastFiredAt, &a.CreatedAt)
	return a, err
}

func loadAlerts(ctx context.Context, q sqler, trackerID int64) ([]Alert, error) {
	rows, err := q.Query(ctx, `SELECT `+alertCols+` FROM tracker_alerts WHERE tracker_id = $1 ORDER BY id`, trackerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// evalAlert evaluates one alert over the current row states and returns the
// three-valued result plus — when it holds — the row and value that satisfy
// it. A scoped alert reads only its row; absent or missing is unknown, and a
// present row that does not observe the column is unknown too. An all-rows
// alert holds if any live row satisfies, is false once any live row observes
// the column without satisfying, and is unknown while nothing does.
func evalAlert(a Alert, cur map[string]rowState, target any) (result, satKey string, satVal any) {
	if a.Key != "" {
		st, ok := cur[a.Key]
		if !ok || st.missing {
			return "unknown", "", nil
		}
		v, ok := st.values[a.Column]
		if !ok {
			return "unknown", "", nil
		}
		if opHolds(a.Op, v, target) {
			return "true", a.Key, v
		}
		return "false", "", nil
	}
	observed := false
	for _, k := range sortedKeys(cur) { // deterministic satisfying row
		st := cur[k]
		if st.missing {
			continue
		}
		v, ok := st.values[a.Column]
		if !ok {
			continue
		}
		observed = true
		if opHolds(a.Op, v, target) {
			return "true", k, v
		}
	}
	if observed {
		return "false", "", nil
	}
	return "unknown", "", nil
}

func sortedKeys(m map[string]rowState) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// alertDetail is the line an alert event, the notification and the briefing
// all carry: "nvr: ms 14 > 10 (was 8)". The "was" names what the column held
// when this run began, when the run actually changed it. The values come from
// whatever the tracker read — a page, a feed — so each is clamped: the detail
// travels through notifications, and an unbounded page-controlled string would
// be a phishing channel (a notification that looks like it comes from the
// assistant, saying whatever the page said).
func alertDetail(a Alert, key string, value, target any, was any, had bool) string {
	var b strings.Builder
	if a.Op == "contains" {
		fmt.Fprintf(&b, "%s: %s contains %s", key, a.Column, briefVal(target))
	} else {
		fmt.Fprintf(&b, "%s: %s %s %s %s", key, a.Column, briefVal(value), opSymbols[a.Op], briefVal(target))
	}
	if had && !equalVal(was, value) {
		fmt.Fprintf(&b, " (was %s)", briefVal(was))
	}
	return b.String()
}

// briefVal renders a value for an alert line, cut to a length a notification can carry honestly.
func briefVal(v any) string { return textutil.Cut(renderVal(v), 120) }

// evaluateAlerts runs every alert of the tracker over the post-write states,
// inside the snapshot's transaction, and returns the alert events this run
// fired (the snapshot batches them for OnEvents like its own row events).
// Firing needs a real transition — false→true or unknown→true — so a
// condition that already held when the alert was created (seeded "true" at
// AlertAdd, silently) or that keeps holding never re-fires. A false result
// only moves the state, unread; an unknown result leaves the state
// untouched: unobserved is not false.
func (s *Service) evaluateAlerts(ctx context.Context, tx pgx.Tx, t *Tracker, cur map[string]rowState, prev map[string]map[string]any, res *SnapResult) ([]Event, error) {
	alerts, err := loadAlerts(ctx, tx, t.ID)
	if err != nil {
		return nil, err
	}
	var fired []Event
	for _, a := range alerts {
		typ, ok := t.typeOf(a.Column)
		if !ok {
			continue // the schema moved on; nothing to evaluate until the alert is fixed
		}
		target, err := coerceValue(typ, a.Value)
		if err != nil {
			continue // validated at add; the stored text is the truth
		}
		result, satKey, satVal := evalAlert(a, cur, target)
		switch {
		case result == "true" && a.State != "true":
			var fc int
			var lf time.Time
			if err := tx.QueryRow(ctx, `
				UPDATE tracker_alerts SET state = 'true', fired_count = fired_count + 1, last_fired_at = now()
				WHERE id = $1 RETURNING fired_count, last_fired_at`, a.ID).Scan(&fc, &lf); err != nil {
				return nil, err
			}
			firedAlert := a
			firedAlert.State = "true"
			firedAlert.FiredCount = fc
			firedAlert.LastFiredAt = &lf
			var was any
			had := false
			if pv, pok := prev[satKey]; pok {
				was, had = pv[a.Column]
			}
			detail := alertDetail(a, satKey, satVal, target, was, had)
			ev, err := addEventRet(ctx, tx, t.ID, "alert", satKey, detail, map[string]any{"value": satVal, "target": target})
			if err != nil {
				return nil, err
			}
			fired = append(fired, *ev)
			res.Fired = append(res.Fired, FiredAlert{Alert: firedAlert, Detail: detail})
		case result == "false" && a.State != "false":
			if _, err := tx.Exec(ctx, `UPDATE tracker_alerts SET state = 'false' WHERE id = $1`, a.ID); err != nil {
				return nil, err
			}
		}
	}
	return fired, nil
}

// AlertAdd stores one alert. The condition is validated against the tracker's
// schema (column exists, op fits the type, value coerces) and deduplicated by
// what it tests, not what it is called. The state is seeded from the current
// rows — a condition that already holds starts "true" without firing (no
// spam for a world that was already like this), never being observed starts
// "unknown", so the first future observation that holds can fire.
func (s *Service) AlertAdd(ctx context.Context, t *Tracker, name, key, column, op, value string) (*Alert, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("alert name is required")
	}
	key = strings.TrimSpace(key)
	column = strings.TrimSpace(column)
	value = strings.TrimSpace(value)
	typ, ok := t.typeOf(column)
	if !ok {
		return nil, fmt.Errorf("tracker %q has no column %q", t.Name, column)
	}
	if !validOp(typ, op) {
		return nil, fmt.Errorf("op %q does not fit a %s column (use %s)", op, typ, strings.Join(opsByType[typ], " "))
	}
	target, err := coerceValue(typ, value)
	if err != nil {
		return nil, fmt.Errorf("value %q does not fit a %s column: %v", value, typ, err)
	}
	var dup bool
	if err := s.DB.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM tracker_alerts WHERE tracker_id = $1 AND key = $2 AND "column" = $3 AND op = $4 AND value = $5)`,
		t.ID, key, column, op, value).Scan(&dup); err != nil {
		return nil, err
	}
	if dup {
		return nil, errors.New("alert already exists")
	}
	cur, err := loadStates(ctx, s.DB, t.ID, false)
	if err != nil {
		return nil, err
	}
	state, _, _ := evalAlert(Alert{Key: key, Column: column, Op: op}, cur, target)
	var a Alert
	err = s.DB.QueryRow(ctx, `
		INSERT INTO tracker_alerts (tracker_id, name, key, "column", op, value, state)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING `+alertCols, t.ID, name, key, column, op, value, state).Scan(
		&a.ID, &a.Name, &a.Key, &a.Column, &a.Op, &a.Value, &a.State, &a.FiredCount, &a.LastFiredAt, &a.CreatedAt)
	if err != nil {
		if db.IsUnique(err) { // a concurrent add of the same condition
			return nil, errors.New("alert already exists")
		}
		return nil, err
	}
	s.changed(t.ID)
	return &a, nil
}

func validOp(typ, op string) bool {
	for _, o := range opsByType[typ] {
		if o == op {
			return true
		}
	}
	return false
}

// RemoveAlert deletes one alert by id.
func (s *Service) RemoveAlert(ctx context.Context, id int64) error {
	var trackerID int64
	err := s.DB.QueryRow(ctx, `DELETE FROM tracker_alerts WHERE id=$1 RETURNING tracker_id`, id).Scan(&trackerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("alert id %d not found", id)
	}
	if err != nil {
		return err
	}
	s.changed(trackerID)
	return nil
}

// RemoveRow deletes one row outright — the assistant's deliberate "remove this
// item", distinct from a complete snapshot marking it missing (rows keep, a
// removal goes). The action is written as a "removed" event carrying the last
// known values, so the log shows what went and when; the row only comes back
// if a later snapshot lists it again. The event reaches the tool layer as
// the return value and OnEvents as a one-event batch — a removal dispatches
// intents like any row event.
func (s *Service) RemoveRow(ctx context.Context, t *Tracker, key string) (*Event, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("row key is required")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Keep lock order consistent with snapshots (tracker first, then rows).
	var lockedID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM trackers WHERE id=$1 FOR UPDATE`, t.ID).Scan(&lockedID); err != nil {
		return nil, err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `DELETE FROM tracker_rows WHERE tracker_id = $1 AND key = $2 RETURNING "values"`, t.ID, key).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("row %q not found", key)
		}
		return nil, err
	}
	var vals map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &vals)
	}
	ev, err := addEventRet(ctx, tx, t.ID, "removed", key, "removed", vals)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE trackers SET updated_at = now() WHERE id = $1`, t.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.dispatchEvents(t, []Event{*ev}) // after the commit, like the snapshot's batch
	s.changed(t.ID)
	return ev, nil
}

// ── reads ───────────────────────────────────────────────────────────────────

// List returns every tracker with its live/missing row counts, alert count
// and last event time in one query.
func (s *Service) List(ctx context.Context) ([]View, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT t.id, t.name, t.description, t.key_col, t.columns, GREATEST(t.updated_at, COALESCE(r.last_seen,t.updated_at)),
			COALESCE(r.live, 0), COALESCE(r.gone, 0), COALESCE(a.n, 0), e.at
		FROM trackers t
		LEFT JOIN (SELECT tracker_id, max(last_seen) AS last_seen,
				count(*) FILTER (WHERE NOT missing) AS live,
				count(*) FILTER (WHERE missing)    AS gone
			FROM tracker_rows GROUP BY tracker_id) r ON r.tracker_id = t.id
		LEFT JOIN (SELECT tracker_id, count(*) AS n FROM tracker_alerts GROUP BY tracker_id) a ON a.tracker_id = t.id
		LEFT JOIN (SELECT tracker_id, max(created_at) AS at FROM tracker_events GROUP BY tracker_id) e ON e.tracker_id = t.id
		ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []View
	for rows.Next() {
		var v View
		var cols []byte
		if err := rows.Scan(&v.ID, &v.Name, &v.Description, &v.KeyCol, &cols, &v.UpdatedAt,
			&v.Rows, &v.MissingRows, &v.Alerts, &v.LastEventAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(cols, &v.Columns)
		if v.Columns == nil {
			v.Columns = []Column{}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Rows lists a tracker's rows: live first (most recently updated at the top),
// missing at the bottom. Limit 0 = all.
func (s *Service) Rows(ctx context.Context, t *Tracker, limit int) ([]Row, error) {
	query := `SELECT key, "values", missing, missing_since, first_seen, last_seen, updated_at
		FROM tracker_rows WHERE tracker_id = $1 ORDER BY missing, updated_at DESC, key`
	args := []any{t.ID}
	if limit > 0 {
		query += ` LIMIT $2`
		args = append(args, limit)
	}
	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var vals []byte
		if err := rows.Scan(&r.Key, &vals, &r.Missing, &r.MissingSince, &r.FirstSeen, &r.LastSeen, &r.UpdatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(vals, &r.Values)
		if r.Values == nil {
			r.Values = map[string]any{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Events lists a tracker's events, newest first. Limit 0 = all.
func (s *Service) Events(ctx context.Context, t *Tracker, limit int) ([]Event, error) {
	query := `SELECT id, kind, key, detail, data, created_at
		FROM tracker_events WHERE tracker_id = $1 ORDER BY id DESC`
	args := []any{t.ID}
	if limit > 0 {
		query += ` LIMIT $2`
		args = append(args, limit)
	}
	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var data []byte
		if err := rows.Scan(&e.ID, &e.Kind, &e.Key, &e.Detail, &data, &e.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(data, &e.Data)
		if e.Data == nil {
			e.Data = map[string]any{}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Alerts lists a tracker's alerts, oldest first.
func (s *Service) Alerts(ctx context.Context, t *Tracker) ([]Alert, error) {
	return loadAlerts(ctx, s.DB, t.ID)
}
