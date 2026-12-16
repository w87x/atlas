package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

func setup(t *testing.T) (*tools.Registry, Deps, *Downloader, *ProcessManager) {
	d := testutil.DB(t)
	st := settings.New(d.Pool)
	deps := Deps{DB: d.Pool, Settings: st, DataDir: t.TempDir()}
	reg := tools.NewRegistry(d.Pool)
	dl, pm := Register(reg, deps)
	return reg, deps, dl, pm
}

func run(t *testing.T, reg *tools.Registry, name string, args any) (string, error) {
	tool, ok := reg.Get(name)
	if !ok {
		t.Fatalf("no tool %s", name)
	}
	b, _ := json.Marshal(args)
	return tool.Run(context.Background(), &tools.Env{Agent: "t"}, b)
}

func TestFilePolicyShellAndBookmarks(t *testing.T) {
	reg, deps, _, _ := setup(t)
	if out, err := run(t, reg, "file_write", map[string]any{"path": "notes/a.txt", "content": "hello"}); err != nil || !strings.Contains(out, "notes/a.txt") {
		t.Fatalf("write in workspace: %q %v", out, err)
	}
	if out, err := run(t, reg, "file_read", map[string]any{"path": "notes/a.txt"}); err != nil || !strings.Contains(out, "1\thello") {
		t.Fatalf("read: %q %v", out, err)
	}
	home, _ := os.UserHomeDir()
	for _, bad := range []string{filepath.Join(home, ".ssh", "id_rsa"), "/etc/passwd"} {
		if _, err := run(t, reg, "file_read", map[string]any{"path": bad}); err == nil {
			t.Fatalf("reading %s must be refused", bad)
		}
	}
	if _, err := run(t, reg, "file_write", map[string]any{"path": filepath.Join(home, "Desktop", "prism-should-not-exist.txt"), "content": "x"}); err == nil {
		t.Fatal("writing outside the data dir/roots must be refused")
	}
	// shell: output capture, exit status, timeout kills the process group
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "echo hi; exit 3"}); !strings.Contains(out, "hi") || !strings.Contains(out, "exit status 3") {
		t.Fatalf("shell: %q", out)
	}
	start := time.Now()
	if out, _ := run(t, reg, "code_shell", map[string]any{"command": "sleep 30", "timeout_s": 1}); !strings.Contains(out, "timed out") || time.Since(start) > 8*time.Second {
		t.Fatalf("timeout: %q after %s", out, time.Since(start))
	}
	// bookmarks: ranked lookup
	_, _ = run(t, reg, "bookmark_add", map[string]any{"url": "https://pcpartpicker.com", "title": "PCPartPicker", "description": "compare PC hardware prices", "keywords": []string{"pc", "prices"}})
	_, _ = run(t, reg, "bookmark_add", map[string]any{"url": "https://recipes.example", "title": "Recipes", "description": "cooking"})
	if out, _ := run(t, reg, "bookmark_find", map[string]any{"query": "hardware prices"}); !strings.HasPrefix(out, "#1 PCPartPicker") {
		t.Fatalf("bookmark_find: %q", out)
	}
	_ = deps
}

func TestDownloadWithProgressAndResume(t *testing.T) {
	reg, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true}) // test server is on loopback
	payload := strings.Repeat("0123456789", 30000)                                                 // 300 KB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rg := r.Header.Get("Range"); strings.HasPrefix(rg, "bytes=") {
			var from int
			fmt.Sscanf(rg, "bytes=%d-", &from)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, payload[from:])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		fmt.Fprint(w, payload)
	}))
	defer srv.Close()
	ctx := context.Background()
	// simulate an interrupted earlier attempt: a .part file with the first 100 bytes exists
	dest := filepath.Join(dl.d.DataDir, "downloads", "data.bin")
	_ = os.MkdirAll(filepath.Dir(dest), 0o755)
	_ = os.WriteFile(dest+".part", []byte(payload[:100]), 0o644)
	x, err := dl.Start(ctx, srv.URL+"/data.bin", "data.bin", "Scout")
	if err != nil {
		t.Fatal(err)
	}
	var fin Download
	for i := 0; i < 100; i++ {
		fin, _ = dl.Get(ctx, x.ID)
		if fin.Status == "done" || fin.Status == "failed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	b, _ := os.ReadFile(dest)
	if fin.Status != "done" || string(b) != payload || fin.Bytes != int64(len(payload)) {
		t.Fatalf("download: %+v len=%d", fin, len(b))
	}
	out, _ := run(t, reg, "download_status", map[string]any{"id": x.ID})
	if !strings.Contains(out, "done") {
		t.Fatalf("status tool: %q", out)
	}
}

func TestRSSParsesRSSAndAtom(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/atom" {
			fmt.Fprint(w, `<feed xmlns="http://www.w3.org/2005/Atom"><title>A</title><entry><title>One</title><link href="https://x/1"/><id>1</id><updated>2026-01-01</updated><summary>s &amp; t</summary></entry></feed>`)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>R</title><item><title>Hello</title><link>https://y/1</link><pubDate>Mon</pubDate><description>&lt;p&gt;Body&lt;/p&gt;</description><guid>g1</guid></item></channel></rss>`)
	}))
	defer site.Close()
	title, items, err := ReadFeedAllow(context.Background(), site.URL+"/rss", 5, true)
	if err != nil || title != "R" || len(items) != 1 || items[0].Summary != "Body" || items[0].ID != "g1" {
		t.Fatalf("rss: %q %+v %v", title, items, err)
	}
	title, items, err = ReadFeedAllow(context.Background(), site.URL+"/atom", 5, true)
	if err != nil || title != "A" || items[0].Link != "https://x/1" {
		t.Fatalf("atom: %q %+v %v", title, items, err)
	}
}

// Secrets stay unreadable however the path is spelled: case variants on case-insensitive filesystems,
// symlinks pointing into them, and the browser profile that holds logged-in sessions.
func TestFilePolicyResistsAliasing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), []byte("PRIVATE"), 0o600)
	_ = os.WriteFile(filepath.Join(home, "notes.txt"), []byte("hello"), 0o644)
	_ = os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(home, "innocent"))
	reg, deps, _, _ := setup(t)
	_ = os.MkdirAll(filepath.Join(deps.DataDir, "browser-profile"), 0o755)
	_ = os.WriteFile(filepath.Join(deps.DataDir, "browser-profile", "Cookies"), []byte("session"), 0o644)

	if out, err := run(t, reg, "file_read", map[string]any{"path": filepath.Join(home, "notes.txt")}); err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("ordinary file must stay readable: %q %v", out, err)
	}
	blocked := []string{
		filepath.Join(home, ".ssh", "id_ed25519"),
		filepath.Join(home, "innocent", "id_ed25519"), // symlink into .ssh
		filepath.Join(deps.DataDir, "browser-profile", "Cookies"),
	}
	if foldCase {
		blocked = append(blocked, filepath.Join(home, ".SSH", "id_ed25519"), filepath.Join(home, ".Ssh", "ID_ED25519"))
	}
	for _, p := range blocked {
		if out, err := run(t, reg, "file_read", map[string]any{"path": p}); err == nil || strings.Contains(out, "PRIVATE") || strings.Contains(out, "session") {
			t.Errorf("%s must be protected (out=%q err=%v)", p, out, err)
		}
	}
	// a recursive search from home must not read into protected trees or through links
	out, _ := run(t, reg, "file_search", map[string]any{"query": "PRIVATE", "path": home})
	if strings.Contains(out, "PRIVATE") || strings.Contains(out, "id_ed25519") {
		t.Fatalf("file_search leaked a protected file: %q", out)
	}
}

// Reads are auto-approved, so when untrusted content is in the turn a read outside the PRISM data dir
// must ask first (otherwise an injected instruction can read a file and then send it out).
func TestTaintedReadOutsideDataDirAsks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.WriteFile(filepath.Join(home, "diary.txt"), []byte("dear diary"), 0o644)
	reg, deps, _, _ := setup(t)
	_ = os.MkdirAll(filepath.Join(deps.DataDir, "work"), 0o755)
	_ = os.WriteFile(filepath.Join(deps.DataDir, "work", "scratch.txt"), []byte("mine"), 0o644)
	tool, _ := reg.Get("file_read")
	asked := 0
	answer := "deny"
	env := &tools.Env{Agent: "t", Tainted: true, Ask: func(ctx context.Context, q tools.Question) (string, error) {
		asked++
		return answer, nil
	}}
	rd := func(p string) (string, error) {
		b, _ := json.Marshal(map[string]any{"path": p})
		return tool.Run(context.Background(), env, b)
	}
	if out, err := rd(filepath.Join(home, "diary.txt")); err == nil || strings.Contains(out, "diary") || asked != 1 {
		t.Fatalf("denied tainted read: out=%q err=%v asked=%d", out, err, asked)
	}
	answer = "allow"
	if out, err := rd(filepath.Join(home, "diary.txt")); err != nil || !strings.Contains(out, "dear diary") || asked != 2 {
		t.Fatalf("allowed tainted read: out=%q err=%v asked=%d", out, err, asked)
	}
	if out, err := rd("scratch.txt"); err != nil || !strings.Contains(out, "mine") || asked != 2 {
		t.Fatalf("the workspace must not ask: out=%q err=%v asked=%d", out, err, asked)
	}
	env.Tainted = false
	if _, err := rd(filepath.Join(home, "diary.txt")); err != nil || asked != 2 {
		t.Fatalf("clean turns must not ask: asked=%d err=%v", asked, err)
	}
}

// file_grep: the one-call way to find something in a big file — streams, so a hit past every
// window and cap still comes back in one call; a match list stays a list (limits, output cap).
func TestFileGrep(t *testing.T) {
	reg, deps, _, _ := setup(t)
	var sb strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&sb, "line %06d filler text\n", i)
	}
	sb.WriteString("line 005001 the NEEDLE sits here\n")
	big := filepath.Join(deps.DataDir, "work", "big.log")
	if err := os.MkdirAll(filepath.Dir(big), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// one call finds the needle at the very end, with its line number
	out, err := run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "NEEDLE"})
	if err != nil || !strings.Contains(out, "5001\tline 005001 the NEEDLE sits here") {
		t.Fatalf("grep must find the needle at the end, got %q err %v", out, err)
	}

	// case-insensitive comes from the regex itself
	if out, err := run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "(?i)needle"}); err != nil || !strings.Contains(out, "5001\t") {
		t.Fatalf("(?i) must match, got %q err %v", out, err)
	}

	// the match limit stops the report and says so
	out, _ = run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "line 0000", "limit": 3})
	if !strings.Contains(out, "3\tline 000003") || !strings.Contains(out, "stopped at 3 matches") {
		t.Fatalf("the limit must cap and note, got:\n%s", out)
	}

	// no matches, bad pattern, empty pattern
	if out, err := run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "nothing-matches-this"}); err != nil || out != "(no matches)" {
		t.Fatalf("no matches must say so, got %q err %v", out, err)
	}
	if _, err := run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "(unclosed"}); err == nil {
		t.Fatal("a bad pattern must fail, not silently match")
	}
	if _, err := run(t, reg, "file_grep", map[string]any{"path": "big.log", "pattern": "  "}); err == nil {
		t.Fatal("an empty pattern must fail: it would dump the whole file through the back door")
	}

	// the same read policy as file_read: protected paths stay refused
	home, _ := os.UserHomeDir()
	if _, err := run(t, reg, "file_grep", map[string]any{"path": filepath.Join(home, ".ssh", "id_rsa"), "pattern": "ANY"}); err == nil {
		t.Fatal("grep must respect the read policy, not become a side door")
	}

	// the output cap keeps a match list a list, not a dump
	fat := filepath.Join(deps.DataDir, "work", "fat.log")
	var sbf strings.Builder
	for i := 1; i <= 10; i++ {
		sbf.WriteString(strings.Repeat("x", 20*1024) + "\n")
	}
	if err := os.WriteFile(fat, []byte(sbf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ = run(t, reg, "file_grep", map[string]any{"path": "fat.log", "pattern": "x{10}", "limit": 100})
	if !strings.Contains(out, "output capped") {
		t.Fatalf("huge match text must hit the output cap, got %d chars", len(out))
	}
}

// file_transform: the declared sed/awk lane — keep, drop, sub, fields, streaming, in order.
func TestFileTransform(t *testing.T) {
	reg, deps, _, _ := setup(t)
	wr := func(rel, content string) {
		p := filepath.Join(deps.DataDir, "work", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// keep + sub + fields: the pipeline reads like one awk line
	wr("app.log", "2026-01-01 ERROR disk full\n2026-01-01 INFO ok\n2026-01-02 ERROR io timeout\n")
	out, err := run(t, reg, "file_transform", map[string]any{
		"path": "app.log", "to": "errors.txt",
		"ops": []map[string]any{
			{"keep": "ERROR"},
			{"pattern": "^[0-9-]+ ", "replace": ""},
			{"fields": "2-3"},
		},
	})
	if err != nil || !strings.Contains(out, "Wrote 2 of 3 lines") || !strings.Contains(out, "First: disk full") {
		t.Fatalf("the pipeline must summarize honestly, got %q err %v", out, err)
	}
	if out, err := run(t, reg, "file_read", map[string]any{"path": "errors.txt"}); err != nil ||
		!strings.Contains(out, "1\tdisk full") || !strings.Contains(out, "2\tio timeout") {
		t.Fatalf("the output file must hold exactly the transformed lines, got:\n%s", out)
	}

	// drop + fields with an explicit separator: CSV columns, header removed
	wr("people.csv", "name,age,city\nAnn,34,Berlin\nBob,29,Rome\n")
	if _, err := run(t, reg, "file_transform", map[string]any{
		"path": "people.csv", "to": "names.csv",
		"ops": []map[string]any{
			{"drop": "^name,"},
			{"fields": "1,3", "sep": ","},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(deps.DataDir, "work", "names.csv")); string(b) != "Ann,Berlin\nBob,Rome\n" {
		t.Fatalf("CSV extraction must be exact, got %q", string(b))
	}

	// a missing field is empty, awk-style
	if _, err := run(t, reg, "file_transform", map[string]any{
		"path": "people.csv", "to": "col.csv",
		"ops": []map[string]any{{"fields": "5", "sep": ","}},
	}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(deps.DataDir, "work", "col.csv")); string(b) != "\n\n\n" {
		t.Fatalf("a missing field must be an empty line, got %q", string(b))
	}

	// streaming: a file far past any window or budget transforms in one call
	var sb strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&sb, "row %06d %s\n", i, "KEY")
	}
	wr("big.log", sb.String())
	out, err = run(t, reg, "file_transform", map[string]any{
		"path": "big.log", "to": "kept.log",
		"ops": []map[string]any{
			{"keep": "KEY"},
			{"pattern": "KEY", "replace": "kept"},
		},
	})
	if err != nil || !strings.Contains(out, "Wrote 5000 of 5000 lines") || !strings.Contains(out, "First: row 000001 kept") {
		t.Fatalf("the big file must stream in one call, got %q err %v", out, err)
	}

	// the input is untouched by all of the above
	if out, _ := run(t, reg, "file_grep", map[string]any{"path": "app.log", "pattern": "INFO"}); !strings.Contains(out, "2\t") {
		t.Fatalf("the input file must be untouched, got %q", out)
	}

	// every way a declared pipeline can be wrong fails on its own text, before a line is touched
	bad := []map[string]any{
		{"path": "app.log", "to": "x.txt"}, // no ops
		{"path": "app.log", "to": "x.txt", "ops": []map[string]any{{"keep": "a", "drop": "b"}}}, // two actions
		{"path": "app.log", "to": "x.txt", "ops": []map[string]any{{"pattern": "a"}}},           // sub without replace
		{"path": "app.log", "to": "x.txt", "ops": []map[string]any{{"keep": "(unclosed"}}},      // bad regex
		{"path": "app.log", "to": "x.txt", "ops": []map[string]any{{"fields": "0-2"}}},          // bad field spec
		{"path": "app.log", "to": "app.log", "ops": []map[string]any{{"keep": "a"}}},            // in place
		{"path": "app.log", "to": "/etc/nope.txt", "ops": []map[string]any{{"keep": "a"}}},      // outside write roots
	}
	for i, args := range bad {
		if _, err := run(t, reg, "file_transform", args); err == nil {
			t.Fatalf("case %d must fail: %+v", i, args)
		}
	}

	// nothing survived: the summary says so instead of pretending an empty file is fine
	wr("empty-in.log", "a\nb\n")
	if out, err := run(t, reg, "file_transform", map[string]any{
		"path": "empty-in.log", "to": "empty-out.txt", "ops": []map[string]any{{"keep": "zzz"}},
	}); err != nil || !strings.Contains(out, "Nothing survived") {
		t.Fatalf("a zero-line result must say so, got %q err %v", out, err)
	}
}
