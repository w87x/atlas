package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"atlas/internal/db"
	"atlas/internal/testutil"
)

// ── fixture ─────────────────────────────────────────────────────────────────

// fixture wires a service against a fresh, fully migrated database, the way
// every tracker test runs: against the real schema and the real diff loop.
type fixture struct {
	t   *testing.T
	d   *db.DB
	svc *Service

	notify []string // "title | body" per Notify call
	brief  []string // "subject | title | body" per Brief call
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := testutil.DB(t)
	f := &fixture{t: t, d: d, svc: New(d.Pool)}
	f.svc.Notify = func(title, body string) { f.notify = append(f.notify, title+" | "+body) }
	f.svc.Brief = func(subject, title, body string) { f.brief = append(f.brief, subject+" | "+title+" | "+body) }
	return f
}

func (f *fixture) mustCreate(name, keyCol string, cols ...Column) *Tracker {
	f.t.Helper()
	tr, err := f.svc.Create(context.Background(), name, "", keyCol, cols)
	if err != nil {
		f.t.Fatal(err)
	}
	return tr
}

func (f *fixture) snap(tr *Tracker, complete bool, rows ...RowInput) SnapResult {
	f.t.Helper()
	res, err := f.svc.Snapshot(context.Background(), tr, rows, complete)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func (f *fixture) rows(tr *Tracker) []Row {
	f.t.Helper()
	rs, err := f.svc.Rows(context.Background(), tr, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return rs
}

func (f *fixture) rowOf(tr *Tracker, key string) Row {
	f.t.Helper()
	for _, r := range f.rows(tr) {
		if r.Key == key {
			return r
		}
	}
	f.t.Fatalf("tracker %q has no row %q", tr.Name, key)
	return Row{}
}

func (f *fixture) events(tr *Tracker) []Event {
	f.t.Helper()
	es, err := f.svc.Events(context.Background(), tr, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return es
}

func (f *fixture) lastEvent(tr *Tracker) Event {
	f.t.Helper()
	es := f.events(tr)
	if len(es) == 0 {
		f.t.Fatalf("tracker %q has no events", tr.Name)
	}
	return es[0]
}

func (f *fixture) alertAdd(tr *Tracker, name, key, column, op, value string) *Alert {
	f.t.Helper()
	a, err := f.svc.AlertAdd(context.Background(), tr, name, key, column, op, value)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *fixture) alerts(tr *Tracker) []Alert {
	f.t.Helper()
	as, err := f.svc.Alerts(context.Background(), tr)
	if err != nil {
		f.t.Fatal(err)
	}
	return as
}

// gauge counts with direct SQL, for what the API does not expose (cascade
// checks, and proving the after-commit ordering of notifications).
func (f *fixture) gauge(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.d.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func wantErr(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error containing %q, got nil", part)
	}
	if !strings.Contains(err.Error(), part) {
		t.Fatalf("error = %q, want it to contain %q", err.Error(), part)
	}
}

// ── create validation ───────────────────────────────────────────────────────

func TestCreateValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	parts := []Column{{"sku", typeText}, {"price", typeNumber}}

	wantErr(t, fail(func() error { _, err := f.svc.Create(ctx, "   ", "", "sku", parts); return err }), "name")
	wantErr(t, fail(func() error { _, err := f.svc.Create(ctx, "T", "", "sku", nil); return err }), "at least one column")
	wantErr(t, fail(func() error {
		_, err := f.svc.Create(ctx, "T", "", "sku", []Column{{"sku", typeText}, {"price", typeNumber}, {"price", typeBool}})
		return err
	}), `duplicate column "price"`)
	wantErr(t, fail(func() error {
		_, err := f.svc.Create(ctx, "T", "", "sku", []Column{{"sku", typeText}, {"price", "num"}})
		return err
	}), `unknown type "num"`)
	wantErr(t, fail(func() error {
		_, err := f.svc.Create(ctx, "T", "", "code", parts)
		return err
	}), `key column "code" is not among the columns`)

	// Success: names are trimmed, column order is kept, and the key is one of
	// the columns.
	tr, err := f.svc.Create(ctx, "  Parts  ", " spare bits ", " sku ", []Column{{" sku ", typeText}, {" price ", typeNumber}})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Name != "Parts" || tr.Description != "spare bits" || tr.KeyCol != "sku" {
		t.Fatalf("tracker = %+v, want trimmed name/description and key column sku", tr)
	}
	if len(tr.Columns) != 2 || tr.Columns[0] != (Column{"sku", typeText}) || tr.Columns[1] != (Column{"price", typeNumber}) {
		t.Fatalf("columns = %+v, want sku then price, trimmed", tr.Columns)
	}

	// ByName and ByID return the same definition.
	byName, err := f.svc.ByName(ctx, "Parts")
	if err != nil || byName.ID != tr.ID || byName.KeyCol != "sku" {
		t.Errorf("ByName(Parts) = %+v, %v", byName, err)
	}
	byID, err := f.svc.ByID(ctx, tr.ID)
	if err != nil || byID.ID != tr.ID || byID.Name != "Parts" {
		t.Errorf("ByID(%d) = %+v, %v", tr.ID, byID, err)
	}
	wantErr(t, fail(func() error { _, err := f.svc.ByName(ctx, "nope"); return err }), `tracker "nope" not found`)
	wantErr(t, fail(func() error { _, err := f.svc.ByID(ctx, 1<<40); return err }), "tracker id")

	// Duplicate names are refused verbatim.
	_, err = f.svc.Create(ctx, "Parts", "", "sku", parts)
	if err == nil || err.Error() != `tracker "Parts" already exists` {
		t.Fatalf("duplicate create error = %v, want tracker %q already exists", err, "Parts")
	}
}

// fail adapts a closure to wantErr's shape.
func fail(fn func() error) error { return fn() }

// ── snapshot flows ─────────────────────────────────────────────────────────

// TestSnapshotLifecycle walks one tracker through added → changed → missing
// → back, and pins the complete-vs-partial symmetry: a complete snapshot is
// the whole world (absent rows go missing, empty input vanishes everything),
// a partial one is only what it mentions (absent rows untouched, empty input
// is a no-op).
func TestSnapshotLifecycle(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Parts", "sku",
		Column{"sku", typeText}, Column{"price", typeNumber}, Column{"in_stock", typeBool}, Column{"note", typeText})

	// Added, with coercion on the way in ("599" is a number, 1 is true).
	res := f.snap(tr, true, RowInput{"gpu", map[string]any{"price": "599", "in_stock": 1}})
	if res.Added != 1 || res.Changed != 0 || res.Missing != 0 || res.Back != 0 || len(res.Errors) != 0 || len(res.Fired) != 0 {
		t.Fatalf("add result = %+v", res)
	}
	r := f.rowOf(tr, "gpu")
	if r.Values["price"] != float64(599) || r.Values["in_stock"] != true {
		t.Errorf("stored values = %#v, want price 599 and in_stock true", r.Values)
	}
	if len(r.Values) != 2 { // note was never observed
		t.Errorf("values = %#v, want exactly the two observed columns", r.Values)
	}
	if r.Missing || r.MissingSince != nil || r.FirstSeen.IsZero() || r.LastSeen == nil {
		t.Errorf("fresh row = %+v", r)
	}
	e := f.lastEvent(tr)
	if e.Kind != "added" || e.Key != "gpu" || e.Detail != "added" || e.Data["price"] != float64(599) || e.Data["in_stock"] != true {
		t.Errorf("added event = %+v", e)
	}

	// Identical re-submission: idempotent, zero events.
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"price": 599, "in_stock": true}})
	if res.Added+res.Changed+res.Missing+res.Back != 0 || len(f.events(tr)) != 1 {
		t.Fatalf("re-snapshot = %+v with %d events, want a no-op", res, len(f.events(tr)))
	}

	// Unobserved column preserved: price stays, note is picked up as new.
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"note": "fast"}})
	if res.Changed != 1 {
		t.Fatalf("note observation = %+v, want 1 changed", res)
	}
	r = f.rowOf(tr, "gpu")
	if r.Values["price"] != float64(599) || r.Values["note"] != "fast" {
		t.Errorf("values after partial observation = %#v, want price kept and note set", r.Values)
	}
	e = f.lastEvent(tr)
	if e.Kind != "changed" || e.Detail != `note: none → "fast"` {
		t.Errorf("note diff = %+v", e)
	}
	if d := e.Data["note"].(map[string]any); d["to"] != "fast" || d["from"] != nil {
		t.Errorf("note diff data = %#v", e.Data)
	}

	// Changed: the one-line human diff and the from/to data.
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"price": 649, "in_stock": true, "note": "fast"}})
	if res.Changed != 1 {
		t.Fatalf("price change = %+v", res)
	}
	e = f.lastEvent(tr)
	if e.Kind != "changed" || e.Detail != "price: 599 → 649" {
		t.Errorf("change event = %+v", e)
	}
	d := e.Data["price"].(map[string]any)
	if d["from"] != float64(599) || d["to"] != float64(649) {
		t.Errorf("change data = %#v", e.Data)
	}

	// A partial snapshot mentioning only some rows leaves the others alone.
	events := len(f.events(tr))
	res = f.snap(tr, false, RowInput{"gpu", map[string]any{"price": 649, "in_stock": true, "note": "faster"}})
	if res.Changed != 1 || res.Missing != 0 {
		t.Fatalf("partial mention = %+v, want one change and no missing", res)
	}
	if r := f.rowOf(tr, "gpu"); r.Missing {
		t.Error("partial snapshot must not mark the mentioned row missing")
	}

	// Complete with the row absent: missing, never deleted.
	events = len(f.events(tr))
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"price": 649, "in_stock": true, "note": "faster"}})
	if res.Missing != 0 { // gpu was present
		t.Fatalf("present-row complete run = %+v", res)
	}
	res = f.snap(tr, true)
	if res.Missing != 1 {
		t.Fatalf("empty complete run = %+v, want the one row missing", res)
	}
	r = f.rowOf(tr, "gpu")
	if !r.Missing || r.MissingSince == nil || r.Values["price"] != float64(649) {
		t.Errorf("missing row = %+v, want flag, since, and values kept (never deleted)", r)
	}
	if n := f.gauge(`SELECT count(*) FROM tracker_rows WHERE tracker_id = $1`, tr.ID); n != 1 {
		t.Fatalf("tracker_rows holds %d rows, want 1: missing rows are kept", n)
	}
	e = f.lastEvent(tr)
	if e.Kind != "missing" || e.Key != "gpu" || e.Detail != "missing" {
		t.Errorf("missing event = %+v", e)
	}

	// Complete with zero rows again: an already-missing row is not re-marked.
	res = f.snap(tr, true)
	if res.Missing != 0 || len(f.events(tr)) != events+1 {
		t.Fatalf("second empty run = %+v with %d events, want no new missing", res, len(f.events(tr)))
	}

	// Back with unchanged values: one event, missing cleared.
	res = f.snap(tr, false, RowInput{"gpu", map[string]any{"price": 649, "in_stock": true, "note": "faster"}})
	if res.Back != 1 {
		t.Fatalf("back = %+v, want 1 back", res)
	}
	e = f.lastEvent(tr)
	if e.Kind != "back" || e.Detail != "back" || len(e.Data) != 0 {
		t.Errorf("back event = %+v", e)
	}
	if r := f.rowOf(tr, "gpu"); r.Missing || r.MissingSince != nil {
		t.Errorf("revived row = %+v, want missing cleared", r)
	}

	// Back with changed values at the same time: the diff rides along.
	f.snap(tr, true) // vanish it again
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"price": 599, "in_stock": true, "note": "faster"}})
	if res.Back != 1 {
		t.Fatalf("return = %+v, want 1 back", res)
	}
	e = f.lastEvent(tr)
	if e.Kind != "back" || e.Detail != "back; price: 649 → 599" {
		t.Errorf("back-with-diff event = %+v", e)
	}

	// Symmetry of the empty cases: partial-with-nothing is always a no-op.
	before := len(f.events(tr))
	res = f.snap(tr, false)
	if res.Added+res.Changed+res.Missing+res.Back != 0 || len(f.events(tr)) != before {
		t.Fatalf("empty partial run = %+v, want a full no-op", res)
	}
	if r := f.rowOf(tr, "gpu"); r.Missing {
		t.Error("empty partial run marked a row missing")
	}
}

// TestCoercion pins what each column type accepts and rejects: numbers take
// JSON numbers and numeric strings, bools take bool/1/0/"true"/"false", text
// takes text — and anything else is a row error that leaves the row out while
// the rest of the snapshot proceeds.
func TestCoercion(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Sensors", "id",
		Column{"id", typeText}, Column{"temp", typeNumber}, Column{"ok", typeBool}, Column{"label", typeText})

	res := f.snap(tr, true,
		RowInput{"a", map[string]any{"temp": 12}},
		RowInput{"b", map[string]any{"temp": "34"}},
		RowInput{"c", map[string]any{"ok": "true"}},
		RowInput{"d", map[string]any{"ok": 0}},
		RowInput{"e", map[string]any{"label": "x"}},
		RowInput{"f", map[string]any{"temp": "abc"}},
		RowInput{"g", map[string]any{"ok": "yes"}},
		RowInput{"h", map[string]any{"label": 7}},
		RowInput{"i", map[string]any{}},
	)
	if res.Added != 6 {
		t.Fatalf("added %d rows, want 6 (a–e and i): %v", res.Added, res.Errors)
	}
	if len(res.Errors) != 3 {
		t.Fatalf("errors = %v, want the three bad rows", res.Errors)
	}
	for _, part := range []string{
		`row "f":`,
		`row "g":`,
		`row "h":`,
		"not a number",
		"not a bool",
		"not text",
	} {
		if !strings.Contains(strings.Join(res.Errors, "\n"), part) {
			t.Errorf("errors %q missing %q", res.Errors, part)
		}
	}
	want := map[string]map[string]any{
		"a": {"temp": float64(12)},
		"b": {"temp": float64(34)},
		"c": {"ok": true},
		"d": {"ok": false},
		"e": {"label": "x"},
		"i": {},
	}
	rows := f.rows(tr)
	if len(rows) != len(want) {
		t.Fatalf("%d rows stored, want %d (bad rows are not half-applied)", len(rows), len(want))
	}
	for _, r := range rows {
		w := want[r.Key]
		if len(r.Values) != len(w) {
			t.Errorf("row %q values = %#v, want %#v", r.Key, r.Values, w)
			continue
		}
		for k, v := range w {
			if r.Values[k] != v {
				t.Errorf("row %q %q = %#v, want %#v", r.Key, k, r.Values[k], v)
			}
		}
	}

	// A null value is unobserved, like an absent one: nothing changes.
	before := len(f.events(tr))
	res = f.snap(tr, false, RowInput{"a", map[string]any{"temp": nil, "label": nil}})
	if res.Changed != 0 || len(f.events(tr)) != before {
		t.Fatalf("null-valued row = %+v, want unobserved", res)
	}
	if r := f.rowOf(tr, "a"); r.Values["temp"] != float64(12) {
		t.Errorf("temp after null = %#v, want 12 kept", r.Values["temp"])
	}
}

// TestInputEdgeCases: an unknown column rejects just that row (and a complete
// snapshot does not vanish the row it refused — the error is the agent's to
// fix), the key column inside Values is ignored, an empty key is an error,
// and a key submitted twice keeps its last occurrence.
func TestInputEdgeCases(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Parts", "sku", Column{"sku", typeText}, Column{"price", typeNumber})

	f.snap(tr, true, RowInput{"gpu", map[string]any{"price": 100}})

	res := f.snap(tr, false,
		RowInput{"gpu", map[string]any{"price": 150, "warranty": "1y"}},
		RowInput{"cpu", map[string]any{"price": 3}},
	)
	if res.Added != 1 || len(res.Errors) != 1 {
		t.Fatalf("result = %+v (errors %v), want cpu added and one error", res, res.Errors)
	}
	if e := res.Errors[0]; !strings.Contains(e, `row "gpu"`) || !strings.Contains(e, `unknown column "warranty"`) {
		t.Errorf("error = %q, want the row key and the column", e)
	}
	if r := f.rowOf(tr, "gpu"); r.Values["price"] != float64(100) || r.Missing {
		t.Errorf("refused row = %+v, want its previous values, not half-applied", r)
	}

	// A complete run whose only gpu occurrence is invalid: cpu (absent) goes
	// missing, gpu (refused) does not — the error is not the row's to suffer.
	res = f.snap(tr, true, RowInput{"gpu", map[string]any{"warranty": "1y"}})
	if len(res.Errors) != 1 || res.Missing != 1 {
		t.Fatalf("invalid complete run = %+v (errors %v), want cpu missing and gpu protected", res, res.Errors)
	}
	if r := f.rowOf(tr, "gpu"); r.Missing {
		t.Errorf("refused row was vanished by a complete snapshot: %+v", r)
	}

	// The key column inside Values is ignored, not an error, not an update.
	res = f.snap(tr, false, RowInput{"gpu", map[string]any{"sku": "WRONG", "price": 100}})
	if len(res.Errors) != 0 || res.Added+res.Changed+res.Missing+res.Back != 0 {
		t.Fatalf("key-in-values run = %+v (errors %v), want a clean no-op", res, res.Errors)
	}
	if len(f.rows(tr)) != 2 { // keys are the identity: no "WRONG" row appeared
		t.Fatalf("%d rows after the key-in-values run, want 2", len(f.rows(tr)))
	}

	// Empty key: rejected by name of position.
	res = f.snap(tr, false, RowInput{"", map[string]any{"price": 1}})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "empty key") {
		t.Fatalf("empty key = %v, want one empty-key error", res.Errors)
	}

	// Same key twice in one snapshot: last occurrence wins, one event.
	res = f.snap(tr, false,
		RowInput{"gpu", map[string]any{"price": 200}},
		RowInput{"gpu", map[string]any{"price": 300}},
	)
	if res.Changed != 1 {
		t.Fatalf("double-key run = %+v, want exactly one change", res)
	}
	if r := f.rowOf(tr, "gpu"); r.Values["price"] != float64(300) {
		t.Errorf("price = %#v, want the last occurrence's 300", r.Values["price"])
	}
}

// ── alerts ─────────────────────────────────────────────────────────────────

// TestAlertSeededTrueStaysSilent: a condition that already holds when the
// alert is created starts "true" without firing — no spam for the world as it
// already is — and a true→true re-evaluation never re-fires.
func TestAlertSeededTrueStaysSilent(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("NVRs", "name", Column{"name", typeText}, Column{"ms", typeNumber})

	events := len(f.events(tr))
	f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 40}})
	a := f.alertAdd(tr, "slow", "", "ms", "gt", "25")
	if a.State != "true" || a.FiredCount != 0 || a.LastFiredAt != nil {
		t.Fatalf("seeded alert = %+v, want state true and nothing fired", a)
	}
	if n := len(f.events(tr)); n != events+1 { // just the "added" row event of the snap
		t.Fatalf("AlertAdd wrote %d extra events, want none of its own", n-events-1)
	}
	if len(f.notify) != 0 || len(f.brief) != 0 {
		t.Fatalf("seeding notified: %v / %v", f.notify, f.brief)
	}

	res := f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 40}})
	if len(res.Fired) != 0 {
		t.Fatalf("true→true fired: %+v", res.Fired)
	}
	if a := f.alerts(tr)[0]; a.FiredCount != 0 || a.LastFiredAt != nil {
		t.Errorf("alert after re-hold = %+v, want still unfired", a)
	}
	if len(f.notify) != 0 {
		t.Fatalf("re-hold notified: %v", f.notify)
	}
}

// TestAlertUnknownToTrueFires: an alert on a column no row observes is
// unknown — the first observation that the condition holds fires, all-rows
// and scoped alike, with the satisfying row named.
func TestAlertUnknownToTrueFires(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Notes", "name",
		Column{"name", typeText}, Column{"label", typeText}, Column{"note", typeText})
	f.snap(tr, true, RowInput{"cam", map[string]any{"label": "plain"}})

	a1 := f.alertAdd(tr, "sale", "", "note", "contains", "sale")
	a2 := f.alertAdd(tr, "cam-sale", "cam", "note", "contains", "sale")
	if a1.State != "unknown" || a2.State != "unknown" {
		t.Fatalf("seeded states = %q / %q, want unknown (note never observed)", a1.State, a2.State)
	}

	res := f.snap(tr, true, RowInput{"cam", map[string]any{"label": "plain", "note": "sale now"}})
	if len(res.Fired) != 2 {
		t.Fatalf("fired %+v, want both alerts (unknown→true)", res.Fired)
	}
	for i, want := range []struct{ alert, detail string }{
		{"sale", `cam: note contains "sale"`},
		{"cam-sale", `cam: note contains "sale"`},
	} {
		fr := res.Fired[i]
		if fr.Alert.Name != want.alert || fr.Detail != want.detail {
			t.Errorf("fired[%d] = %q by %q, want %q by %q", i, fr.Detail, fr.Alert.Name, want.detail, want.alert)
		}
		if fr.Alert.State != "true" || fr.Alert.FiredCount != 1 || fr.Alert.LastFiredAt == nil {
			t.Errorf("fired[%d] alert = %+v", i, fr.Alert)
		}
	}
	e := f.events(tr) // newest first: the two alerts, the changed, the added
	if len(e) != 4 || e[0].Kind != "alert" || e[1].Kind != "alert" || e[2].Kind != "changed" || e[3].Kind != "added" {
		t.Fatalf("events after the fire = %+v, want two alerts on top", e)
	}
	if e[0].Data["value"] != "sale now" {
		t.Errorf("alert data = %#v, want the observed value", e[0].Data)
	}
	if n := len(f.notify); n != 2 || f.notify[0] != `Tracker Notes: sale | cam: note contains "sale"` {
		t.Fatalf("notify = %q, want two titled calls", f.notify)
	}
	if n := len(f.brief); n != 2 || !strings.HasSuffix(f.brief[1], ` | Tracker Notes: cam-sale | cam: note contains "sale"`) {
		t.Fatalf("brief = %q, want two titled calls with their alert subject", f.brief)
	}
	byID := f.alerts(tr)
	if byID[0].Name != "sale" || byID[0].State != "true" || byID[1].State != "true" {
		t.Errorf("stored alerts = %+v, want both true", byID)
	}
}

// TestAlertFalseToTrueFires: the classic transition — a false condition that
// becomes true fires once, with the "was" context in the line, and going via
// false in between lets it fire again.
func TestAlertFalseToTrueFires(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("NVRs", "name", Column{"name", typeText}, Column{"ms", typeNumber})
	f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 8}})
	a := f.alertAdd(tr, "slow", "", "ms", "gt", "25")
	if a.State != "false" {
		t.Fatalf("seeded state = %q, want false (8 does not exceed 25)", a.State)
	}

	res := f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 30}})
	if len(res.Fired) != 1 {
		t.Fatalf("fired %+v, want the one false→true transition", res.Fired)
	}
	if res.Fired[0].Detail != "nvr1: ms 30 > 25 (was 8)" {
		t.Errorf("detail = %q", res.Fired[0].Detail)
	}
	if len(f.notify) != 1 || f.notify[0] != "Tracker NVRs: slow | nvr1: ms 30 > 25 (was 8)" {
		t.Fatalf("notify = %q", f.notify)
	}
	e := f.lastEvent(tr)
	if e.Kind != "alert" || e.Key != "nvr1" || e.Data["value"] != float64(30) || e.Data["target"] != float64(25) {
		t.Errorf("alert event = %+v", e)
	}

	// true→true: no re-fire while it keeps holding.
	res = f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 31}})
	if len(res.Fired) != 0 || len(f.notify) != 1 {
		t.Fatalf("re-fire = %+v after %q: want none", res.Fired, f.notify)
	}

	// Down through false (silently), then up again: fires a second time.
	res = f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 20}})
	if len(res.Fired) != 0 {
		t.Fatalf("falling below fired %+v, want none (state move only)", res.Fired)
	}
	if a := f.alerts(tr)[0]; a.State != "false" || a.FiredCount != 1 {
		t.Errorf("alert after = %+v, want false with one fire behind it", a)
	}
	res = f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 40}})
	if len(res.Fired) != 1 || res.Fired[0].Detail != "nvr1: ms 40 > 25 (was 20)" {
		t.Fatalf("second fire = %+v", res.Fired)
	}
	if a := f.alerts(tr)[0]; a.FiredCount != 2 || a.LastFiredAt == nil {
		t.Errorf("alert after two fires = %+v", a)
	}
	if len(f.notify) != 2 {
		t.Fatalf("notify = %q, want two lines total", f.notify)
	}
}

// TestUnobservedNeverFalse is the three-valued heart: while no row observes
// the alert's column, the state stays unknown through any number of runs —
// only a real observation moves it, so the first observation that the
// condition holds can still fire nothing-but-true.
func TestUnobservedNeverFalse(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Cams", "cam", Column{"cam", typeText}, Column{"online", typeBool}, Column{"ms", typeNumber})
	f.snap(tr, true, RowInput{"cam1", map[string]any{"ms": 99}})

	a := f.alertAdd(tr, "down", "", "online", "eq", "false")
	if a.State != "unknown" {
		t.Fatalf("seeded state = %q, want unknown (online never observed)", a.State)
	}

	// Runs that still do not observe "online" leave the state unknown.
	f.snap(tr, true, RowInput{"cam1", map[string]any{"ms": 100}})
	if a := f.alerts(tr)[0]; a.State != "unknown" {
		t.Fatalf("state after an unobserving run = %q, want unknown", a.State)
	}

	// An observation that makes the condition false moves the state only.
	res := f.snap(tr, true, RowInput{"cam1", map[string]any{"online": true}})
	if len(res.Fired) != 0 {
		t.Fatalf("online=true fired %+v", res.Fired)
	}
	if a := f.alerts(tr)[0]; a.State != "false" {
		t.Fatalf("state after a false observation = %q, want false", a.State)
	}

	// false→true: fires, and eq on bool renders the uniform value op target
	// line: "cam1: online false = false" with the was-context of the move.
	res = f.snap(tr, true, RowInput{"cam1", map[string]any{"online": "false"}})
	if len(res.Fired) != 1 || res.Fired[0].Detail != "cam1: online false = false (was true)" {
		t.Fatalf("fire = %+v", res.Fired)
	}
	if e := f.lastEvent(tr); e.Kind != "alert" || e.Data["value"] != false || e.Data["target"] != false {
		t.Errorf("alert event = %+v", e)
	}
}

// TestAlertOnMissingRowStaysUnknown: a scoped alert on a missing (or absent)
// row is unknown — state untouched, nothing fired — and a row that went
// missing while its alert still held does not re-fire when it returns still
// holding; a row appearing for the first time fires even from unknown.
func TestAlertOnMissingRowStaysUnknown(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("NVRs", "name", Column{"name", typeText}, Column{"ms", typeNumber})
	f.snap(tr, true, RowInput{"nvrA", map[string]any{"ms": 40}})

	held := f.alertAdd(tr, "A", "nvrA", "ms", "gt", "25") // seeded true, silently
	ghost := f.alertAdd(tr, "B", "nvrB", "ms", "gt", "25")
	all := f.alertAdd(tr, "C", "", "ms", "gt", "25")
	if held.State != "true" || ghost.State != "unknown" || all.State != "true" {
		t.Fatalf("states = %q %q %q", held.State, ghost.State, all.State)
	}

	// The complete run that vanishes nvrA: nothing fires, and the state of a
	// missing row is unknown, so "held" keeps its true state untouched.
	res := f.snap(tr, true) // nothing submitted: nvrA goes missing
	if res.Missing != 1 || len(res.Fired) != 0 {
		t.Fatalf("vanish run = %+v, want one missing and no fires", res)
	}
	st := f.alerts(tr)
	if st[0].State != "true" || st[1].State != "unknown" || st[2].State != "true" {
		t.Fatalf("states after missing = %q %q %q, want untouched", st[0].State, st[1].State, st[2].State)
	}

	// The ghost row appears holding the condition: fires from unknown, once.
	res = f.snap(tr, true, RowInput{"nvrB", map[string]any{"ms": 50}})
	if len(res.Fired) != 1 || res.Fired[0].Alert.Name != "B" || res.Fired[0].Detail != "nvrB: ms 50 > 25" {
		t.Fatalf("ghost fire = %+v", res.Fired)
	}

	// nvrA returns still holding: back, but true→true fires nothing.
	res = f.snap(tr, true,
		RowInput{"nvrA", map[string]any{"ms": 40}},
		RowInput{"nvrB", map[string]any{"ms": 50}},
	)
	if res.Back != 1 || len(res.Fired) != 0 {
		t.Fatalf("revival = %+v (fired %v), want a silent back", res, res.Fired)
	}
}

// TestAllRowsAlertAnyRow: an unscoped alert holds if ANY live row satisfies,
// and a missing row is not consulted at all.
func TestAllRowsAlertAnyRow(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Cams", "cam", Column{"cam", typeText}, Column{"ms", typeNumber})
	f.snap(tr, true,
		RowInput{"cam1", map[string]any{"ms": 5}},
		RowInput{"cam2", map[string]any{"ms": 7}},
	)
	f.alertAdd(tr, "slow", "", "ms", "ge", "100") // observed by both rows, false

	// Still low, again: false stays false, nothing fires.
	res := f.snap(tr, true, RowInput{"cam1", map[string]any{"ms": 5}}, RowInput{"cam2", map[string]any{"ms": 7}})
	if len(res.Fired) != 0 {
		t.Fatalf("still-low run fired %+v", res.Fired)
	}

	// One row crosses the line: the alert holds because ANY row satisfies it.
	res = f.snap(tr, true, RowInput{"cam1", map[string]any{"ms": 5}}, RowInput{"cam2", map[string]any{"ms": 120}})
	if len(res.Fired) != 1 || res.Fired[0].Detail != "cam2: ms 120 >= 100 (was 7)" {
		t.Fatalf("fired = %+v, want cam2 once with the was-context", res.Fired)
	}

	// cam2 vanishes with cam1 still low: all-rows consults live rows only,
	// state moves to false without an event.
	res = f.snap(tr, true, RowInput{"cam1", map[string]any{"ms": 5}})
	if res.Missing != 1 || len(res.Fired) != 0 {
		t.Fatalf("vanishing run = %+v, want cam2 missing and no fires", res)
	}
	if a := f.alerts(tr)[0]; a.State != "false" || a.FiredCount != 1 {
		t.Errorf("alert after the satisfier vanished = %+v", a)
	}
}

// TestAlertValidationAndDuplicates: column must exist, op must fit the type,
// value must coerce; identical conditions are refused regardless of name.
func TestAlertValidationAndDuplicates(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Parts", "sku",
		Column{"sku", typeText}, Column{"price", typeNumber}, Column{"in_stock", typeBool})
	ctx := context.Background()

	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "", "", "price", "gt", "10"); return err }), "alert name is required")
	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "w", "", "watt", "gt", "10"); return err }), `has no column "watt"`)
	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "w", "", "price", "contains", "x"); return err }), `does not fit a number column`)
	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "w", "", "price", "lt", "abc"); return err }), `does not fit a number column`)
	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "w", "", "in_stock", "gt", "true"); return err }), `does not fit a bool column`)
	wantErr(t, fail(func() error { _, err := f.svc.AlertAdd(ctx, tr, "w", "", "sku", "lt", "a"); return err }), `does not fit a text column`)

	f.alertAdd(tr, "cheap", "", "price", "le", "500")
	_, err := f.svc.AlertAdd(ctx, tr, "cheap again", "", "price", "le", "500")
	if err == nil || err.Error() != "alert already exists" {
		t.Fatalf("duplicate error = %v, want %q", err, "alert already exists")
	}
	// Same shape except the key, the op or the value: not duplicates.
	f.alertAdd(tr, "pricy", "", "price", "gt", "500")
	f.alertAdd(tr, "gpu-cheap", "gpu", "price", "le", "500")
	if a := f.alertAdd(tr, "trimme", "  gpu ", "price", "ge", "500"); a.Key != "gpu" {
		t.Errorf("key = %q, want trimmed to gpu", a.Key)
	}
	as := f.alerts(tr)
	if len(as) != 4 {
		t.Fatalf("%d alerts, want 4", len(as))
	}
	for i := 1; i < len(as); i++ {
		if as[i].ID <= as[i-1].ID {
			t.Errorf("alerts not oldest-first: %+v", as)
		}
	}
}

// ── notification ordering and nil-safety ───────────────────────────────────

// TestNotifyAfterCommit: a notification is sent only after the run is
// durably committed — the callback reads the alert event through a different
// connection than the transaction, so a pre-commit call would see nothing.
func TestNotifyAfterCommit(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Cams", "cam", Column{"cam", typeText}, Column{"online", typeBool})
	f.snap(tr, true, RowInput{"cam1", map[string]any{}})
	f.alertAdd(tr, "down", "", "online", "eq", "false")

	visible := -1
	f.svc.Notify = func(title, body string) {
		visible = f.gauge(`SELECT count(*) FROM tracker_events WHERE kind = 'alert' AND tracker_id = $1`, tr.ID)
	}
	res := f.snap(tr, true, RowInput{"cam1", map[string]any{"online": false}})
	if len(res.Fired) != 1 {
		t.Fatalf("fired = %+v, want one", res.Fired)
	}
	if visible != 1 {
		t.Fatalf("Notify saw %d committed alert events, want 1 (only visible after the commit)", visible)
	}

	// Nil callbacks: firing works with neither installed. online=true only
	// moves the state (no fire), then online=false fires false→true — all
	// through a bare Service with no Notify and no Brief.
	silent := New(f.d.Pool)
	ctx := context.Background()
	res2, err := silent.Snapshot(ctx, tr, []RowInput{{Key: "cam1", Values: map[string]any{"online": true}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Changed != 1 || len(res2.Fired) != 0 {
		t.Fatalf("state-move-only snapshot = %+v, want the change and no fire", res2)
	}
	res2, err = silent.Snapshot(ctx, tr, []RowInput{{Key: "cam1", Values: map[string]any{"online": "false"}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Changed != 1 || len(res2.Fired) != 1 {
		t.Fatalf("nil-callback snapshot = %+v, want the change and fire to work regardless", res2)
	}
	// The probe replaced the Notify recorder (so f.notify stays empty) and the
	// silent service has no Brief: exactly the first fire was recorded.
	if len(f.brief) != 1 || !strings.Contains(f.brief[0], "down") {
		t.Errorf("brief = %v, want exactly the first fire", f.brief)
	}
	if len(f.notify) != 0 {
		t.Errorf("notify recorder = %v, want none (the probe replaced it)", f.notify)
	}
}

// ── OnEvents: the committed run's event batch ──────────────────────────────

// TestOnEventsBatch pins the hook's contract on a run that produces several
// events at once: one synchronous call, after the commit, with exactly the
// events this run created — kinds, keys, the from/to data and creation
// order intact. A run that produces nothing is not a call, and RemoveRow
// hands its "removed" event over the same way.
func TestOnEventsBatch(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Parts", "sku", Column{"sku", typeText}, Column{"price", typeNumber})
	f.snap(tr, true,
		RowInput{"a", map[string]any{"price": 1}},
		RowInput{"b", map[string]any{"price": 2}},
		RowInput{"m", map[string]any{"price": 7}},
	)

	calls := 0
	var got *Tracker
	var batch []Event
	visible := -1
	f.svc.OnEvents = func(tk *Tracker, evs []Event) {
		calls++
		got, batch = tk, evs
		// gauge reads through a connection the still-open transaction
		// cannot be using: only a committed run's events are visible here
		visible = f.gauge(`SELECT count(*) FROM tracker_events WHERE tracker_id = $1 AND key = 'q'`, tr.ID)
	}
	res := f.snap(tr, true,
		RowInput{"a", map[string]any{"price": 5}}, // changed
		RowInput{"b", map[string]any{"price": 2}}, // identical: no event
		RowInput{"q", map[string]any{"price": 3}}, // added
		// m unlisted: missing
	)
	if res.Changed != 1 || res.Added != 1 || res.Missing != 1 {
		t.Fatalf("run = %+v, want one changed, one added, one missing", res)
	}
	if calls != 1 || got != tr {
		t.Fatalf("hook called %d times for %v, want exactly once for this tracker", calls, got)
	}
	want := []struct{ kind, key string }{
		{"changed", "a"}, // creation order: rows first, in submit order
		{"added", "q"},
		{"missing", "m"}, // then the complete run's missing-marking
	}
	if len(batch) != len(want) {
		t.Fatalf("batch = %+v, want %d events", batch, len(want))
	}
	for i, w := range want {
		if batch[i].Kind != w.kind || batch[i].Key != w.key {
			t.Errorf("batch[%d] = %s %q, want %s %q", i, batch[i].Kind, batch[i].Key, w.kind, w.key)
		}
		if batch[i].ID == 0 || batch[i].CreatedAt.IsZero() {
			t.Errorf("batch[%d] = %+v, want the stored id and created_at", i, batch[i])
		}
	}
	for i := 1; i < len(batch); i++ { // creation order is id order
		if batch[i].ID <= batch[i-1].ID {
			t.Errorf("batch ids %v not ascending: creation order was lost", batch)
		}
	}
	if visible != 1 { // inside the transaction, q's event would not be visible yet
		t.Fatalf("hook saw %d committed q events, want 1: the call runs post-commit", visible)
	}
	d := batch[0].Data["price"].(map[string]any)
	if d["from"] != float64(1) || d["to"] != float64(5) || batch[0].Detail != "price: 1 → 5" {
		t.Errorf("changed event = %+v, want the from/to data and the one-line diff", batch[0])
	}
	if batch[1].Data["price"] != float64(3) { // added carries the row's values
		t.Errorf("added event data = %#v", batch[1].Data)
	}
	if batch[2].Detail != "missing" || len(batch[2].Data) != 0 {
		t.Errorf("missing event = %+v", batch[2])
	}

	// An eventless run is not a call.
	f.snap(tr, false, RowInput{"a", map[string]any{"price": 5}})
	if calls != 1 {
		t.Fatalf("eventless run called the hook %d extra times", calls-1)
	}

	// RemoveRow dispatches its own one-event batch, after its commit.
	if _, err := f.svc.RemoveRow(context.Background(), tr, "m"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(batch) != 1 ||
		batch[0].Kind != "removed" || batch[0].Key != "m" || batch[0].Data["price"] != float64(7) {
		t.Fatalf("remove dispatched calls=%d batch=%+v, want m's removed event once", calls, batch)
	}
}

// TestOnEventsNilIsSafe: the hook is optional — a bare Service (no Notify, no
// Brief, no OnEvents; the fixture never installs one either) runs snapshots
// that add, change, vanish rows and fire alerts without anyone listening, and
// a deliberate removal stays quiet too.
func TestOnEventsNilIsSafe(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Cams", "cam", Column{"cam", typeText}, Column{"online", typeBool})
	f.snap(tr, true, RowInput{"cam1", map[string]any{}})
	f.alertAdd(tr, "down", "", "online", "eq", "false")

	bare := New(f.d.Pool)
	ctx := context.Background()
	res, err := bare.Snapshot(ctx, tr, []RowInput{{Key: "cam1", Values: map[string]any{"online": false}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed != 1 || len(res.Fired) != 1 {
		t.Fatalf("nil-hook run = %+v, want the change and the fire to work regardless", res)
	}
	res, err = bare.Snapshot(ctx, tr, []RowInput{}, true) // the fire made cam1 vanish: nothing left to call about
	if err != nil || res.Added+res.Changed+res.Missing+res.Back != 1 {
		t.Fatalf("second nil-hook run = %+v, %v, want the one missing", res, err)
	}
	if _, err := bare.RemoveRow(ctx, tr, "cam1"); err != nil {
		t.Fatalf("nil-hook RemoveRow: %v", err)
	}
}

// TestOnEventsCarriesAlertFires: the alert events a snapshot fires are part
// of the batch — after the row events, in creation order, with the
// satisfying value/target data — so a dispatcher sees a fire exactly the way
// Notify does.
func TestOnEventsCarriesAlertFires(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("NVRs", "name", Column{"name", typeText}, Column{"ms", typeNumber})
	f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 8}})
	f.alertAdd(tr, "slow", "", "ms", "gt", "25") // seeded false: 8 does not exceed 25

	var batch []Event
	f.svc.OnEvents = func(_ *Tracker, evs []Event) { batch = append(batch, evs...) }
	res := f.snap(tr, true, RowInput{"nvr1", map[string]any{"ms": 30}})
	if len(res.Fired) != 1 || res.Fired[0].Detail != "nvr1: ms 30 > 25 (was 8)" {
		t.Fatalf("fired = %+v, want the one false→true transition", res.Fired)
	}
	if len(batch) != 2 || batch[0].Kind != "changed" || batch[1].Kind != "alert" {
		t.Fatalf("batch = %+v, want the row event then the alert event", batch)
	}
	if e := batch[1]; e.Key != "nvr1" || e.Detail != res.Fired[0].Detail ||
		e.Data["value"] != float64(30) || e.Data["target"] != float64(25) {
		t.Errorf("alert event = %+v, want the fire's key, line and data", e)
	}
}

// ── reads ──────────────────────────────────────────────────────────────────

func TestListViews(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alpha := f.mustCreate("Alpha", "k", Column{"k", typeText}, Column{"v", typeNumber})
	f.snap(alpha, true, RowInput{"a", map[string]any{"v": 1}}, RowInput{"b", map[string]any{"v": 2}})
	f.snap(alpha, true, RowInput{"a", map[string]any{"v": 1}}) // b goes missing
	f.alertAdd(alpha, "watch", "", "v", "gt", "0")
	beta := f.mustCreate("Beta", "k", Column{"k", typeText})

	vs, err := f.svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 {
		t.Fatalf("List = %+v, want the two trackers", vs)
	}
	a, b := vs[0], vs[1]
	if a.ID != alpha.ID || b.ID != beta.ID {
		t.Fatalf("List order = %+v %+v, want Alpha first (id order)", a, b)
	}
	if a.Name != "Alpha" || a.KeyCol != "k" || len(a.Columns) != 2 {
		t.Errorf("view's tracker = %+v", a.Tracker)
	}
	if a.Rows != 1 || a.MissingRows != 1 || a.Alerts != 1 || a.LastEventAt == nil {
		t.Errorf("Alpha view = rows %d missing %d alerts %d last %+v", a.Rows, a.MissingRows, a.Alerts, a.LastEventAt)
	}
	if b.Rows != 0 || b.MissingRows != 0 || b.Alerts != 0 || b.LastEventAt != nil {
		t.Errorf("Beta view = rows %d missing %d alerts %d last %+v, want zeroes and no event", b.Rows, b.MissingRows, b.Alerts, b.LastEventAt)
	}
}

// TestReadLimitsAndOrdering: rows are live-first (updated_at desc, key
// tiebreak) with missing at the bottom; events are newest first; limit 0 is
// all.
func TestReadLimitsAndOrdering(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Stock", "k", Column{"k", typeText}, Column{"v", typeNumber})
	f.snap(tr, false, RowInput{"a", map[string]any{"v": 1}})
	f.snap(tr, false, RowInput{"b", map[string]any{"v": 2}})
	f.snap(tr, false, RowInput{"c", map[string]any{"v": 3}})
	f.snap(tr, false, RowInput{"b", map[string]any{"v": 5}}) // b touched last

	order := func(rs []Row) string {
		s := ""
		for _, r := range rs {
			if r.Missing {
				s += "!"
			}
			s += r.Key
		}
		return s
	}
	ctx := context.Background()
	if got := order(f.rows(tr)); got != "bca" {
		t.Fatalf("live order = %q, want b (updated last), c, a", got)
	}
	if rs, err := f.svc.Rows(ctx, tr, 2); err != nil || order(rs) != "bc" {
		t.Fatalf("Rows limit 2 = %q, %v", order(rs), err)
	}

	// A complete snapshot seeing only b: a and c go missing, to the bottom.
	f.snap(tr, true, RowInput{"b", map[string]any{"v": 5}})
	if got := order(f.rows(tr)); got != "b!a!c" {
		t.Fatalf("order after missing = %q, want b then the missing a, c by key", got)
	}
	es, err := f.svc.Events(ctx, tr, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 6 || es[0].Kind != "missing" || es[0].Key != "c" || es[len(es)-1].Kind != "added" {
		t.Fatalf("events = %+v, want 6 newest-first (missing c on top)", es)
	}
	if top, err := f.svc.Events(ctx, tr, 1); err != nil || len(top) != 1 || top[0].Kind != "missing" {
		t.Fatalf("Events limit 1 = %+v, %v", top, err)
	}
}

// TestRemoveCascades: removing a tracker takes its rows, events and alerts
// with it; removing an alert removes only that alert.
func TestRemoveCascades(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tr := f.mustCreate("Alpha", "k", Column{"k", typeText}, Column{"v", typeNumber})
	f.snap(tr, true, RowInput{"a", map[string]any{"v": 1}}, RowInput{"b", map[string]any{"v": 2}})
	f.snap(tr, true, RowInput{"a", map[string]any{"v": 1}})
	a1 := f.alertAdd(tr, "one", "", "v", "gt", "0")
	a2 := f.alertAdd(tr, "two", "", "v", "lt", "9")
	beta := f.mustCreate("Beta", "k", Column{"k", typeText})

	if err := f.svc.RemoveAlert(ctx, a1.ID); err != nil {
		t.Fatal(err)
	}
	if as := f.alerts(tr); len(as) != 1 || as[0].ID != a2.ID {
		t.Fatalf("alerts = %+v, want only the second", as)
	}
	if err := f.svc.RemoveAlert(ctx, a1.ID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("second removal = %v, want not found", err)
	}

	if err := f.svc.RemoveTracker(ctx, tr); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM tracker_rows WHERE tracker_id = $1`,
		`SELECT count(*) FROM tracker_events WHERE tracker_id = $1`,
		`SELECT count(*) FROM tracker_alerts WHERE tracker_id = $1`,
	} {
		if n := f.gauge(q, tr.ID); n != 0 {
			t.Errorf("%s = %d after removal, want 0 (cascade)", q, n)
		}
	}
	wantErr(t, fail(func() error { return f.svc.RemoveTracker(ctx, tr) }), "not found")
	vs, err := f.svc.List(ctx)
	if err != nil || len(vs) != 1 || vs[0].ID != beta.ID {
		t.Fatalf("List after removals = %+v, %v, want only Beta", vs, err)
	}
}

// TestJSONContract pins the wire tags other agents code against.
func TestJSONContract(t *testing.T) {
	b, err := json.Marshal(Tracker{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"id"`, `"name"`, `"description"`, `"key"`, `"columns"`, `"updated_at"`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("Tracker JSON = %s, missing %s", b, key)
		}
	}
	for _, c := range [][2]any{
		{View{}, []string{`"rows"`, `"missing_rows"`, `"alerts"`, `"last_event_at"`}},
		{RowInput{}, []string{`"key"`, `"values"`}},
		{Row{}, []string{`"missing"`, `"missing_since"`, `"first_seen"`, `"last_seen"`}},
		{Event{}, []string{`"kind"`, `"detail"`, `"data"`, `"created_at"`}},
		{Alert{}, []string{`"column"`, `"op"`, `"value"`, `"state"`, `"fired_count"`, `"last_fired_at"`}},
		{FiredAlert{}, []string{`"alert"`, `"detail"`}},
		{SnapResult{}, []string{`"added"`, `"changed"`, `"missing"`, `"back"`, `"errors"`, `"fired"`}},
	} {
		b, err := json.Marshal(c[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range c[1].([]string) {
			if !strings.Contains(string(b), key) {
				t.Errorf("%T JSON = %s, missing %s", c[0], b, key)
			}
		}
	}
}

// ── link columns: href and image ─────────────────────────────────────────────

// TestLinkColumns pins the href/image column types: absolute http(s) links
// pass coercion, everything else (relative paths, bare words, non-strings)
// is a row error — never a silent stringification.
func TestLinkColumns(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("shop", "item",
		Column{"item", typeText},
		Column{"page", typeHref},
		Column{"pic", typeImage},
	)
	res := f.snap(tr, true,
		RowInput{Key: "gpu", Values: map[string]any{"page": "https://example.com/gpu", "pic": "http://imgs.example/x.png"}},
		RowInput{Key: "bad1", Values: map[string]any{"page": "/relative"}},
		RowInput{Key: "bad2", Values: map[string]any{"pic": "example.com/y.png"}},
		RowInput{Key: "bad3", Values: map[string]any{"page": 42}},
		RowInput{Key: "empty", Values: map[string]any{"page": ""}},
	)
	if res.Added != 2 || len(res.Errors) != 3 {
		t.Fatalf("snapshot = %+v; want 2 added and 3 row errors", res)
	}
	for _, frag := range []string{
		`not an absolute http(s) link: "/relative"`,
		`not an absolute http(s) link: "example.com/y.png"`,
		`not a link: 42`,
	} {
		if !slices.ContainsFunc(res.Errors, func(e string) bool { return strings.Contains(e, frag) }) {
			t.Errorf("errors %v: missing %q", res.Errors, frag)
		}
	}
	rs := f.rows(tr)
	if len(rs) != 2 {
		t.Fatalf("rows after rejected batch = %d, want 2 (gpu + empty)", len(rs))
	}
	for _, r := range rs {
		if r.Key == "gpu" {
			if r.Values["page"] != "https://example.com/gpu" || r.Values["pic"] != "http://imgs.example/x.png" {
				t.Errorf("gpu values = %v", r.Values)
			}
		}
		if r.Key == "empty" && r.Values["page"] != "" {
			t.Errorf("empty link = %v, want \"\" — an observed absence", r.Values["page"])
		}
	}

	// the two new types validate at Create too (a bad type name still fails)
	if err := fail(func() error {
		_, e := f.svc.Create(context.Background(), "T2", "", "k", []Column{{"k", "url"}})
		return e
	}); err == nil {
		t.Fatal("type \"url\" should not validate")
	}
}

// ── removing one row outright ────────────────────────────────────────────────

// TestRemoveRow pins the deliberate item deletion: the row goes from the
// table, a "removed" event keeps its last known values, a missing-marking
// complete snapshot does NOT resurrect it, and re-listing it does.
func TestRemoveRow(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("watch", "k", Column{"k", typeText}, Column{"v", typeNumber})
	f.snap(tr, true,
		RowInput{Key: "a", Values: map[string]any{"v": 1}},
		RowInput{Key: "b", Values: map[string]any{"v": 2}},
	)

	ev, err := f.svc.RemoveRow(context.Background(), tr, "a")
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "removed" || ev.Key != "a" {
		t.Fatalf("event = %+v, want removed/a", ev)
	}
	if ev.Data == nil || ev.Data["v"] != float64(1) {
		t.Fatalf("removed event data = %+v, want the last values", ev.Data)
	}
	rs := f.rows(tr)
	if len(rs) != 1 || rs[0].Key != "b" {
		t.Fatalf("rows after removal = %+v", rs)
	}

	// removing again: nothing left under that key
	if _, err := f.svc.RemoveRow(context.Background(), tr, "a"); err == nil || !strings.Contains(err.Error(), `row "a" not found`) {
		t.Fatalf("double removal = %v, want not found", err)
	}

	// a complete snapshot that does not list "a" must not resurrect it: the
	// row is truly gone, not missing-marked
	res := f.snap(tr, true, RowInput{Key: "b", Values: map[string]any{"v": 2}})
	if res.Missing != 0 || res.Added != 0 || res.Changed != 0 {
		t.Fatalf("snapshot after removal = %+v, want all zeroes", res)
	}
	if len(f.rows(tr)) != 1 {
		t.Fatalf("rows after complete snapshot = %+v, want only b", f.rows(tr))
	}

	// re-listing brings it back as a fresh add, values ride along
	res = f.snap(tr, true,
		RowInput{Key: "b", Values: map[string]any{"v": 2}},
		RowInput{Key: "a", Values: map[string]any{"v": 9}},
	)
	if res.Added != 1 {
		t.Fatalf("re-listed snapshot = %+v, want a added back", res)
	}
	evs, err := f.svc.Events(context.Background(), tr, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(evs, func(e Event) bool { return e.Kind == "removed" && e.Key == "a" }) {
		t.Fatalf("events = %+v, want the removed event to persist in the log", evs)
	}
}

// A no-change snapshot is still a refresh. It must advance the tracker timestamp
// and tell clients to re-read, without inventing row events.
func TestSnapshotRefreshTimestampAndLiveUpdate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tr := f.mustCreate("watch", "id", Column{Name: "id", Type: "text"}, Column{Name: "value", Type: "number"})
	calls := 0
	f.svc.OnChange = func(id int64) {
		if id != tr.ID {
			t.Errorf("wrong tracker: %d", id)
		}
		calls++
	}
	row := RowInput{Key: "x", Values: map[string]any{"value": 1}}
	f.snap(tr, true, row)
	if _, err := f.d.Pool.Exec(ctx, `UPDATE trackers SET updated_at='2001-01-01' WHERE id=$1`, tr.ID); err != nil {
		t.Fatal(err)
	}
	// Older installations failed to update tracker.updated_at; List recovers the
	// most recent observed row time without rewriting the user's history.
	views, err := f.svc.List(ctx)
	if err != nil || len(views) != 1 || views[0].UpdatedAt.Year() < 2020 {
		t.Fatalf("legacy timestamp: %+v %v", views, err)
	}
	r := f.snap(tr, true, row)
	if r.Added+r.Changed+r.Back+r.Missing != 0 {
		t.Fatalf("unchanged snapshot: %+v", r)
	}
	fresh, err := f.svc.ByID(ctx, tr.ID)
	if err != nil || fresh.UpdatedAt.Year() < 2020 {
		t.Fatalf("timestamp was not advanced: %+v %v", fresh, err)
	}
	if calls != 2 {
		t.Fatalf("got %d change notifications, want two", calls)
	}
}

func TestConcurrentSnapshotsSerializeEvenWhenTrackerIsEmpty(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("concurrent", "id", Column{Name: "id", Type: "text"}, Column{Name: "v", Type: "number"})
	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			<-start
			_, err := f.svc.Snapshot(context.Background(), tr, []RowInput{{Key: "same", Values: map[string]any{"v": i}}}, false)
			errs <- err
		}(i)
	}
	close(start)
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent snapshot: %v", err)
		}
	}
	if rows := f.rows(tr); len(rows) != 1 || rows[0].Key != "same" {
		t.Fatalf("rows: %+v", rows)
	}
}

// The alert detail travels through notifications that look like they come from the assistant, so a
// page-controlled column value is clamped: it cannot carry a whole phishing message.
func TestAlertDetailClampsPageControlledValues(t *testing.T) {
	long := strings.Repeat("urgent! reset your password at evil.example ", 20)
	for _, d := range []string{
		alertDetail(Alert{Op: "contains", Column: "note"}, "cam", "x", long, nil, false),
		alertDetail(Alert{Op: "gt", Column: "note"}, "cam", long, 3, long, true),
	} {
		if n := len(d); n > 200 {
			t.Errorf("detail must stay short enough for a notification, got %d: %q", n, d)
		}
	}
}

// Mass missing folds: a complete snapshot that sees none of a batch of rows writes ONE summary
// event (keys in its data), not one line per row — a broken scrape must not flood the events
// window; and the unchanged return of that batch folds the same way. Below foldAt the per-row
// events stay, because a row or two going missing is news, not a scrape failure.
func TestMassMissingFoldsIntoOneEvent(t *testing.T) {
	f := newFixture(t)
	tr := f.mustCreate("Shops", "sku", Column{"sku", typeText}, Column{"price", typeNumber})

	var rows []RowInput
	for i := 0; i < 6; i++ {
		rows = append(rows, RowInput{fmt.Sprintf("item-%d", i), map[string]any{"price": 10 + i}})
	}
	res := f.snap(tr, true, rows...)
	if res.Added != 6 {
		t.Fatalf("adds = %+v", res)
	}

	// the scrape breaks: a complete snapshot with nothing in it
	res = f.snap(tr, true)
	if res.Missing != 6 {
		t.Fatalf("missing count = %+v, want 6 rows", res)
	}
	evs := f.events(tr)
	kind, n := 0, 0
	for _, e := range evs {
		if e.Kind == "missing" {
			kind++
			// the event row round-trips through JSON, so the keys arrive as []any
			if keys, ok := e.Data["keys"].([]any); ok {
				n = len(keys)
			}
		}
	}
	if kind != 1 || n != 6 {
		t.Fatalf("mass missing must be one folded event carrying the keys, got %d events, %d keys", kind, n)
	}
	// the rows themselves keep the per-row truth
	for i := 0; i < 6; i++ {
		if r := f.rowOf(tr, fmt.Sprintf("item-%d", i)); !r.Missing || r.MissingSince == nil {
			t.Fatalf("row item-%d must be marked missing with a timestamp, got %+v", i, r)
		}
	}

	// the scrape recovers, values unchanged: one folded back, not six
	res = f.snap(tr, true, rows...)
	if res.Back != 6 || res.Changed != 0 {
		t.Fatalf("recovery = %+v", res)
	}
	backs := 0
	for _, e := range f.events(tr) {
		if e.Kind == "back" && strings.HasPrefix(e.Detail, "6 rows back") {
			backs++
		}
	}
	if backs != 1 {
		t.Fatalf("the unchanged return must fold into one event, got %d", backs)
	}

	// below the threshold nothing folds: two rows going missing is per-row news
	small := f.mustCreate("Few", "sku", Column{"sku", typeText}, Column{"price", typeNumber})
	f.snap(small, true, RowInput{"a", map[string]any{"price": 1}}, RowInput{"b", map[string]any{"price": 2}})
	f.snap(small, true, RowInput{"a", map[string]any{"price": 1}})
	miss := 0
	for _, e := range f.events(small) {
		if e.Kind == "missing" {
			miss++
			if e.Key != "b" || e.Detail != "missing" {
				t.Fatalf("a single missing row keeps its own event, got %+v", e)
			}
		}
	}
	if miss != 1 {
		t.Fatalf("one row missing = one per-row event, got %d", miss)
	}
}
