package builtin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"atlas/internal/settings"
	"atlas/internal/textutil"
	"atlas/internal/tools"
)

// Paths agents can never read, regardless of configuration (secrets), relative to the home directory.
var alwaysDenied = []string{
	".ssh", ".aws", ".gnupg", ".config/gcloud", ".config/gh", ".config/himalaya", ".kube", ".docker", ".netrc", ".npmrc", ".pgpass",
	".atlas/config.json",
	"Library/Keychains", "Library/Cookies", "Library/Mail", "Library/Messages", "Library/Safari",
	"Library/Application Support/Google/Chrome", "Library/Application Support/BraveSoftware", "Library/Application Support/Firefox",
	"Library/Application Support/Microsoft Edge",
}

func homeDir() string { h, _ := os.UserHomeDir(); return h }

func (d Deps) fsConfig(ctx context.Context) FSConfig {
	return settings.Load(ctx, d.Settings, "fs", FSConfig{})
}

// foldCase is true on filesystems that are case-insensitive by default (macOS, Windows): ~/.SSH is ~/.ssh there.
var foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// The grep lane: a match list must stay a list, not a dump of the file through the back door.
const (
	grepDefaultLimit = 200         // matched lines reported when the caller gives none
	grepMaxLimit     = 2000        // hard ceiling on reported matches, however the caller asks
	grepMaxLine      = 1024 * 1024 // one line may be at most 1MB before the scan gives up
	grepOutCap       = 64 * 1024   // bytes of match text before the report is cut
)

// The transform lane: a pipeline is declared, not programmed — a small model cannot get it
// wrong the way it gets JavaScript wrong, and every step is per-line, so the whole file streams.
const (
	transformMaxOps   = 32   // steps one pipeline may chain
	transformFieldMax = 1000 // highest field index a spec may name
)

// transformOp is one declared step of a file_transform pipeline. Exactly one action per entry
// (compileTransform enforces it): keep, drop, sub (pattern+replace) or fields (+sep).
type transformOp struct {
	Keep    string  `json:"keep"`
	Drop    string  `json:"drop"`
	Pattern string  `json:"pattern"`
	Replace *string `json:"replace"` // pointer: an explicit "" deletes matches, a missing one is an error
	Fields  string  `json:"fields"`
	Sep     string  `json:"sep"`
}

// transformStep is a compiled op: the regex pre-compiled, the field ranges pre-parsed.
type transformStep struct {
	kind  string // keep | drop | sub | fields
	re    *regexp.Regexp
	repl  string
	picks [][2]int // field ranges, 1-based inclusive
	sep   string
}

// apply runs one step over one line: the new line, and whether it survives.
func (s transformStep) apply(line string) (string, bool) {
	switch s.kind {
	case "keep":
		return line, s.re.MatchString(line)
	case "drop":
		return line, !s.re.MatchString(line)
	case "sub":
		return s.re.ReplaceAllString(line, s.repl), true
	default: // fields
		var parts []string
		if s.sep == "" {
			parts = strings.Fields(line) // awk-style: whitespace runs
		} else {
			parts = strings.Split(line, s.sep)
		}
		join := s.sep
		if join == "" {
			join = " "
		}
		var out []string
		for _, r := range s.picks {
			for i := r[0]; i <= r[1]; i++ {
				if i <= len(parts) {
					out = append(out, parts[i-1])
				} else {
					out = append(out, "") // a missing field is empty, awk-style
				}
			}
		}
		return strings.Join(out, join), true
	}
}

// parseFieldSpec reads "2,4-6" into inclusive 1-based ranges.
func parseFieldSpec(spec string) ([][2]int, error) {
	var picks [][2]int
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		lo, hi := part, part
		if i := strings.Index(part, "-"); i >= 0 {
			lo, hi = part[:i], part[i+1:]
		}
		n, err := strconv.Atoi(lo)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("bad field %q: fields are 1-based numbers or ranges like 2-6", part)
		}
		end := n
		if hi != lo {
			if end, err = strconv.Atoi(hi); err != nil || end < n {
				return nil, fmt.Errorf("bad field %q: the range end must be a number at least the start", part)
			}
		}
		if end > transformFieldMax {
			return nil, fmt.Errorf("bad field %q: at most %d", part, transformFieldMax)
		}
		picks = append(picks, [2]int{n, end})
	}
	return picks, nil
}

// compileTransform validates the declared pipeline once, before a single line is read: errors
// name the op so a bad call fails on its own text instead of half-transforming a file.
func compileTransform(ops []transformOp) ([]transformStep, error) {
	if len(ops) == 0 {
		return nil, errors.New("file_transform needs at least one op: keep, drop, sub or fields")
	}
	if len(ops) > transformMaxOps {
		return nil, fmt.Errorf("a transform takes at most %d ops", transformMaxOps)
	}
	out := make([]transformStep, 0, len(ops))
	for i, op := range ops {
		actions := 0
		for _, set := range []string{op.Keep, op.Drop, op.Fields} {
			if set != "" {
				actions++
			}
		}
		if op.Pattern != "" || op.Replace != nil {
			actions++
		}
		if actions != 1 {
			return nil, fmt.Errorf("op %d must carry exactly one action (keep, drop, sub or fields)", i+1)
		}
		var step transformStep
		var err error
		switch {
		case op.Keep != "":
			step = transformStep{kind: "keep"}
			step.re, err = regexp.Compile(op.Keep)
		case op.Drop != "":
			step = transformStep{kind: "drop"}
			step.re, err = regexp.Compile(op.Drop)
		case op.Fields != "":
			step = transformStep{kind: "fields", sep: op.Sep}
			step.picks, err = parseFieldSpec(op.Fields)
		default: // sub
			if op.Replace == nil {
				return nil, fmt.Errorf("op %d is a substitution without replace (use \"\" to delete matches)", i+1)
			}
			step = transformStep{kind: "sub", repl: *op.Replace}
			step.re, err = regexp.Compile(op.Pattern)
		}
		if err != nil {
			return nil, fmt.Errorf("op %d: %w", i+1, err)
		}
		out = append(out, step)
	}
	return out, nil
}

// canonical resolves symlinks in the longest existing prefix of p, so a link cannot smuggle a protected
// or out-of-bounds location past the prefix checks.
func canonical(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				r = filepath.Join(r, rest[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

func hasPrefixPath(p, r string) bool {
	if len(p) < len(r) {
		return false
	}
	head := p[:len(r)]
	if foldCase {
		if !strings.EqualFold(head, r) {
			return false
		}
	} else if head != r {
		return false
	}
	return len(p) == len(r) || p[len(r)] == filepath.Separator
}

// underRoots is the cheap prefix test against already-canonical roots (used per entry while walking).
func underRoots(p string, roots []string) bool {
	for _, r := range roots {
		if hasPrefixPath(p, r) {
			return true
		}
	}
	return false
}

func underAny(p string, roots []string) bool {
	canon := make([]string, len(roots))
	for i, r := range roots {
		canon[i] = canonical(expandHome(r))
	}
	return underRoots(canonical(p), canon)
}

func (d Deps) resolve(ctx context.Context, p string) (string, error) {
	p = expandHome(strings.TrimSpace(p))
	if p == "" {
		return "", errors.New("empty path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(d.DataDir, "work", p)
	}
	return canonical(p), nil
}

// denyRoots lists every location agents may never read (built-in secrets plus the user's read-deny list).
func (d Deps) denyRoots(ctx context.Context) []string {
	home := homeDir()
	out := []string{filepath.Join(d.DataDir, "browser-profile")} // logged-in browser sessions
	for _, x := range alwaysDenied {
		out = append(out, filepath.Join(home, x))
	}
	out = append(out, d.fsConfig(ctx).ReadDeny...)
	for i, r := range out {
		out[i] = canonical(expandHome(r))
	}
	return out
}

func (d Deps) canRead(ctx context.Context, p string) error {
	// os.TempDir() is the Go runtime's own per-process scratch dir (/var/folders/…/T on macOS) — not what
	// anyone means by "put it in /tmp". /tmp itself (symlinked to /private/tmp on macOS) is the single most
	// common place a user drops a file for an agent to pick up, and canonical() already resolves the
	// symlink, so listing it here is enough; without it, a plainly-stated "/tmp/foo" in a task prompt was
	// silently rejected, pushing an agent into increasingly convoluted (and context-expensive) workarounds.
	if !underAny(p, []string{homeDir(), d.DataDir, os.TempDir(), "/tmp", "/Volumes"}) {
		return fmt.Errorf("reading outside your home directory is not allowed: %s", p)
	}
	if underRoots(canonical(p), d.denyRoots(ctx)) {
		return fmt.Errorf("path is protected or denied by configuration: %s", p)
	}
	return nil
}

// canReadTurn is canRead plus a confirmation when untrusted content is in the turn and the path is
// outside the atlas data dir (the workspace and artifacts stay frictionless).
func (d Deps) canReadTurn(ctx context.Context, env *tools.Env, tool, p string) error {
	if err := d.canRead(ctx, p); err != nil {
		return err
	}
	if !underAny(p, []string{d.DataDir}) {
		return tools.ConfirmIfTainted(ctx, env, tool, p)
	}
	return nil
}

// DenyRoots lists the locations agents may never read (used to confine plugins the same way).
func (d Deps) DenyRoots(ctx context.Context) []string { return d.denyRoots(ctx) }

// CanReadPath applies the agents' read policy (protected locations, home/data-dir bounds) to a path.
func (d Deps) CanReadPath(ctx context.Context, p string) error {
	rp, err := d.resolve(ctx, p)
	if err != nil {
		return err
	}
	return d.canRead(ctx, rp)
}

func (d Deps) canWrite(ctx context.Context, p string) error {
	if err := d.canRead(ctx, p); err != nil {
		return err
	}
	roots := append([]string{d.DataDir}, d.fsConfig(ctx).WriteRoots...)
	if !underAny(p, roots) {
		return fmt.Errorf("writing is only allowed inside the atlas data dir or configured write roots (%s); use artifact_save for deliverables", strings.Join(roots, ", "))
	}
	return nil
}

func registerFiles(reg *tools.Registry, d Deps) {
	reg.Register(
		&tools.Tool{
			Name: "file_read", Category: "files", Risk: tools.RiskRead,
			Description: "Read a text file (UTF-8). Relative paths resolve inside the atlas workspace. Use offset/limit (lines) for big files.",
			Params: tools.Obj("path", tools.Str("path", "file path"), tools.Int("offset", "first line, 1-based (default 1)"),
				tools.Int("limit", "max lines (default 400)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path          string
					Offset, Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canReadTurn(ctx, env, "file_read", p); err != nil {
					return "", err
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return "", err
				}
				if !utf8.Valid(b) {
					return "", fmt.Errorf("%s is not a UTF-8 text file (%d bytes)", p, len(b))
				}
				lines := strings.Split(string(b), "\n")
				if a.Offset < 1 {
					a.Offset = 1
				}
				if a.Limit <= 0 {
					a.Limit = 400
				}
				start := a.Offset - 1
				if start >= len(lines) {
					return fmt.Sprintf("(file has %d lines)", len(lines)), nil
				}
				end := min(start+a.Limit, len(lines))
				var sb strings.Builder
				for i := start; i < end; i++ {
					fmt.Fprintf(&sb, "%d\t%s\n", i+1, lines[i])
				}
				if end < len(lines) {
					fmt.Fprintf(&sb, "…[%d more lines; continue with offset=%d]\n", len(lines)-end, end+1)
				}
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "file_grep", Category: "files", Risk: tools.RiskRead,
			Description: "Search a text file for lines matching a regex (Go syntax; prefix (?i) for case-insensitive) and get line-number matches in one call — the way to find something in a big file instead of paging file_read windows. Streams, so file size does not matter; grep for a marker first, then file_read a small window around the hit.",
			Params: tools.Obj("path", tools.Str("path", "file path"),
				tools.Str("pattern", "regular expression (Go syntax), e.g. error|warn|(?i)needle"),
				tools.Int("limit", "max matched lines to report (default 200)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path    string `json:"path"`
					Pattern string `json:"pattern"`
					Limit   int    `json:"limit"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Pattern) == "" {
					return "", errors.New("file_grep needs a pattern (an empty one would match every line)")
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canReadTurn(ctx, env, "file_grep", p); err != nil {
					return "", err
				}
				re, err := regexp.Compile(a.Pattern)
				if err != nil {
					return "", fmt.Errorf("bad pattern: %w", err)
				}
				if a.Limit <= 0 {
					a.Limit = grepDefaultLimit
				}
				a.Limit = min(a.Limit, grepMaxLimit)
				f, err := os.Open(p)
				if err != nil {
					return "", err
				}
				defer f.Close()
				var sb strings.Builder
				found, line, capped := 0, 0, false
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 64*1024), grepMaxLine)
				for sc.Scan() {
					line++
					t := sc.Text()
					if !utf8.ValidString(t) {
						return "", fmt.Errorf("%s is not a UTF-8 text file (line %d)", p, line)
					}
					if !re.MatchString(t) {
						continue
					}
					found++
					fmt.Fprintf(&sb, "%d\t%s\n", line, t)
					if sb.Len() >= grepOutCap { // the report must stay a list, not a dump
						capped = true
						break
					}
					if found >= a.Limit {
						break
					}
				}
				if err := sc.Err(); err != nil {
					if errors.Is(err, bufio.ErrTooLong) {
						return "", fmt.Errorf("%s has a line longer than %d bytes (line %d); code_shell can handle it", p, grepMaxLine, line+1)
					}
					return "", err
				}
				if found == 0 {
					return "(no matches)", nil
				}
				out := strings.TrimRight(sb.String(), "\n")
				if capped {
					out += fmt.Sprintf("\n…[output capped at %d chars after %d matches — narrow the pattern or lower the limit]", grepOutCap, found)
				} else if found >= a.Limit {
					out += fmt.Sprintf("\n(stopped at %d matches, the limit — narrow the pattern or raise it for more)", found)
				}
				return out, nil
			},
		},
		&tools.Tool{
			Name: "file_transform", Category: "files", Risk: tools.RiskWrite,
			Description: "Rewrite a text file line by line, streaming — the declarative sed/awk lane: keep only lines matching a regex, drop lines, substitute a regex inside each line ($1 for a group), or extract fields (awk $N, ranges like 2,4-6). Ops run in order, one action per entry, and file size does not matter: nothing big enters any context, the result is one summary line. Writes a NEW file (to); the input is untouched, and in-place is refused. code_shell stays for everything a pipeline cannot say.",
			Params: tools.Obj("path,to,ops",
				tools.Str("path", "input file"),
				tools.Str("to", "output file (new content; the input is not changed)"),
				tools.ObjList("ops", "ordered pipeline, one action per entry: {keep: regex} | {drop: regex} | {pattern, replace} | {fields: \"2,4-6\", sep: \"\\t\"}", "",
					tools.Str("keep", "only lines matching this regex survive"),
					tools.Str("drop", "lines matching this regex are removed"),
					tools.Str("pattern", "substitution: regex applied inside each line"),
					tools.Str("replace", "what to write for a match ($1 for a group; \"\" deletes it)"),
					tools.Str("fields", "extract these fields: 1-based, comma list, ranges like 2-6"),
					tools.Str("sep", "field separator (default: whitespace runs)"))),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path string        `json:"path"`
					To   string        `json:"to"`
					Ops  []transformOp `json:"ops"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.To) == "" {
					return "", errors.New("file_transform needs the output path (to)")
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canReadTurn(ctx, env, "file_transform", p); err != nil {
					return "", err
				}
				to, err := d.resolve(ctx, a.To)
				if err != nil {
					return "", err
				}
				if err := d.canWrite(ctx, to); err != nil {
					return "", err
				}
				if to == p {
					return "", errors.New("file_transform writes a new file; give to a path other than the input (rewrite in place is refused)")
				}
				steps, err := compileTransform(a.Ops)
				if err != nil {
					return "", err
				}
				in, err := os.Open(p)
				if err != nil {
					return "", err
				}
				defer in.Close()
				if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
					return "", err
				}
				out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
				if err != nil {
					return "", err
				}
				w := bufio.NewWriter(out)
				total, written := 0, 0
				first := ""
				sc := bufio.NewScanner(in)
				sc.Buffer(make([]byte, 64*1024), grepMaxLine)
				for sc.Scan() {
					total++
					line := sc.Text()
					if !utf8.ValidString(line) {
						out.Close()
						return "", fmt.Errorf("%s is not a UTF-8 text file (line %d)", p, total)
					}
					keep := true
					for _, s := range steps {
						if line, keep = s.apply(line); !keep {
							break
						}
					}
					if !keep {
						continue
					}
					if written == 0 {
						first = line
					}
					written++
					fmt.Fprintln(w, line)
				}
				if err := sc.Err(); err != nil {
					out.Close()
					if errors.Is(err, bufio.ErrTooLong) {
						return "", fmt.Errorf("%s has a line longer than %d bytes (line %d); code_shell can handle it", p, grepMaxLine, total+1)
					}
					return "", err
				}
				if err := w.Flush(); err != nil {
					out.Close()
					return "", err
				}
				if err := out.Close(); err != nil {
					return "", err
				}
				sum := fmt.Sprintf("Wrote %d of %d lines to %s.", written, total, to)
				if written == 0 {
					return sum + " Nothing survived the pipeline — check the ops before trusting the empty file.", nil
				}
				return sum + " First: " + textutil.Brief(first, 160), nil
			},
		},
		&tools.Tool{
			Name: "file_write", Category: "files", Risk: tools.RiskWrite,
			Description: "Write a text file (creates parent directories). Only inside the atlas data dir/workspace or configured write roots. mode: overwrite (default) or append.",
			Params: tools.Obj("path,content", tools.Str("path", "file path"), tools.Str("content", "text"),
				tools.Enum("mode", "overwrite or append", "overwrite", "append")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ Path, Content, Mode string }](raw)
				if err != nil {
					return "", err
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canWrite(ctx, p); err != nil {
					return "", err
				}
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return "", err
				}
				flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
				if a.Mode == "append" {
					flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
				}
				f, err := os.OpenFile(p, flag, 0o644)
				if err != nil {
					return "", err
				}
				defer f.Close()
				n, err := f.WriteString(a.Content)
				return fmt.Sprintf("Wrote %d bytes to %s.", n, p), err
			},
		},
		&tools.Tool{
			Name: "file_list", Category: "files", Risk: tools.RiskRead,
			Description: "List a directory (optionally recursive with a glob like *.md).",
			Params: tools.Obj("path", tools.Str("path", "directory"), tools.Bool("recursive", "descend into subdirectories"),
				tools.Str("glob", "filename glob filter"), tools.Int("limit", "max entries (default 200)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path      string
					Recursive bool
					Glob      string
					Limit     int
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Path == "" {
					a.Path = "."
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canReadTurn(ctx, env, "file_list", p); err != nil {
					return "", err
				}
				if a.Limit <= 0 {
					a.Limit = 200
				}
				var out []string
				deny := d.denyRoots(ctx)
				walk := func(path string, de fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					if path == p {
						return nil
					}
					if underRoots(path, deny) {
						if de.IsDir() {
							return fs.SkipDir
						}
						return nil
					}
					if de.IsDir() && strings.HasPrefix(de.Name(), ".") {
						return fs.SkipDir
					}
					if !a.Recursive && de.IsDir() {
						rel, _ := filepath.Rel(p, path)
						out = append(out, rel+"/")
						return fs.SkipDir
					}
					if a.Glob != "" {
						if ok, _ := filepath.Match(a.Glob, de.Name()); !ok {
							return nil
						}
					}
					if !de.IsDir() {
						rel, _ := filepath.Rel(p, path)
						info, _ := de.Info()
						sz := int64(0)
						if info != nil {
							sz = info.Size()
						}
						out = append(out, fmt.Sprintf("%s (%d B)", rel, sz))
					}
					if len(out) >= a.Limit {
						return errors.New("limit")
					}
					return nil
				}
				_ = filepath.WalkDir(p, walk)
				sort.Strings(out)
				if len(out) == 0 {
					return "(empty)", nil
				}
				return strings.Join(out, "\n"), nil
			},
		},
		&tools.Tool{
			Name: "file_search", Category: "files", Risk: tools.RiskRead,
			Description: "Grep-like search: find lines matching a substring (case-insensitive) in text files under a directory.",
			Params: tools.Obj("query", tools.Str("query", "substring"), tools.Str("path", "directory (default workspace)"),
				tools.Str("glob", "filename glob, e.g. *.md"), tools.Int("limit", "max matches (default 40)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Query, Path, Glob string
					Limit             int
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Path == "" {
					a.Path = "."
				}
				p, err := d.resolve(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if err := d.canReadTurn(ctx, env, "file_search", p); err != nil {
					return "", err
				}
				if a.Limit <= 0 {
					a.Limit = 40
				}
				q := strings.ToLower(a.Query)
				var out []string
				deny := d.denyRoots(ctx)
				_ = filepath.WalkDir(p, func(path string, de fs.DirEntry, err error) error {
					if err != nil || len(out) >= a.Limit {
						return fs.SkipAll
					}
					if underRoots(path, deny) {
						if de.IsDir() {
							return fs.SkipDir
						}
						return nil
					}
					if de.Type()&fs.ModeSymlink != 0 { // never follow links out of the searched tree
						return nil
					}
					if de.IsDir() {
						if strings.HasPrefix(de.Name(), ".") && path != p {
							return fs.SkipDir
						}
						return nil
					}
					if a.Glob != "" {
						if ok, _ := filepath.Match(a.Glob, de.Name()); !ok {
							return nil
						}
					}
					if info, e := de.Info(); e != nil || info.Size() > 2<<20 {
						return nil
					}
					b, e := os.ReadFile(path)
					if e != nil || !utf8.Valid(b) {
						return nil
					}
					for i, line := range strings.Split(string(b), "\n") {
						if strings.Contains(strings.ToLower(line), q) {
							rel, _ := filepath.Rel(p, path)
							out = append(out, fmt.Sprintf("%s:%d: %s", rel, i+1, strings.TrimSpace(line)))
							if len(out) >= a.Limit {
								break
							}
						}
					}
					return nil
				})
				if len(out) == 0 {
					return "No matches.", nil
				}
				return strings.Join(out, "\n"), nil
			},
		},
	)
}
