package macos

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"atlas/internal/tools"
)

func isAppleEventDenied(err error) bool {
	return err != nil && strings.Contains(err.Error(), "(-1743)")
}

func TestNotesToolRegistration(t *testing.T) {
	reg := tools.NewRegistry(nil)
	registerNotes(reg)
	want := map[string]struct {
		risk     tools.Risk
		category string
	}{
		"notes_search":      {tools.RiskRead, "notes"},
		"notes_list_recent": {tools.RiskRead, "notes"},
		"notes_read":        {tools.RiskRead, "notes"},
		"notes_create":      {tools.RiskWrite, "notes"},
		"notes_append":      {tools.RiskWrite, "notes"},
	}
	for name, w := range want {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if tool.Risk != w.risk {
			t.Errorf("%s: risk = %v, want %v", name, tool.Risk, w.risk)
		}
		if tool.Category != w.category {
			t.Errorf("%s: category = %q, want %q", name, tool.Category, w.category)
		}
		if tool.Params == nil || tool.Run == nil {
			t.Errorf("%s: params and Run must be set", name)
		}
	}
}

func TestNotesListParsing(t *testing.T) {
	in := "2026-11-17 10:00:00\x1fx-coredata://Note/a\x1fGrocery\nlist\x1e2026-11-16 09:00:00\x1fx-coredata://Note/b\x1fIdeas"
	rows := parseNoteList(in)
	if len(rows) != 2 {
		t.Fatalf("%d rows", len(rows))
	}
	if rows[0].Title != "Grocery list" || rows[0].ID != "x-coredata://Note/a" || rows[0].Modified != "2026-11-17 10:00:00" {
		t.Fatalf("%+v", rows[0])
	}
	out := renderNoteList(parseNoteList(in), 10)
	for _, want := range []string{"- Grocery list (modified 2026-11-17 10:00:00)\n    id=x-coredata://Note/a", "- Ideas"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Index(out, "Grocery list") > strings.Index(out, "Ideas") {
		t.Error("the more recently modified note must come first")
	}
	if rows := parseNoteList(""); len(rows) != 0 {
		t.Errorf("empty input must parse to no rows, got %d", len(rows))
	}
}

func TestNotesReadFormatting(t *testing.T) {
	// plaintext round trip: \r newlines normalize, the note's own title line is part of plaintext
	got := formatNoteRead("Title" + fldSep + "Показания:\r\npara two" + fldSep + "<div>ignored</div>")
	if got != "Показания:\npara two" {
		t.Fatalf("%q", got)
	}
	// locked note: no plaintext, no body → the name alone
	if got := formatNoteRead("Secret" + fldSep + fldSep); got != "Secret" {
		t.Fatalf("locked: %q", got)
	}
	// empty plaintext falls back to stripping the HTML body
	got = formatNoteRead("T" + fldSep + fldSep + "<div>a &amp; b&lt;x&gt;</div>\n<div>c</div>")
	if got != "a & b<x>\nc" {
		t.Fatalf("body fallback: %q", got)
	}
}

func TestNotesHTMLHelpers(t *testing.T) {
	if got := notesToHTML("a & b\nc"); got != "<div>a &amp; b</div><div>c</div>" {
		t.Fatalf("%q", got)
	}
	if got := notesToHTML(""); got != "<div></div>" {
		t.Fatalf("%q", got)
	}
	if got := stripHTML("<div>one</div><div><br></div><div>two</div>"); got != "one\n\ntwo" {
		t.Fatalf("blank line: %q", got)
	}
}

func TestNotesErrorTranslation(t *testing.T) {
	err := notesErr(fmt.Errorf(`osascript: exit status 1: execution error: Получена ошибка от «Notes»: Не удается получить note id "x-coredata://bogus/p9999". (-1728)`))
	if err == nil || !strings.Contains(err.Error(), "no note with that id") {
		t.Fatalf("%v", err)
	}
	err = notesErr(fmt.Errorf("execution error: Not authorized to send Apple events. (-1743)"))
	if err == nil || !strings.Contains(err.Error(), "automation permission") {
		t.Fatalf("%v", err)
	}
	if notesErr(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	plain := fmt.Errorf("anything else")
	if notesErr(plain) != plain {
		t.Fatal("unknown errors must pass through unchanged")
	}
}

// ── the real thing: throwaway notes in a throwaway folder, deleted afterwards ──

func TestMacAppExists(t *testing.T) {
	if runtime.GOOS == "darwin" && (!macAppExists("Music") || !macAppExists("Notes")) {
		t.Error("the stock Music and Notes apps must be found on macOS")
	}
	if macAppExists("AssistantNoSuchApp9182") {
		t.Error("a bundle that does not exist must not be found")
	}
}

// notesCleanupAll deletes every test note by id (bulk `every note whose …` deletes have failed
// silently mid-iCloud-sync), deletes the throwaway folder, and insistently verifies zero remain.
func notesCleanupAll(t *testing.T, pfx, folder string) {
	t.Helper()
	ctx := context.Background()
	deleteRows := func(rows []noteRow) {
		for _, r := range rows {
			_, _ = osascript(ctx, "on run argv\ntell application \"Notes\" to delete note id (item 1 of argv)\nend run", r.ID)
		}
	}
	for try := 0; try < 3; try++ {
		out, err := osascript(ctx, notesSearchScript, pfx, "50")
		if err != nil {
			t.Logf("cleanup search: %v", err)
			return
		}
		rows := parseNoteList(out)
		if len(rows) == 0 {
			break
		}
		deleteRows(rows)
		time.Sleep(500 * time.Millisecond)
	}
	_, _ = osascript(ctx, "on run argv\ntell application \"Notes\"\ntry\ndelete folder (item 1 of argv)\nend try\nend tell\nreturn \"ok\"\nend run", folder)
	if out, err := osascript(ctx, notesSearchScript, pfx, "50"); err == nil {
		if rows := parseNoteList(out); len(rows) > 0 {
			// delete is recoverable (Recently Deleted keeps notes 30 days); say so loudly
			t.Errorf("%d test notes escaped cleanup: %+v", len(rows), rows)
		}
	}
}

var notesCreateID = regexp.MustCompile(`\(id=(.+?)\)`)

func TestNotesRoundTripOnThisMac(t *testing.T) {
	if runtime.GOOS != "darwin" || testing.Short() {
		t.Skip("macOS only")
	}
	reg := tools.NewRegistry(nil)
	registerNotes(reg)
	pfx := fmt.Sprintf("ast-notes-test-%d", time.Now().UnixNano())
	folder := "Atlas tests " + pfx
	title := pfx + " — scratch note"
	defer notesCleanupAll(t, pfx, folder)

	out, err := runTool(t, reg, "notes_create", map[string]any{"title": title, "body": "first para\nsecond para", "folder": folder}, nil)
	if err != nil {
		if isAppleEventDenied(err) {
			t.Skipf("automation permission for Notes was not granted: %v", err)
		}
		t.Fatal(err)
	}
	m := notesCreateID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("create must report the id:\n%s", out)
	}
	id := m[1]

	out, err = runTool(t, reg, "notes_search", map[string]any{"query": pfx, "limit": 5}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "id="+id) {
		t.Fatalf("search must find the note by its unique prefix:\n%s", out)
	}

	out, err = runTool(t, reg, "notes_list_recent", map[string]any{"limit": 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, title) {
		t.Fatalf("recent must list the fresh note:\n%s", out)
	}

	out, err = runTool(t, reg, "notes_read", map[string]any{"id": id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "first para\nsecond para") {
		t.Fatalf("paragraphs must survive creation:\n%s", out)
	}

	if _, err = runTool(t, reg, "notes_append", map[string]any{"id": id, "text": "appended para"}, nil); err != nil {
		t.Fatal(err)
	}
	out, err = runTool(t, reg, "notes_read", map[string]any{"id": id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "second para\nappended para") {
		t.Fatalf("append must become its own paragraph at the end:\n%s", out)
	}

	_, err = runTool(t, reg, "notes_read", map[string]any{"id": "x-coredata://bogus/p999999"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no note with that id") {
		t.Fatalf("a bogus id must error friendly: %v", err)
	}
	_, err = runTool(t, reg, "notes_search", map[string]any{"query": ""}, nil)
	if err == nil {
		t.Fatal("an empty query must be refused")
	}
}
