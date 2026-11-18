package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// The tool tests run the five tracker_* tools end-to-end through their Run
// funcs — real JSON args, the real service, a real database — asserting both
// the durable effects (via the fixture's direct service reads) and the text
// the model actually sees. The fixture itself is tracker_test.go's.

// toolFixture is a tracker fixture plus a registry with the tools installed.
func toolFixture(t *testing.T) (*fixture, *tools.Registry) {
	t.Helper()
	f := newFixture(t)
	reg := tools.NewRegistry(f.d.Pool)
	if err := RegisterTools(reg, f.svc); err != nil {
		t.Fatal(err)
	}
	return f, reg
}

// runTool invokes a registered tool with raw JSON arguments, as the runner does.
func runTool(t *testing.T, reg *tools.Registry, name, args string) (string, error) {
	t.Helper()
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	out, err := tl.Run(context.Background(), &tools.Env{}, json.RawMessage(args))
	if err != nil {
		return out, err
	}
	if strings.TrimSpace(out) == "" {
		t.Fatalf("%s returned an empty output", name)
	}
	return out, nil
}

func mustTool(t *testing.T, reg *tools.Registry, name, args string) string {
	t.Helper()
	out, err := runTool(t, reg, name, args)
	if err != nil {
		t.Fatalf("%s(%s): %v", name, args, err)
	}
	return out
}

// alertRef builds a {"alert": <id>} argument.
func alertRef(id int64) string { return fmt.Sprintf(`{"alert":%d}`, id) }

// ── registration ─────────────────────────────────────────────────────────────

// TestRegisterTools: without a database there is nothing to serve (nil DB and
// nil service both register quietly, not panic); with one, all five tools
// land with the risk/auto/untrusted flags the trust model rests on, and the
// schemas the model codes against say what they should.
func TestRegisterTools(t *testing.T) {
	off := tools.NewRegistry(nil)
	if err := RegisterTools(off, &Service{}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterTools(off, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(off.All()); got != 0 {
		t.Fatalf("%d tools registered without a database, want 0", got)
	}

	_, reg := toolFixture(t)
	for name, want := range map[string]struct {
		risk      tools.Risk
		auto      bool
		untrusted bool
		req       string // comma-separated, sorted
		props     string // comma-separated, sorted
	}{
		"tracker_create":   {tools.RiskWrite, true, false, "columns,key,name", "columns,description,key,name"},
		"tracker_snapshot": {tools.RiskWrite, true, true, "rows,tracker", "complete,rows,tracker"},
		"tracker_alert":    {tools.RiskWrite, true, false, "column,op,tracker,value", "column,key,name,op,tracker,value"},
		"tracker_read":     {tools.RiskRead, false, true, "", "tracker"},
		"tracker_remove":   {tools.RiskWrite, true, false, "", "alert,row,tracker"},
	} {
		tl, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		if tl.Category != "tracker" || tl.Risk != want.risk || tl.Auto != want.auto || tl.Untrusted != want.untrusted {
			t.Errorf("%s = category %q, risk %v, auto %v, untrusted %v", name, tl.Category, tl.Risk, tl.Auto, tl.Untrusted)
		}
		var sch struct {
			Required   []string       `json:"required"`
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tl.Params, &sch); err != nil {
			t.Fatalf("%s params = %s: %v", name, tl.Params, err)
		}
		if want.req == "" {
			if sch.Required != nil {
				t.Errorf("%s required = %v, want none", name, sch.Required)
			}
		} else if strings.Join(sortedStrings(sch.Required), ",") != want.req {
			t.Errorf("%s required = %v, want %s", name, sch.Required, want.req)
		}
		var props []string
		for p := range sch.Properties {
			props = append(props, p)
		}
		if strings.Join(sortedStrings(props), ",") != want.props {
			t.Errorf("%s properties = %v, want %s", name, props, want.props)
		}
	}
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// ── tracker_create ───────────────────────────────────────────────────────────

func TestToolCreate(t *testing.T) {
	f, reg := toolFixture(t)
	out := mustTool(t, reg, "tracker_create",
		`{"name":"GPUs","key":"sku","description":"prices over time","columns":[{"name":"sku","type":"text"},{"name":"price","type":"number"},{"name":"in_stock","type":"bool"}]}`)
	for _, part := range []string{"GPUs", `key "sku"`, "sku text, price number, in_stock bool", "tracker_snapshot"} {
		if !strings.Contains(out, part) {
			t.Errorf("create output %q missing %q", out, part)
		}
	}

	// durable: the service sees it, exactly as the tool described it
	tr, err := f.svc.ByName(context.Background(), "GPUs")
	if err != nil || tr.KeyCol != "sku" || tr.Description != "prices over time" || len(tr.Columns) != 3 {
		t.Fatalf("stored tracker = %+v, %v", tr, err)
	}

	// duplicate: the verbatim service error plus the read-instead hint
	_, err = runTool(t, reg, "tracker_create",
		`{"name":"GPUs","key":"sku","columns":[{"name":"sku","type":"text"},{"name":"price","type":"number"}]}`)
	if err == nil {
		t.Fatal("duplicate create succeeded")
	}
	if !strings.Contains(err.Error(), `tracker "GPUs" already exists`) || !strings.Contains(err.Error(), "tracker_read") {
		t.Fatalf("duplicate create error = %q, want the verbatim text plus a tracker_read hint", err.Error())
	}

	// schema mistakes arrive as service errors, with the offender named
	for args, part := range map[string]string{
		`{"name":"bad","key":"x","columns":[{"name":"x","type":"decimal"}]}`: `unknown type "decimal"`,
		`{"name":"bad","key":"y","columns":[{"name":"x","type":"text"}]}`:    `key column "y" is not among the columns`,
		`{"name":"  ","key":"x","columns":[{"name":"x","type":"text"}]}`:     "name is required",
	} {
		if _, err := runTool(t, reg, "tracker_create", args); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("create(%s) error = %v, want it to contain %q", args, err, part)
		}
	}
}

// ── tracker_snapshot ─────────────────────────────────────────────────────────

// TestToolSnapshotFlows drives the flat-row tool through the whole lifecycle:
// add, change and vanish on a complete snapshot, partial leaving the missing
// row alone, back again, an unknown column reported as an error line, and the
// zero-rows complete snapshot said loudly.
func TestToolSnapshotFlows(t *testing.T) {
	f, reg := toolFixture(t)
	mustTool(t, reg, "tracker_create",
		`{"name":"GPUs","key":"sku","columns":[{"name":"sku","type":"text"},{"name":"price","type":"number"},{"name":"in_stock","type":"bool"}]}`)
	tr, err := f.svc.ByName(context.Background(), "GPUs")
	if err != nil {
		t.Fatal(err)
	}

	out := mustTool(t, reg, "tracker_snapshot",
		`{"tracker":"GPUs","rows":[{"sku":"4070","price":599,"in_stock":true},{"sku":"4080","price":1199}]}`)
	if !strings.Contains(out, "complete") || !strings.Contains(out, "+2 added") {
		t.Fatalf("first snapshot = %q, want complete mode and +2 added", out)
	}
	if strings.Contains(out, "missing") {
		t.Errorf("first snapshot = %q, must not mention missing", out)
	}

	// complete with only 4070: it changed, 4080 vanished
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"GPUs","rows":[{"sku":"4070","price":649,"in_stock":true}]}`)
	if !strings.Contains(out, "1 changed") || !strings.Contains(out, "1 missing") {
		t.Fatalf("vanished snapshot = %q, want 1 changed and 1 missing", out)
	}
	if r := f.rowOf(tr, "4070"); r.Values["price"] != float64(649) {
		t.Errorf("4070 price = %#v, want the flat submit's 649", r.Values["price"])
	}
	if r := f.rowOf(tr, "4080"); !r.Missing || r.Values["price"] != float64(1199) {
		t.Errorf("vanished 4080 = %+v, want missing with values kept", r)
	}

	// partial with an identical row: unlisted rows stay untouched —
	// 4080 keeps its missing state, and nothing is reported as new.
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"GPUs","rows":[{"sku":"4070","price":649,"in_stock":true}],"complete":false}`)
	if !strings.Contains(out, "partial") || strings.Contains(out, "missing") {
		t.Fatalf("partial snapshot = %q, want partial mode and no missing mention", out)
	}
	if !strings.Contains(out, "no changes") {
		t.Errorf("partial snapshot = %q, want the no-changes line", out)
	}
	if r := f.rowOf(tr, "4080"); !r.Missing {
		t.Error("a partial snapshot disturbed an unlisted row's missing state")
	}

	// both rows back: 4080 returns with its cheaper price riding the back
	out = mustTool(t, reg, "tracker_snapshot",
		`{"tracker":"GPUs","rows":[{"sku":"4070","price":649,"in_stock":true},{"sku":"4080","price":1099,"in_stock":false}]}`)
	if !strings.Contains(out, "1 back") {
		t.Fatalf("revival snapshot = %q, want 1 back", out)
	}
	if r := f.rowOf(tr, "4080"); r.Missing || r.Values["price"] != float64(1099) {
		t.Errorf("revived 4080 = %+v, want back with the new price", r)
	}

	// an unknown column rejects its row, is reported verbatim, stores nothing —
	// partial, so the world it mis-read stays put
	events := len(f.events(tr))
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"GPUs","rows":[{"sku":"4090","wattage":2,"price":10}],"complete":false}`)
	if !strings.Contains(out, "error:") || !strings.Contains(out, `unknown column "wattage"`) {
		t.Fatalf("unknown-column snapshot = %q, want an error line naming it", out)
	}
	if rs := f.rows(tr); len(rs) != 2 || len(f.events(tr)) != events {
		t.Fatalf("unknown-column snapshot stored or logged something: %d rows, %d events", len(rs), len(f.events(tr)))
	}

	// the loud one: a complete snapshot of nothing vanishes the world
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"GPUs","rows":[]}`)
	if !strings.Contains(out, "ALL 2 rows now marked missing") || !strings.Contains(out, "2 missing") {
		t.Fatalf("empty complete snapshot = %q, want the loud ALL-rows line and the missing count", out)
	}
	for _, r := range f.rows(tr) {
		if !r.Missing {
			t.Errorf("row %q survived an empty complete snapshot", r.Key)
		}
	}

	// an unknown tracker is a plain tool error
	if _, err := runTool(t, reg, "tracker_snapshot", `{"tracker":"nope","rows":[]}`); err == nil || !strings.Contains(err.Error(), `tracker "nope" not found`) {
		t.Fatalf("unknown tracker error = %v, want not found", err)
	}
}

// ── tracker_alert ────────────────────────────────────────────────────────────

// TestToolAlertFiresAndSeeds: the derived-name fallback, false→true firing
// through the tool (with the mocked Notify proving it fires), the seeded-true
// silence, raw JSON scalars as values, and the schema validation errors.
func TestToolAlertFiresAndSeeds(t *testing.T) {
	f, reg := toolFixture(t)
	mustTool(t, reg, "tracker_create",
		`{"name":"NVRs","key":"name","columns":[{"name":"name","type":"text"},{"name":"ms","type":"number"}]}`)
	tr, _ := f.svc.ByName(context.Background(), "NVRs")
	mustTool(t, reg, "tracker_snapshot", `{"tracker":"NVRs","rows":[{"name":"nvr1","ms":8}]}`)

	// no name given: it derives "ms gt 25"; ms is observed at 8, so it seeds false
	out := mustTool(t, reg, "tracker_alert", `{"tracker":"NVRs","column":"ms","op":"gt","value":"25"}`)
	if !strings.Contains(out, `"ms gt 25"`) || !strings.Contains(out, "ms > 25") {
		t.Fatalf("alert output = %q, want the derived name and the rendered condition", out)
	}
	if !strings.Contains(out, "It fires when a future snapshot first turns the condition true.") {
		t.Fatalf("alert output = %q, want the false-state explanation", out)
	}
	a := f.alerts(tr)[0]
	if a.Name != "ms gt 25" || a.State != "false" {
		t.Fatalf("stored alert = %+v, want the derived name and seeded false", a)
	}

	// the condition turns true through a snapshot: the tool reports the fire,
	// and the fixture's mocked Notify fires exactly once with the detail line.
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"NVRs","rows":[{"name":"nvr1","ms":30}]}`)
	if !strings.Contains(out, "alert ms gt 25: nvr1: ms 30 > 25 (was 8)") {
		t.Fatalf("firing snapshot = %q, want the fired alert line", out)
	}
	if len(f.notify) != 1 || f.notify[0] != "Tracker NVRs: ms gt 25 | nvr1: ms 30 > 25 (was 8)" {
		t.Fatalf("notify = %q, want one titled call", f.notify)
	}
	if len(f.brief) != 1 {
		t.Fatalf("brief = %q, want one call", f.brief)
	}

	// a condition that already holds when the alert is added: seeded true
	// silently, explained as such, and never firing on the next observation.
	out = mustTool(t, reg, "tracker_alert", `{"tracker":"NVRs","column":"ms","op":"lt","value":"50"}`)
	if !strings.Contains(out, "already holds") || !strings.Contains(out, "never fires retroactively") {
		t.Fatalf("seeded alert output = %q, want the seeded-true explanation", out)
	}
	notified := len(f.notify)
	out = mustTool(t, reg, "tracker_snapshot", `{"tracker":"NVRs","rows":[{"name":"nvr1","ms":31}]}`)
	if strings.Contains(out, "alert ms lt 50") {
		t.Fatalf("seeded alert fired retroactively: %q", out)
	}
	if len(f.notify) != notified {
		t.Fatalf("notify = %q, want no new calls for a true→true round", f.notify)
	}

	// a raw JSON number and a string both work as value; a text column reads quoted
	out = mustTool(t, reg, "tracker_alert", `{"tracker":"NVRs","column":"ms","op":"eq","value":31}`)
	if !strings.Contains(out, "ms = 31") {
		t.Fatalf("raw-number value output = %q", out)
	}
	out = mustTool(t, reg, "tracker_alert", `{"tracker":"NVRs","column":"name","op":"eq","value":"nvr1","key":"nvr1"}`)
	if !strings.Contains(out, `name = "nvr1"`) || !strings.Contains(out, `row "nvr1"`) {
		t.Fatalf("scoped text eq output = %q", out)
	}
	if got := len(f.alerts(tr)); got != 4 {
		t.Fatalf("%d alerts stored, want 4 (gt, lt, eq, and the scoped name match)", got)
	}

	// validation: op must fit the column type, values coerce, duplicates refused
	for args, part := range map[string]string{
		`{"tracker":"NVRs","column":"ms","op":"contains","value":"x"}`: "does not fit a number column",
		`{"tracker":"NVRs","column":"ghost","op":"gt","value":"1"}`:    `has no column "ghost"`,
		`{"tracker":"NVRs","column":"ms","op":"gt","value":"twenty"}`:  `value "twenty" does not fit`,
		`{"tracker":"NVRs","column":"ms","op":"gt","value":"25"}`:      "alert already exists",
		`{"tracker":"nope","column":"ms","op":"gt","value":"25"}`:      `tracker "nope" not found`,
	} {
		if _, err := runTool(t, reg, "tracker_alert", args); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("alert(%s) error = %v, want it to contain %q", args, err, part)
		}
	}
}

// ── tracker_read ─────────────────────────────────────────────────────────────

func TestToolRead(t *testing.T) {
	_, reg := toolFixture(t)
	if out := mustTool(t, reg, "tracker_read", `{}`); !strings.Contains(out, "No trackers yet") {
		t.Fatalf("empty read = %q", out)
	}

	mustTool(t, reg, "tracker_create",
		`{"name":"GPUs","key":"sku","description":"prices","columns":[{"name":"sku","type":"text"},{"name":"price","type":"number"},{"name":"in_stock","type":"bool"}]}`)
	mustTool(t, reg, "tracker_create", `{"name":"Bare","key":"k","columns":[{"name":"k","type":"text"}]}`)
	mustTool(t, reg, "tracker_snapshot",
		`{"tracker":"GPUs","rows":[{"sku":"4070","price":649,"in_stock":true},{"sku":"4080","price":1199}]}`)
	mustTool(t, reg, "tracker_snapshot", `{"tracker":"GPUs","rows":[{"sku":"4070","price":649,"in_stock":true}]}`)
	mustTool(t, reg, "tracker_alert", `{"tracker":"GPUs","column":"price","op":"gt","value":"1500","name":"pricey"}`)

	// the list: one compact line per tracker, counts included
	out := mustTool(t, reg, "tracker_read", `{}`)
	for _, part := range []string{
		"Trackers (2):",
		`GPUs (key "sku"): sku text, price number, in_stock bool — 1 row, 1 missing, 1 alert — prices`,
		`Bare (key "k"): k text — no rows yet`,
	} {
		if !strings.Contains(out, part) {
			t.Errorf("list = %q\nmissing %q", out, part)
		}
	}

	// the detail: rows with values, the missing row marked, the events, the alert's state
	out = mustTool(t, reg, "tracker_read", `{"tracker":"GPUs"}`)
	for _, part := range []string{
		`Tracker "GPUs" (key "sku") — prices`,
		"Columns: sku text, price number, in_stock bool",
		"\n  4070: price 649, in_stock true",
		"\n  4080: price 1199 — missing since",
		"missing 4080: missing",
		"added 4070: added",
		`"pricey" [id`,
		"price > 1500, on any live row — state false (never fired)",
	} {
		if !strings.Contains(out, part) {
			t.Errorf("detail = %q\nmissing %q", out, part)
		}
	}
	if strings.Contains(out, "back") { // this history never revived a row
		t.Errorf("detail = %q\nclaims a back event that never happened", out)
	}
	if strings.Contains(out, "no values observed yet") {
		t.Errorf("detail = %q\nmarks a valued row as empty", out)
	}
	if _, err := runTool(t, reg, "tracker_read", `{"tracker":"nope"}`); err == nil || !strings.Contains(err.Error(), `tracker "nope" not found`) {
		t.Fatalf("unknown tracker error = %v", err)
	}
}

// ── tracker_remove ───────────────────────────────────────────────────────────

func TestToolRemove(t *testing.T) {
	f, reg := toolFixture(t)
	ctx := context.Background()
	mustTool(t, reg, "tracker_create",
		`{"name":"Alpha","key":"k","columns":[{"name":"k","type":"text"},{"name":"v","type":"number"}]}`)
	mustTool(t, reg, "tracker_create", `{"name":"Beta","key":"k","columns":[{"name":"k","type":"text"}]}`)
	mustTool(t, reg, "tracker_snapshot", `{"tracker":"Alpha","rows":[{"k":"a","v":1}]}`)
	mustTool(t, reg, "tracker_alert", `{"tracker":"Alpha","column":"v","op":"gt","value":"10"}`)
	alpha, _ := f.svc.ByName(ctx, "Alpha")
	a := f.alerts(alpha)[0]

	// exactly one of the two
	if _, err := runTool(t, reg, "tracker_remove", `{}`); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("neither-given error = %v", err)
	}
	if _, err := runTool(t, reg, "tracker_remove", `{"tracker":"Alpha","alert":123}`); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("both-given error = %v", err)
	}

	// alert first: the tracker and its rows stay
	out := mustTool(t, reg, "tracker_remove", alertRef(a.ID))
	if !strings.Contains(out, "Removed alert") || !strings.Contains(out, "untouched") {
		t.Fatalf("alert removal = %q", out)
	}
	if len(f.alerts(alpha)) != 0 || len(f.rows(alpha)) != 1 {
		t.Fatalf("alert removal disturbed the tracker: %d alerts, %d rows", len(f.alerts(alpha)), len(f.rows(alpha)))
	}
	if _, err := runTool(t, reg, "tracker_remove", alertRef(a.ID)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("double alert removal = %v", err)
	}

	// then the tracker: the receipt counts what went (the alert went already)
	out = mustTool(t, reg, "tracker_remove", `{"tracker":"Alpha"}`)
	if !strings.Contains(out, `Removed tracker "Alpha"`) || !strings.Contains(out, "1 row and 1 event went with it") {
		t.Fatalf("tracker removal = %q, want the counted receipt", out)
	}
	vs, err := f.svc.List(ctx)
	if err != nil || len(vs) != 1 || vs[0].Name != "Beta" {
		t.Fatalf("List after removal = %+v, %v; want only Beta", vs, err)
	}

	if _, err := runTool(t, reg, "tracker_remove", `{"tracker":"nope"}`); err == nil || !strings.Contains(err.Error(), `tracker "nope" not found`) {
		t.Fatalf("unknown tracker removal = %v", err)
	}
	if _, err := runTool(t, reg, "tracker_remove", alertRef(1<<30)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown alert removal = %v", err)
	}
}

// ── removing one row through the tool ───────────────────────────────────────

// TestToolRemoveRow drives tracker_remove's row variant end-to-end: the row
// disappears from the table, a "removed" event is kept with its last values,
// and the tool's text tells the model what happens next (a later snapshot can
// re-add the row).
func TestToolRemoveRow(t *testing.T) {
	f, reg := toolFixture(t)
	mk := func(name string) {
		t.Helper()
		mustTool(t, reg, "tracker_create", fmt.Sprintf(`{"name":%q,"key":"k","columns":[{"name":"k","type":"text"},{"name":"v","type":"number"}]}`, name))
	}
	mk("shortlist")
	mustTool(t, reg, "tracker_snapshot", `{"tracker":"shortlist","rows":[{"k":"aaa","v":1},{"k":"bbb","v":2}]}`)

	out := mustTool(t, reg, "tracker_remove", `{"tracker":"shortlist","row":"aaa"}`)
	if !strings.Contains(out, "aaa") || !strings.Contains(out, "events log") {
		t.Fatalf("row removal text = %q", out)
	}
	tr, err := f.svc.ByName(context.Background(), "shortlist")
	if err != nil {
		t.Fatal(err)
	}
	if rs := f.rows(tr); len(rs) != 1 || rs[0].Key != "bbb" {
		t.Fatalf("rows after tool removal = %+v", rs)
	}
	evs, err := f.svc.Events(context.Background(), tr, 0)
	if err != nil || !slices.ContainsFunc(evs, func(e Event) bool { return e.Kind == "removed" && e.Key == "aaa" }) {
		t.Fatalf("events after tool removal = %+v, %v", evs, err)
	}

	// a row removal without the tracker's name is refused up front
	if _, err := runTool(t, reg, "tracker_remove", `{"row":"bbb"}`); err == nil || !strings.Contains(err.Error(), "tracker's name") {
		t.Fatalf("row without tracker = %v", err)
	}
}
