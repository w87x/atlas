package todo

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The tool tests run the four todo_* tools end-to-end through their Run
// funcs — real JSON args, the real service, a real database — asserting both
// the durable effects (via direct service reads) and the text the model
// actually sees.

// toolFixture is a fresh, fully migrated database with the service installed
// on a registry, the way every todo tool test runs.
func toolFixture(t *testing.T) (*Service, *tools.Registry) {
	t.Helper()
	d := testutil.DB(t)
	svc := New(d.Pool)
	reg := tools.NewRegistry(d.Pool)
	if err := RegisterTools(reg, svc); err != nil {
		t.Fatal(err)
	}
	return svc, reg
}

// runTool invokes a registered tool with raw JSON arguments, as the runner does.
func runTool(t *testing.T, reg *tools.Registry, name, args string) (string, error) {
	t.Helper()
	return runToolEnv(t, reg, &tools.Env{}, name, args)
}

// runToolEnv is runTool with the Env the runner would carry: a task run's Env
// holds its TaskID, a chat turn's the zero.
func runToolEnv(t *testing.T, reg *tools.Registry, env *tools.Env, name, args string) (string, error) {
	t.Helper()
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	out, err := tl.Run(context.Background(), env, json.RawMessage(args))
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

func mustToolEnv(t *testing.T, reg *tools.Registry, env *tools.Env, name, args string) string {
	t.Helper()
	out, err := runToolEnv(t, reg, env, name, args)
	if err != nil {
		t.Fatalf("%s(%s): %v", name, args, err)
	}
	return out
}

// lineOf returns the one output line containing marker; done-markers must sit
// on their own item's line, not just anywhere in the output.
func lineOf(t *testing.T, out, marker string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, marker) {
			return l
		}
	}
	t.Fatalf("output %q has no line containing %q", out, marker)
	return ""
}

// ── registration ─────────────────────────────────────────────────────────────

// TestRegisterTools: without a database there is nothing to serve (nil service
// and nil pool both register quietly, not panic); with one, all four tools
// land with the risk/auto flags the trust model rests on, and the schemas the
// model codes against say what they should.
func TestRegisterTools(t *testing.T) {
	off := tools.NewRegistry(nil)
	if err := RegisterTools(off, nil); err != nil {
		t.Fatal(err)
	}
	if err := RegisterTools(off, New(nil)); err != nil {
		t.Fatal(err)
	}
	if got := len(off.All()); got != 0 {
		t.Fatalf("%d tools registered without a database, want 0", got)
	}

	_, reg := toolFixture(t)
	for name, want := range map[string]struct {
		risk  tools.Risk
		auto  bool
		req   string // comma-separated
		props string // comma-separated, sorted
	}{
		"todo_add":      {tools.RiskWrite, true, "text", "note,text"},
		"todo_list":     {tools.RiskRead, false, "", "all"},
		"todo_complete": {tools.RiskWrite, true, "id", "id"},
		"todo_remove":   {tools.RiskWrite, true, "id", "id"},
	} {
		tl, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		if tl.Category != "todo" || tl.Risk != want.risk || tl.Auto != want.auto {
			t.Errorf("%s = category %q, risk %v, auto %v", name, tl.Category, tl.Risk, tl.Auto)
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
		} else if strings.Join(sch.Required, ",") != want.req {
			t.Errorf("%s required = %v, want %s", name, sch.Required, want.req)
		}
		var props []string
		for p := range sch.Properties {
			props = append(props, p)
		}
		sort.Strings(props)
		if strings.Join(props, ",") != want.props {
			t.Errorf("%s properties = %v, want %s", name, props, want.props)
		}
	}
}

// ── the lifecycle ────────────────────────────────────────────────────────────

// TestToolLifecycle drives the four tools through the whole list: two adds
// (with and without a note), the open list, a done and its idempotent repeat,
// the all=true list with its [done] marker on the right line, a remove with its
// two replies, and the durable effects read back through the service.
func TestToolLifecycle(t *testing.T) {
	svc, reg := toolFixture(t)
	ctx := context.Background()

	// add: the receipt carries the stored text, the note and the open count
	one := mustTool(t, reg, "todo_add", `{"text":"write the todos tools","note":"mirror internal/tracker/tools.go first"}`)
	kept, err := svc.List(ctx, true)
	if err != nil || len(kept) != 1 || kept[0].Text != "write the todos tools" || kept[0].Note != "mirror internal/tracker/tools.go first" {
		t.Fatalf("stored after add = %+v, %v", kept, err)
	}
	id := kept[0].ID
	for _, part := range []string{
		fmt.Sprintf("todo #%d added: write the todos tools", id),
		" — mirror internal/tracker/tools.go first",
		"1 open",
	} {
		if !strings.Contains(one, part) {
			t.Errorf("add output %q missing %q", one, part)
		}
	}

	// second step, no note: no fabricated separator, the count moved
	mustTool(t, reg, "todo_add", `{"text":"wire the rpc and the prompt bullet"}`)
	all2, _ := svc.List(ctx, true)
	second := all2[1]
	two := mustTool(t, reg, "todo_add", `{"text":"run the tests"}`)
	if strings.Contains(two, " — ") {
		t.Errorf("noteless add = %q, fabricated a note separator", two)
	}
	if !strings.Contains(two, "3 open") {
		t.Errorf("third add = %q, want the open count of 3", two)
	}
	all3, _ := svc.List(ctx, true)
	third := all3[len(all3)-1]

	// the open list: dense lines, oldest first, the note along, no done markers
	out := mustTool(t, reg, "todo_list", `{}`)
	i1 := strings.Index(out, fmt.Sprintf("#%d write the todos tools", id))
	i2 := strings.Index(out, fmt.Sprintf("#%d wire the rpc and the prompt bullet", second.ID))
	i3 := strings.Index(out, fmt.Sprintf("#%d run the tests", third.ID))
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Fatalf("open list = %q\nwant all three items oldest-first (%d, %d, %d)", out, i1, i2, i3)
	}
	for _, part := range []string{
		" · mirror internal/tracker/tools.go first",
		"3 open.",
	} {
		if !strings.Contains(out, part) {
			t.Errorf("open list = %q\nmissing %q", out, part)
		}
	}
	if strings.Contains(out, "[done]") {
		t.Errorf("open list = %q\nshows a done marker though nothing is finished", out)
	}

	// done through the tool: the receipt, then durable and idempotent
	out = mustTool(t, reg, "todo_complete", fmt.Sprintf(`{"id":%d}`, id))
	if !strings.Contains(out, "done: write the todos tools") {
		t.Fatalf("done output = %q, want the step's text", out)
	}
	again := mustTool(t, reg, "todo_complete", fmt.Sprintf(`{"id":%d}`, id))
	if !strings.Contains(again, "done: write the todos tools") {
		t.Fatalf("repeat done = %q, want the same quiet receipt", again)
	}
	all, err := svc.List(ctx, true)
	if err != nil || len(all) != 3 {
		t.Fatalf("stored after done = %+v, %v; want all three steps", all, err)
	}
	var doneStep *Todo
	for i := range all {
		if all[i].ID == id {
			doneStep = &all[i]
		}
	}
	if doneStep == nil || !doneStep.Done || doneStep.DoneAt == nil {
		t.Fatalf("stored after done = %+v; want step #%d done with its DoneAt", all, id)
	}

	// open list dropped it; all=true keeps it, [done] on the right line only
	out = mustTool(t, reg, "todo_list", `{}`)
	if !strings.Contains(out, "2 open.") || strings.Contains(out, "write the todos tools") {
		t.Fatalf("open list after done = %q, want the finished step gone from it", out)
	}
	out = mustTool(t, reg, "todo_list", `{"all":true}`)
	if l := lineOf(t, out, "write the todos tools"); !strings.Contains(l, "[done]") {
		t.Errorf("all list done line = %q, want the [done] marker", l)
	}
	if l := lineOf(t, out, "wire the rpc and the prompt bullet"); strings.Contains(l, "[done]") {
		t.Errorf("all list open line = %q, marked done though it is open", l)
	}
	if !strings.Contains(out, "2 open, 1 done.") {
		t.Errorf("all list = %q\nmissing the split count line", out)
	}

	// remove: both replies, and the row is really gone
	if out = mustTool(t, reg, "todo_remove", fmt.Sprintf(`{"id":%d}`, second.ID)); !strings.Contains(out, "removed") {
		t.Fatalf("remove output = %q", out)
	}
	rest, _ := svc.List(ctx, true)
	if len(rest) != 2 {
		t.Fatalf("stored after remove = %+v, want the removed row hard-deleted", rest)
	}
	for _, r := range rest {
		if r.ID == second.ID {
			t.Fatalf("stored after remove still holds #%d", second.ID)
		}
	}
	if out = mustTool(t, reg, "todo_remove", fmt.Sprintf(`{"id":%d}`, second.ID)); !strings.Contains(out, "no todo #") {
		t.Fatalf("repeat remove = %q, want the plain no-todo reply", out)
	}
}

// TestToolEmptyList: the two empties say different truths — nothing open is not
// nothing ever done.
func TestToolEmptyList(t *testing.T) {
	svc, reg := toolFixture(t)
	if out := mustTool(t, reg, "todo_list", `{}`); !strings.Contains(out, "No open todos") {
		t.Fatalf("never-used open list = %q", out)
	}
	if out := mustTool(t, reg, "todo_list", `{"all":true}`); !strings.Contains(out, "No todos yet") {
		t.Fatalf("never-used all list = %q", out)
	}

	// one step, finished: open says clear, all says history
	step, err := svc.Add(context.Background(), 0, "think it through", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Done(context.Background(), step.ID); err != nil {
		t.Fatal(err)
	}
	if out := mustTool(t, reg, "todo_list", `{}`); !strings.Contains(out, "No open todos") || strings.Contains(out, "think it through") {
		t.Fatalf("all-finished open list = %q, want the clear truth", out)
	}
	if out := mustTool(t, reg, "todo_list", `{"all":true}`); !strings.Contains(out, "think it through") || !strings.Contains(out, "[done]") || !strings.Contains(out, "0 open, 1 done.") {
		t.Fatalf("all-finished all list = %q, want the finished history", out)
	}
}

// ── task scoping ──────────────────────────────────────────────────────────────

// TestToolTaskScope: inside a task run the tools read and write that task's
// own steps — the add receipt counts the task's list, todo_list shows it —
// while a chat-turn env (TaskID 0) keeps the global list. todo_complete stays a
// row-id operation: the task run finishes the chat's step without error.
func TestToolTaskScope(t *testing.T) {
	svc, reg := toolFixture(t)
	ctx := context.Background()

	var task int64
	if err := svc.DB.QueryRow(ctx,
		`INSERT INTO tasks (from_kind, to_agent, input) VALUES ('user', 'Atlas', 'test') RETURNING id`).Scan(&task); err != nil {
		t.Fatal(err)
	}
	taskEnv := &tools.Env{TaskID: task}
	chatEnv := &tools.Env{}

	out := mustToolEnv(t, reg, taskEnv, "todo_add", `{"text":"ship the scoped fix","note":"on the release branch"}`)
	if !strings.Contains(out, "todo #") || !strings.Contains(out, "1 open") {
		t.Fatalf("task add = %q, want the receipt counting the task's own list", out)
	}
	mustToolEnv(t, reg, chatEnv, "todo_add", `{"text":"chat step"}`)

	if out := mustToolEnv(t, reg, chatEnv, "todo_list", `{}`); strings.Contains(out, "ship the scoped fix") || !strings.Contains(out, "chat step") {
		t.Fatalf("chat list = %q\nwant the global list, task steps absent", out)
	}
	out = mustToolEnv(t, reg, taskEnv, "todo_list", `{"all":true}`)
	if !strings.Contains(out, "ship the scoped fix") || strings.Contains(out, "chat step") {
		t.Fatalf("task list = %q\nwant the task's own steps only", out)
	}
	if !strings.Contains(out, "1 open, 0 done.") {
		t.Errorf("task list = %q\nwant the count of the task's own steps", out)
	}

	// done crosses scopes by row id: the task run finishes the chat's step
	global, err := svc.ListTask(ctx, 0, false)
	if err != nil || len(global) != 1 {
		t.Fatalf("global list = %+v, %v; want the chat step open", global, err)
	}
	if out := mustToolEnv(t, reg, taskEnv, "todo_complete", fmt.Sprintf(`{"id":%d}`, global[0].ID)); !strings.Contains(out, "done: chat step") {
		t.Fatalf("cross-scope done = %q, want the step finished by row id", out)
	}
}

// ── decode and validation failures ───────────────────────────────────────────

// TestToolBadInputs: a non-numeric id never reaches the service; empty and
// blank text arrive as the service's own refusal; an unknown done id surfaces
// the service's not-found text verbatim.
func TestToolBadInputs(t *testing.T) {
	_, reg := toolFixture(t)

	if _, err := runTool(t, reg, "todo_complete", `{"id":"1"}`); err == nil || !strings.Contains(err.Error(), "invalid arguments") {
		t.Errorf("string id error = %v, want invalid arguments", err)
	}
	if _, err := runTool(t, reg, "todo_remove", `{"id":true}`); err == nil || !strings.Contains(err.Error(), "invalid arguments") {
		t.Errorf("bool id error = %v, want invalid arguments", err)
	}
	for args, part := range map[string]string{
		`{"text":""}`:       "todo text is empty",
		`{"text":"   "}`:    "todo text is empty",
		`{"note":"orphan"}`: "todo text is empty",
	} {
		if _, err := runTool(t, reg, "todo_add", args); err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("add(%s) error = %v, want it to contain %q", args, err, part)
		}
	}
	if _, err := runTool(t, reg, "todo_complete", `{"id":424242}`); err == nil || !strings.Contains(err.Error(), "424242 not found") {
		t.Errorf("unknown done error = %v, want the verbatim not-found text", err)
	}
}
