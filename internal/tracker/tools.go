package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"atlas/internal/tools"
)

// tools.go is the agent surface of the trackers feature: the five tracker_*
// tools. The service underneath is deterministic and typed; the tools mostly
// marshal flat agent input into it and render its receipts as dense plain
// text. Output that carries row values (observed prices, statuses, listings)
// is Untrusted like watch_read_page's: the rows usually come from web pages.

// RegisterTools installs the tracker_* tools. Without a database there is
// nothing to serve, so like watchpage's RegisterTools it registers nothing
// and reports success; the tools appear once the service is wired.
func RegisterTools(reg *tools.Registry, s *Service) error {
	if s == nil || s.DB == nil {
		return nil
	}
	reg.Register(
		toolCreate(s),
		toolSnapshot(s),
		toolAlert(s),
		toolRead(s),
		toolRemove(s),
	)
	return nil
}

// ── argument shapes ──────────────────────────────────────────────────────────

// The arg structs are the flat decode of tool arguments; each mirrors the
// schema the tool registers.
type (
	createArgs struct {
		Name        string         `json:"name"`
		Key         string         `json:"key"`
		Description string         `json:"description"`
		Columns     []createColumn `json:"columns"`
	}
	createColumn struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	snapshotArgs struct {
		Tracker  string           `json:"tracker"`
		Rows     []map[string]any `json:"rows"`
		Complete *bool            `json:"complete"`
	}
	alertArgs struct {
		Tracker string `json:"tracker"`
		Column  string `json:"column"`
		Op      string `json:"op"`
		Value   any    `json:"value"` // text per the schema; a raw number/bool is stringified, coercion is the service's
		Key     string `json:"key"`
		Name    string `json:"name"`
	}
	readArgs struct {
		Tracker string `json:"tracker"`
	}
	removeArgs struct {
		Tracker string `json:"tracker"`
		Alert   int64  `json:"alert"`
		Row     string `json:"row"`
	}
)

// argText renders a JSON scalar as the text the flat-input tools want: the
// schema says string, but a model that sent a raw number or bool is not
// punished for it — the value is stringified before the service coerces it.
func argText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 64)
	}
	return fmt.Sprint(v)
}

// colLine renders a schema compactly: "sku text, price number, in_stock bool".
func colLine(cols []Column) string {
	parts := make([]string, 0, len(cols))
	for _, c := range cols {
		parts = append(parts, c.Name+" "+c.Type)
	}
	return strings.Join(parts, ", ")
}

// alertCond renders one alert's condition for a human line: "ms > 25",
// `note contains "sale"`, "online = false". The value is stored text; on text
// columns it reads quoted, numbers and bools plain.
func alertCond(t *Tracker, a Alert) string {
	val := a.Value
	if ty, ok := t.typeOf(a.Column); ok && ty == typeText {
		val = strconv.Quote(val)
	}
	if a.Op == "contains" {
		return fmt.Sprintf("%s contains %s", a.Column, val)
	}
	return fmt.Sprintf("%s %s %s", a.Column, opSymbols[a.Op], val)
}

// stamp renders a *time.Time the way the read tool reports it.
func stamp(ts *time.Time) string {
	if ts == nil {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}

// ── tracker_create ───────────────────────────────────────────────────────────

func toolCreate(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "tracker_create", Category: "tracker", Risk: tools.RiskWrite, Auto: true,
		Description: "Create a tracker: a named table of typed rows that gets refreshed by submitting snapshots " +
			"(tracker_snapshot) — for anything the user wants followed as a changing set over time: prices of a shortlist, listings, hosts, " +
			"camera states. One tracker per SUBJECT: a request that spans different kinds of things (say TV shows and a game) is several " +
			"trackers, each with the columns that subject actually needs — never one bloated table, and TV-show style columns (episodes, " +
			"dub) do not belong beside a price column. columns defines the typed schema (type text, number, bool, href — an absolute link the UI shows as a clickable one — or image — an absolute image URL the UI shows as a thumbnail you can open full-size); key names the column " +
			"whose value identifies a row and must be one of the columns — every later snapshot, alert and read addresses a row by it. " +
			"The tracker only keeps what snapshots put in it: something still has to drive the refreshes (a cron, a standing intent). " +
			"Examples: tracker_create(name=\"GPU prices\", key=\"sku\", columns=[{\"name\":\"sku\",\"type\":\"text\"},{\"name\":\"price\",\"type\":\"number\"},{\"name\":\"in_stock\",\"type\":\"bool\"}]); " +
			"tracker_create(name=\"hosts\", key=\"host\", description=\"ping results per refresh\", columns=[{\"name\":\"host\",\"type\":\"text\"},{\"name\":\"online\",\"type\":\"bool\"},{\"name\":\"ms\",\"type\":\"number\"}]).",
		Params: tools.Obj("name,key,columns",
			tools.Str("name", "Unique tracker name."),
			tools.Str("key", "The column whose value identifies a row (it goes in each snapshot row as an ordinary member). Must be one of the columns."),
			tools.Str("description", "Optional one-liner: what this tracker keeps and why."),
			tools.ObjList("columns", "The typed columns, key column included.", "name,type",
				tools.Str("name", "Column name."),
				tools.Enum("type", "Column type.", "text", "number", "bool", "href", "image")),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[createArgs](raw)
			if err != nil {
				return "", err
			}
			cols := make([]Column, 0, len(a.Columns))
			for _, c := range a.Columns {
				cols = append(cols, Column{Name: c.Name, Type: c.Type})
			}
			t, err := s.Create(ctx, a.Name, a.Description, a.Key, cols)
			if err != nil {
				if strings.Contains(err.Error(), "already exists") {
					return "", fmt.Errorf("%s; tracker_read it to see what it holds instead of recreating it", err.Error())
				}
				return "", err
			}
			return fmt.Sprintf("Created tracker %q (key %q): %s. Refresh it with tracker_snapshot; put conditions on it with tracker_alert.",
				t.Name, t.KeyCol, colLine(t.Columns)), nil
		},
	}
}

// ── tracker_snapshot ─────────────────────────────────────────────────────────

func toolSnapshot(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "tracker_snapshot", Category: "tracker", Risk: tools.RiskWrite, Auto: true, Untrusted: true,
		Description: "Refresh a tracker with one snapshot of its rows, read from wherever they live (a page you just fetched, an API, " +
			"a command's output). To fill and refresh rows, prefer the structured web tools over eyeballing web_fetch text: web_extract_structured reads " +
			"a page's own machine data for free (JSON-LD, OpenGraph, embedded JSON, tables), and when a needed field is missing there, web_extract " +
			"pulls exactly the tracker's columns (schema-coerced numbers and absolute URLs, max_pages for multi-page listings). " +
			"rows are FLAT objects — {\"<key column>\": <row's key>, \"<column>\": <value>, ...} — the key column's member " +
			"names the row, the other members are that row's values; a column left out (or null) is unobserved and keeps its previous value. " +
			"complete=true (default) says these rows ARE the whole world: rows you do not submit are marked missing — kept, never deleted, they " +
			"come back when a later snapshot includes them. complete=false is a partial refresh: only the submitted rows are written, rows you " +
			"saw but could not submit stay put. The run is atomic and idempotent: an identical re-submission produces zero events, and row errors " +
			"(a column the tracker does not have, a value that does not fit) reject just their own row and are reported back as error lines. " +
			"Snapshot values usually come from web content, so the result taints the turn — expected, not an error. " +
			"Example: tracker_snapshot(tracker=\"GPU prices\", rows=[{\"sku\":\"4070\",\"price\":599,\"in_stock\":true},{\"sku\":\"4080\",\"price\":1199}]). " +
			"Submitting rows=[] with complete=true only when the source is truly empty (the store page lists nothing): every row is marked missing.",
		Params: tools.Obj("tracker,rows",
			tools.Str("tracker", "Tracker name."),
			tools.Prop{Name: "rows", Def: map[string]any{
				"type":        "array",
				"description": "The observed rows as flat objects: the key column's member names the row, every other member is a column value.",
				"items":       map[string]any{"type": "object"},
			}},
			tools.Bool("complete", "true (default): this snapshot is the whole world — unsubmitted rows are marked missing (kept, never deleted). false: partial refresh, unsubmitted rows untouched."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[snapshotArgs](raw)
			if err != nil {
				return "", err
			}
			t, err := s.ByName(ctx, strings.TrimSpace(a.Tracker))
			if err != nil {
				return "", err
			}
			complete := a.Complete == nil || *a.Complete
			inputs := make([]RowInput, 0, len(a.Rows))
			for _, m := range a.Rows {
				in := RowInput{Key: argText(m[t.KeyCol]), Values: map[string]any{}}
				for name, v := range m {
					if name == t.KeyCol {
						continue // the key names the row; the service ignores it inside Values too
					}
					in.Values[name] = v
				}
				inputs = append(inputs, in)
			}
			var lead string
			if complete && len(inputs) == 0 {
				// A complete snapshot of nothing is a statement about the world: make it
				// loud, and count the rows it vanishes before running it.
				rows, err := s.Rows(ctx, t, 0)
				if err != nil {
					return "", err
				}
				lead = fmt.Sprintf("Complete snapshot of tracker %q with 0 rows submitted: ALL %d rows now marked missing (rows are kept, never deleted — resubmit them to bring them back).",
					t.Name, len(rows))
			}
			res, err := s.Snapshot(ctx, t, inputs, complete)
			if err != nil {
				return "", err
			}
			var sb strings.Builder
			sb.WriteString(lead)
			if lead == "" {
				mode := "complete"
				if !complete {
					mode = "partial, unsubmitted rows untouched"
				}
				fmt.Fprintf(&sb, "Snapshot of tracker %q, %s, %d rows submitted.", t.Name, mode, len(inputs))
			}
			for _, l := range snapCountLines(res) {
				sb.WriteString("\n")
				sb.WriteString(l)
			}
			for _, f := range res.Fired {
				fmt.Fprintf(&sb, "\nalert %s: %s", f.Alert.Name, f.Detail)
			}
			for _, e := range res.Errors {
				fmt.Fprintf(&sb, "\nerror: %s", e)
			}
			if res.Added+res.Changed+res.Missing+res.Back == 0 && len(res.Fired) == 0 && len(res.Errors) == 0 {
				sb.WriteString("\nno changes — identical to the last snapshot.")
			}
			return sb.String(), nil
		},
	}
}

// snapCountLines renders the receipt's counters, one line per non-zero
// category: "+2 added", "1 changed". The keys behind the counts live in the
// event log tracker_read shows; the fired-alert and error lines below already
// carry their own narratives.
func snapCountLines(res SnapResult) []string {
	var out []string
	for _, c := range []struct {
		n    int
		line string
	}{
		{res.Added, fmt.Sprintf("+%d added", res.Added)},
		{res.Changed, fmt.Sprintf("%d changed", res.Changed)},
		{res.Missing, fmt.Sprintf("%d missing", res.Missing)},
		{res.Back, fmt.Sprintf("%d back", res.Back)},
	} {
		if c.n > 0 {
			out = append(out, c.line)
		}
	}
	return out
}

// ── tracker_alert ─────────────────────────────────────────────────────────────

func toolAlert(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "tracker_alert", Category: "tracker", Risk: tools.RiskWrite, Auto: true,
		Description: "Add a deterministic alert to a tracker: a condition on one typed column, evaluated inside every tracker_snapshot — " +
			"never by you, no model in the loop — and posted as a notification and a briefing when it fires. Ops per column type: " +
			"number eq ne lt le gt ge · text eq ne contains · bool eq. value is text and coerced server-side (\"25\", \"true\", \"back in stock\"). " +
			"key optionally scopes the alert to one row; without it, any live row satisfying the condition trips it. " +
			"Semantics: three-valued and deterministic — it fires ONCE on a real transition (false→true, or unknown→true on the column's first " +
			"observation) and refires only after a snapshot observed it false; a condition that already holds when the alert is created is seeded " +
			"true silently (creating never fires retroactively); an unobserved column is never treated as false, so a round that could not read " +
			"the column leaves the alert state alone. Example: tracker_alert(tracker=\"GPU prices\", column=\"price\", op=\"lt\", value=\"500\", name=\"4070 under 500\").",
		Params: tools.Obj("tracker,column,op,value",
			tools.Str("tracker", "Tracker name."),
			tools.Str("column", "Column to test."),
			tools.Str("op", "Operator — number columns: eq ne lt le gt ge; text columns: eq ne contains; bool columns: eq."),
			tools.Any("value", "The comparison value as text; coerced to the column's type server-side."),
			tools.Str("key", "Optional: limit the alert to one row. Empty = any live row."),
			tools.Str("name", "Optional alert name; defaults to \"<column> <op> <value>\"."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[alertArgs](raw)
			if err != nil {
				return "", err
			}
			t, err := s.ByName(ctx, strings.TrimSpace(a.Tracker))
			if err != nil {
				return "", err
			}
			column := strings.TrimSpace(a.Column)
			op := strings.TrimSpace(a.Op)
			value := argText(a.Value)
			name := strings.TrimSpace(a.Name)
			if name == "" {
				name = fmt.Sprintf("%s %s %s", column, op, value)
			}
			al, err := s.AlertAdd(ctx, t, name, argText(a.Key), column, op, value)
			if err != nil {
				return "", err
			}
			scope := "any live row"
			if al.Key != "" {
				scope = fmt.Sprintf("row %q", al.Key)
			}
			switch al.State {
			case "true":
				return fmt.Sprintf("Alert %q (id %d) on tracker %q: %s, on %s.\nThe condition already holds, so it starts silent (creating never fires retroactively); it fires again only after some snapshot observes it false.",
					al.Name, al.ID, t.Name, alertCond(t, *al), scope), nil
			case "false":
				return fmt.Sprintf("Alert %q (id %d) on tracker %q: %s, on %s.\nIt fires when a future snapshot first turns the condition true.",
					al.Name, al.ID, t.Name, alertCond(t, *al), scope), nil
			}
			return fmt.Sprintf("Alert %q (id %d) on tracker %q: %s, on %s.\nThe column is unobserved (state unknown): the first snapshot that observes the condition holding fires it; unobserved rounds leave it alone.",
				al.Name, al.ID, t.Name, alertCond(t, *al), scope), nil
		},
	}
}

// ── tracker_read ──────────────────────────────────────────────────────────────

func toolRead(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "tracker_read", Category: "tracker", Risk: tools.RiskRead, Untrusted: true,
		Description: "Read trackers. Without tracker: one compact line per tracker (name, key column, schema, row and alert counts). " +
			"With tracker: the whole picture — every row with its values (missing rows clearly marked, with when they went missing), the " +
			"latest row events (kinds added/changed/missing/back/alert, with their one-line diffs), and the alerts with their state " +
			"(unknown | false | true) and fire counts. Row values usually originate from web pages, so the output taints the turn. " +
			"Read before snapshotting (for the schema and the current values), after an alert fires, or to review a tracker with the user. " +
			"Examples: tracker_read(); tracker_read(tracker=\"GPU prices\").",
		Params: tools.Obj("",
			tools.Str("tracker", "Optional: read this one tracker in full. Without it, one line per tracker."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[readArgs](raw)
			if err != nil {
				return "", err
			}
			if name := strings.TrimSpace(a.Tracker); name != "" {
				return readTracker(ctx, s, name)
			}
			return readList(ctx, s)
		},
	}
}

// readTracker renders one tracker in full: rows, events, alerts. Rows first
// (live ones, then the clearly-marked missing ones the service already
// sorts last), then the event log the snapshots wrote, then the alerts.
func readTracker(ctx context.Context, s *Service, name string) (string, error) {
	t, err := s.ByName(ctx, name)
	if err != nil {
		return "", err
	}
	rows, err := s.Rows(ctx, t, 0)
	if err != nil {
		return "", err
	}
	events, err := s.Events(ctx, t, 20)
	if err != nil {
		return "", err
	}
	alerts, err := s.Alerts(ctx, t)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Tracker %q (key %q)", t.Name, t.KeyCol)
	if t.Description != "" {
		fmt.Fprintf(&sb, " — %s", t.Description)
	}
	fmt.Fprintf(&sb, "\nColumns: %s", colLine(t.Columns))

	missing := 0
	for _, r := range rows {
		if r.Missing {
			missing++
		}
	}
	fmt.Fprintf(&sb, "\n\nRows (%d, %d missing):\n", len(rows), missing)
	if len(rows) == 0 {
		sb.WriteString("  none yet — the first snapshot will add them.\n")
	}
	for _, r := range rows {
		parts := make([]string, 0, len(t.Columns))
		for _, c := range t.Columns {
			if c.Name == t.KeyCol {
				continue
			}
			if v, ok := r.Values[c.Name]; ok { // absent = unobserved, not empty
				parts = append(parts, fmt.Sprintf("%s %s", c.Name, renderVal(v)))
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(&sb, "  %s: %s", r.Key, strings.Join(parts, ", "))
		} else {
			fmt.Fprintf(&sb, "  %s: (no values observed yet)", r.Key)
		}
		if r.Missing {
			fmt.Fprintf(&sb, " — missing since %s", stamp(r.MissingSince))
		}
		sb.WriteString("\n")
	}

	fmt.Fprintf(&sb, "\nEvents (latest 20, newest first):\n")
	if len(events) == 0 {
		sb.WriteString("  none yet.\n")
	}
	for _, e := range events {
		fmt.Fprintf(&sb, "  %s %s %s: %s\n", e.CreatedAt.UTC().Format("2006-01-02 15:04:05"), e.Kind, e.Key, e.Detail)
	}

	fmt.Fprintf(&sb, "\nAlerts (%d):\n", len(alerts))
	if len(alerts) == 0 {
		sb.WriteString("  none.\n")
	}
	for _, al := range alerts {
		scope := "any live row"
		if al.Key != "" {
			scope = fmt.Sprintf("row %q", al.Key)
		}
		fired := "never fired"
		if al.FiredCount > 0 {
			fired = fmt.Sprintf("fired %dx, last %s", al.FiredCount, stamp(al.LastFiredAt))
		}
		fmt.Fprintf(&sb, "  %q [id %d] %s, on %s — state %s (%s)\n", al.Name, al.ID, alertCond(t, al), scope, al.State, fired)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// readList renders the no-name view: one compact line per tracker.
func readList(ctx context.Context, s *Service) (string, error) {
	vs, err := s.List(ctx)
	if err != nil {
		return "", err
	}
	if len(vs) == 0 {
		return "No trackers yet — create one with tracker_create.", nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Trackers (%d):", len(vs))
	for _, v := range vs {
		var what []string
		noun := "rows"
		if v.Rows == 1 {
			noun = "row"
		}
		what = append(what, fmt.Sprintf("%d %s", v.Rows, noun))
		if v.MissingRows > 0 {
			what = append(what, fmt.Sprintf("%d missing", v.MissingRows))
		}
		if v.Alerts == 1 {
			what = append(what, "1 alert")
		} else if v.Alerts > 0 {
			what = append(what, fmt.Sprintf("%d alerts", v.Alerts))
		}
		counts := strings.Join(what, ", ")
		if v.Rows == 0 && v.MissingRows == 0 {
			counts = "no rows yet"
		}
		fmt.Fprintf(&sb, "\n- %s (key %q): %s — %s", v.Name, v.KeyCol, colLine(v.Columns), counts)
		if v.Description != "" {
			fmt.Fprintf(&sb, " — %s", v.Description)
		}
	}
	return sb.String(), nil
}

// goneCounts names what removing a tracker took with it, zeros left out:
// "1 row, 7 events and 2 alerts went with it", or "nothing else went with it".
func goneCounts(rows, events, alerts int) string {
	var parts []string
	for _, c := range []struct {
		n         int
		one, many string
	}{
		{rows, "row", "rows"},
		{events, "event", "events"},
		{alerts, "alert", "alerts"},
	} {
		if c.n == 0 {
			continue
		}
		word := c.many
		if c.n == 1 {
			word = c.one
		}
		parts = append(parts, fmt.Sprintf("%d %s", c.n, word))
	}
	switch len(parts) {
	case 0:
		return "nothing else went with it"
	case 1:
		return parts[0] + " went with it"
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1] + " went with it"
}

// ── tracker_remove ────────────────────────────────────────────────────────────

func toolRemove(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "tracker_remove", Category: "tracker", Risk: tools.RiskWrite, Auto: true,
		Description: "Remove things: a whole tracker by name — its rows, events and alerts are deleted with it, there is no undo; that is for " +
			"a tracker whose purpose ended. One alert by its numeric id (as shown by tracker_read) — the tracker and its rows stay. " +
			"One row by key (with the tracker's name) — the deliberate \"delete this item\", unlike a complete snapshot which only marks absent " +
			"rows missing and keeps them; the last known values ride along in the events log, and the row only comes back if a later snapshot " +
			"lists it again — so when you remove a row, also update what refreshes it (the cron's prompt, a watch, memory) or it will just " +
			"reappear. Give exactly one of tracker, alert, or row (row needs tracker for the name; tracker alone means the whole table).",
		Params: tools.Obj("",
			tools.Str("tracker", "Tracker name. With row: the tracker to remove that row from; alone: the whole table to remove."),
			tools.Int("alert", "Numeric id of one alert to remove instead (from tracker_read)."),
			tools.Str("row", "Row key to remove outright from the named tracker — the deliberate \"delete this item\", not a missing-mark."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[removeArgs](raw)
			if err != nil {
				return "", err
			}
			name := strings.TrimSpace(a.Tracker)
			row := strings.TrimSpace(a.Row)
			// exactly one target: tracker alone (whole table), row+tracker (one row), or alert
			if row != "" {
				if name == "" {
					return "", errors.New("removing a row needs the tracker's name too")
				}
			} else if (name == "") == (a.Alert == 0) { // both or neither
				return "", errors.New("give exactly one of tracker (its name), alert (its numeric id) or row (with tracker)")
			}
			if a.Alert != 0 {
				if err := s.RemoveAlert(ctx, a.Alert); err != nil {
					return "", err
				}
				return fmt.Sprintf("Removed alert %d. The tracker and its rows are untouched.", a.Alert), nil
			}
			if row != "" {
				t, err := s.ByName(ctx, name)
				if err != nil {
					return "", err
				}
				if _, err := s.RemoveRow(ctx, t, row); err != nil {
					return "", err
				}
				return fmt.Sprintf("Removed row %q from tracker %q — its last values are kept in the events log. If something refreshes this tracker it may list %q again; update it too when it would.", row, t.Name, row), nil
			}
			t, err := s.ByName(ctx, name)
			if err != nil {
				return "", err
			}
			// the receipt names what went: once removed, nothing can be counted anymore
			rows, err := s.Rows(ctx, t, 0)
			if err != nil {
				return "", err
			}
			events, err := s.Events(ctx, t, 0)
			if err != nil {
				return "", err
			}
			alerts, err := s.Alerts(ctx, t)
			if err != nil {
				return "", err
			}
			if err := s.RemoveTracker(ctx, t); err != nil {
				return "", err
			}
			return fmt.Sprintf("Removed tracker %q — %s.", t.Name, goneCounts(len(rows), len(events), len(alerts))), nil
		},
	}
}
