package macos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"atlas/internal/tools"
)

// Notes and Music are driven through AppleScript: every value travels as a positional argv item,
// never interpolated into a script. Records come back with \x1e between rows and \x1f between
// fields — controls AppleScript emit via `character id`, which never occur in real text, so titles
// containing tabs or newlines cannot shift the parse.
const (
	recSep = "\x1e"
	fldSep = "\x1f"
)

// macAppExists reports whether one of Apple's apps is where a stock Mac keeps it.
func macAppExists(name string) bool {
	for _, dir := range []string{"/System/Applications", "/Applications"} {
		if _, err := os.Stat(dir + "/" + name + ".app"); err == nil {
			return true
		}
	}
	return false
}

// isotime renders a date inside AppleScript as local YYYY-MM-DD HH:MM:SS, which both sorts as text
// and formats the listing. Call sites inside tell blocks must call it as `my isotime(…)`.
const appleIsotime = `on isotime(d)
	set y to text -4 through -1 of ("000" & (year of d))
	set mo to text -2 through -1 of ("0" & ((month of d) as integer))
	set dd to text -2 through -1 of ("0" & (day of d))
	set hh to text -2 through -1 of ("0" & (hours of d))
	set mi to text -2 through -1 of ("0" & (minutes of d))
	set ss to text -2 through -1 of ("0" & (seconds of d))
	return y & "-" & mo & "-" & dd & " " & hh & ":" & mi & ":" & ss
end isotime`

// Password-protected notes refuse plaintext access (the whole whose-clause would fail on them),
// so every text-reading query filters them out first.
const notesSearchScript = appleIsotime + `

on run argv
	set q to item 1 of argv
	set lim to (item 2 of argv) as integer
	set RS to character id 30
	set SEP to character id 31
	set out to {}
	set n to 0
	tell application "Notes"
		repeat with nt in (every note whose password protected is false and (name contains q or plaintext contains q))
			if n >= lim then exit repeat
			copy (my isotime(modification date of nt) & SEP & (id of nt) & SEP & (name of nt)) to end of out
			set n to n + 1
		end repeat
	end tell
	set {tid, AppleScript's text item delimiters} to {AppleScript's text item delimiters, RS}
	set res to out as text
	set AppleScript's text item delimiters to tid
	return res
end run`

const notesRecentScript = appleIsotime + `

on run argv
	set RS to character id 30
	set SEP to character id 31
	set out to {}
	tell application "Notes"
		set ids to id of every note
		set names to name of every note
		set mods to modification date of every note
		set prots to password protected of every note
	end tell
	set n to count of ids
	repeat with i from 1 to n
		if (item i of prots) is false then
			copy (my isotime(item i of mods) & SEP & (item i of ids) & SEP & (item i of names)) to end of out
		end if
	end repeat
	set {tid, AppleScript's text item delimiters} to {AppleScript's text item delimiters, RS}
	set res to out as text
	set AppleScript's text item delimiters to tid
	return res
end run`

// `body` is HTML on the Notes side: plaintext comes back clean, and only falls back to it when a
// note (some old or locked ones) reports no plaintext at all.
const notesReadScript = `on run argv
	set i to item 1 of argv
	set SEP to character id 31
	tell application "Notes"
		set nt to note id i
		set nm to name of nt
		set pt to ""
		set bd to ""
		if (password protected of nt) is false then
			try
				set pt to plaintext of nt
			end try
			set bd to body of nt
		end if
		return nm & SEP & pt & SEP & bd
	end tell
end run`

const notesCreateScript = `on run argv
	set t to item 1 of argv
	set b to item 2 of argv
	set f to item 3 of argv
	tell application "Notes"
		if f is "" then set f to "Notes"
		if not (exists folder f) then make new folder with properties {name:f}
		set nt to make new note at folder f with properties {name:t, body:b}
		return id of nt
	end tell
end run`

// Appending means re-setting the whole HTML body with one extra <div>; bodies whose final </div>
// went missing (older note stores) get it re-added so the paragraph cannot end up nested.
const notesAppendScript = `on run argv
	set i to item 1 of argv
	set extra to item 2 of argv
	tell application "Notes"
		set nt to note id i
		if (password protected of nt) is true then error "note is password protected"
		set b to body of nt
		if b is not "" and b does not end with "</div>" then set b to b & "</div>"
		set body of nt to b & extra
		return name of nt
	end tell
end run`

type noteRow struct {
	Modified  string
	ID, Title string
}

var notesTag = regexp.MustCompile(`(?s)<[^>]*>`)
var notesBlockJoin = regexp.MustCompile(`</div>\s*<div>`)
var notesBlank = regexp.MustCompile(`\n{3,}`)

func cleanTitle(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ", recSep, " ", fldSep, " ").Replace(s)
	return strings.TrimSpace(s)
}

func parseNoteList(out string) []noteRow {
	var rows []noteRow
	for _, rec := range strings.Split(out, recSep) {
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, fldSep, 3)
		if len(f) != 3 {
			continue
		}
		rows = append(rows, noteRow{Modified: strings.TrimSpace(f[0]), ID: strings.TrimSpace(f[1]), Title: cleanTitle(f[2])})
	}
	return rows
}

func describeNoteRow(r noteRow) string {
	return fmt.Sprintf("- %s (modified %s)\n    id=%s", r.Title, r.Modified, r.ID)
}

func renderNoteList(rows []noteRow, lim int) string {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Modified > rows[j].Modified })
	if lim > 0 && len(rows) > lim {
		rows = rows[:lim]
	}
	var sb strings.Builder
	for _, r := range rows {
		sb.WriteString(describeNoteRow(r) + "\n")
	}
	return strings.TrimSpace(sb.String())
}

// notesToHTML turns plain text into the div-per-paragraph HTML Notes stores — assigning raw
// multi-line text to `body` collapses every newline into a space.
func notesToHTML(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
	var sb strings.Builder
	for _, line := range strings.Split(s, "\n") {
		sb.WriteString("<div>" + html.EscapeString(line) + "</div>")
	}
	return sb.String()
}

func stripHTML(s string) string {
	s = notesBlockJoin.ReplaceAllString(s, "\n")
	s = strings.NewReplacer("</div>", "\n", "</p>", "\n", "<br>", "\n", "<br/>", "\n", "<br />", "\n").Replace(s)
	s = html.UnescapeString(notesTag.ReplaceAllString(s, ""))
	s = notesBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// formatNoteRead turns one read record into plain paragraphs. Notes' plaintext already begins with
// the note's own title line, so the name is not prepended here — that would print it twice.
func formatNoteRead(out string) string {
	f := strings.SplitN(out, fldSep, 3)
	if len(f) != 3 {
		return cleanTitle(out)
	}
	text := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(f[1])
	if strings.TrimSpace(text) == "" {
		text = stripHTML(f[2])
	}
	if strings.TrimSpace(text) == "" {
		return cleanTitle(f[0])
	}
	return text
}

func clampLimit(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// notesErr turns AppleScript errors (which this Mac reports in Russian) into stable wording by
// matching the language-independent error numbers AppleScript always appends.
func notesErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "(-1743)"):
		return errors.New("automation permission for Notes was not granted (allow it in System Settings → Privacy & Security → Automation, or run once from the terminal and click Allow)")
	case strings.Contains(msg, "(-1728)") && strings.Contains(msg, "note id"):
		return errors.New("no note with that id — ids come from notes_search and notes_list_recent")
	}
	return err
}

// registerNotes installs the notes_* tools: searching, reading, creating and appending to the
// user's Apple Notes. Read-only tools are one AppleScript run each; create/append re-set the
// note body in the same run they read it.
func registerNotes(reg *tools.Registry) {
	installed := func() error {
		if !macAppExists("Notes") {
			return errors.New("Notes.app is not installed on this Mac")
		}
		return nil
	}
	reg.Register(
		&tools.Tool{
			Name: "notes_search", Category: "notes", Risk: tools.RiskRead,
			Description: "Search the user's Apple Notes: every note whose title or full text contains the query. Each result shows the title, modification date and the id for notes_read/notes_append.",
			Params:      tools.Obj("query", tools.Str("query", "text to find"), tools.Int("limit", "max notes (default 10, max 50)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				if err := tools.ConfirmIfTainted(ctx, env, "notes_search", "your Apple Notes"); err != nil { // a page must not be able to direct reads of the user's notes
					return "", err
				}
				a, err := tools.Decode[struct {
					Query string
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Query) == "" {
					return "", errors.New("query is required")
				}
				lim := clampLimit(a.Limit, 10, 50)
				out, err := osascript(ctx, notesSearchScript, a.Query, strconv.Itoa(lim))
				if err != nil {
					return "", notesErr(err)
				}
				rows := parseNoteList(out)
				if len(rows) == 0 {
					return fmt.Sprintf("No notes matching %q.", a.Query), nil
				}
				return renderNoteList(rows, lim), nil
			},
		},
		&tools.Tool{
			Name: "notes_list_recent", Category: "notes", Risk: tools.RiskRead,
			Description: "List the user's most recently modified Apple Notes, with the id for notes_read/notes_append.",
			Params:      tools.Obj("", tools.Int("limit", "max notes (default 10, max 50)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				if err := tools.ConfirmIfTainted(ctx, env, "notes_list_recent", "your Apple Notes"); err != nil { // a page must not be able to direct reads of the user's notes
					return "", err
				}
				a, err := tools.Decode[struct {
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				lim := clampLimit(a.Limit, 10, 50)
				out, err := osascript(ctx, notesRecentScript)
				if err != nil {
					return "", notesErr(err)
				}
				rows := parseNoteList(out)
				if len(rows) == 0 {
					return "No notes.", nil
				}
				return renderNoteList(rows, lim), nil
			},
		},
		&tools.Tool{
			Name: "notes_read", Category: "notes", Risk: tools.RiskRead,
			Description: "Read one Apple Note in full, as clean text. `id` is the long x-coredata:// string from notes_search or notes_list_recent.",
			Params:      tools.Obj("id", tools.Str("id", "note id from notes_search/notes_list_recent")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				if err := tools.ConfirmIfTainted(ctx, env, "notes_read", "your Apple Notes"); err != nil { // a page must not be able to direct reads of the user's notes
					return "", err
				}
				a, err := tools.Decode[struct {
					ID string
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.ID) == "" {
					return "", errors.New("id is required (it comes from notes_search or notes_list_recent)")
				}
				out, err := osascript(ctx, notesReadScript, a.ID)
				if err != nil {
					return "", notesErr(err)
				}
				return formatNoteRead(out), nil
			},
		},
		&tools.Tool{
			Name: "notes_create", Category: "notes", Risk: tools.RiskWrite,
			Description: "Create a note in Apple Notes (it syncs to the user's iPhone too). body keeps its line breaks as paragraphs; folder is created if missing (default: Notes). Returns the new note's id.",
			Params: tools.Obj("title", tools.Str("title", "note title"), tools.Str("body", "note text (optional; paragraphs on separate lines)"),
				tools.Str("folder", "folder name (default \"Notes\", created if missing)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				a, err := tools.Decode[struct {
					Title, Body, Folder string
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Title) == "" {
					return "", errors.New("title is required")
				}
				folder := a.Folder
				if folder == "" {
					folder = "Notes"
				}
				out, err := osascript(ctx, notesCreateScript, a.Title, notesToHTML(a.Body), folder)
				if err != nil {
					return "", notesErr(err)
				}
				return fmt.Sprintf("Created %q in folder %q (id=%s). The id works with notes_read and notes_append.", a.Title, folder, strings.TrimSpace(out)), nil
			},
		},
		&tools.Tool{
			Name: "notes_append", Category: "notes", Risk: tools.RiskWrite,
			Description: "Append a paragraph to the end of an existing Apple Note. `id` is the long x-coredata:// string from notes_search or notes_list_recent.",
			Params:      tools.Obj("id,text", tools.Str("id", "note id from notes_search/notes_list_recent"), tools.Str("text", "text to append (each line becomes a paragraph)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				a, err := tools.Decode[struct {
					ID, Text string
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.ID) == "" {
					return "", errors.New("id is required (it comes from notes_search or notes_list_recent)")
				}
				if strings.TrimSpace(a.Text) == "" {
					return "", errors.New("text is required")
				}
				out, err := osascript(ctx, notesAppendScript, a.ID, notesToHTML(a.Text))
				if err != nil {
					return "", notesErr(err)
				}
				return fmt.Sprintf("Appended to %q.", cleanTitle(out)), nil
			},
		},
	)
}
