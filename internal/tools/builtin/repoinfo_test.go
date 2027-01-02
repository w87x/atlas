package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// captureDeps builds a registry whose RememberRepo records what the tools file.
func captureDeps(t *testing.T) (*tools.Registry, string, *[]string) {
	t.Helper()
	d := testutil.DB(t)
	deps := Deps{DB: d.Pool, Settings: settings.New(d.Pool), DataDir: t.TempDir()}
	var got []string
	deps.RememberRepo = func(ctx context.Context, agent string, taskID int64, repo string, facts []string, tainted bool) (int, int, error) {
		got = append(got, repo+"|"+strings.Join(facts, " ; "))
		return len(facts), 0, nil
	}
	reg := tools.NewRegistry(d.Pool)
	Register(reg, deps)
	return reg, deps.DataDir, &got
}

// repoFixture is a small Go repository: enough for the scan to find commands and for the map to
// have something to map.
func repoFixture(t *testing.T, dataDir string) string {
	t.Helper()
	repo := filepath.Join(dataDir, "work", "proj")
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("go.mod", "module proj\n\ngo 1.22\n")
	write("main.go", "package main\n\nfunc main() {\n\tserve()\n}\n")
	write("pkg/serve.go", "package pkg\n\nfunc Serve() {\n\tprintln(\"serving\")\n}\n")
	return repo
}

// repo_scan files its facts in the project bank itself — the engine no longer waits for the model
// to remember the memory_store step.
func TestRepoScanFilesFacts(t *testing.T) {
	reg, dataDir, got := captureDeps(t)
	repo := repoFixture(t, dataDir)
	out, err := run(t, reg, "repo_scan", map[string]any{"path": repo})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "go build ./...") {
		t.Fatalf("the scan missed the build command: %q", out)
	}
	if len(*got) != 1 || !strings.HasPrefix((*got)[0], "proj|") {
		t.Fatalf("the facts were not filed under the repository name: %v", *got)
	}
	if !strings.Contains((*got)[0], "go build ./...") {
		t.Fatalf("the filed facts are not the scan's: %q", (*got)[0])
	}
	if !strings.Contains(out, "Filed") || !strings.Contains(out, "project:proj") {
		t.Fatalf("no filing note: %q", out)
	}
}

// No memory wired: the old instruction comes back.
func TestRepoScanFallsBackToTheInstruction(t *testing.T) {
	d := testutil.DB(t)
	deps := Deps{DB: d.Pool, Settings: settings.New(d.Pool), DataDir: t.TempDir()}
	reg := tools.NewRegistry(d.Pool)
	Register(reg, deps)
	repo := repoFixture(t, deps.DataDir)
	out, err := run(t, reg, "repo_scan", map[string]any{"path": repo})
	if err != nil || !strings.Contains(out, "Store the useful ones with memory_store") {
		t.Fatalf("the fallback note is missing: %q %v", out, err)
	}
}

// workspace_open files the repository's facts too — it is the entry point of coding work, and the
// facts it shows are the ones the next task should start with (filed under the repository's name,
// not the worktree copy's).
func TestWorkspaceOpenFilesFacts(t *testing.T) {
	reg, dataDir, got := captureDeps(t)
	repo := repoFixture(t, dataDir)
	mustGit(t, repo, "init", "-q")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	out, err := run(t, reg, "workspace_open", map[string]any{"repo": repo, "name": "wt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "go build ./...") {
		t.Fatalf("workspace_open did not show the project: %q", out)
	}
	if len(*got) != 1 || !strings.HasPrefix((*got)[0], "proj|") {
		t.Fatalf("the facts were filed under the worktree, not the repository: %v", *got)
	}
	if !strings.Contains(out, "project:proj") {
		t.Fatalf("no filing note: %q", out)
	}
}

// The map is memoized: a repeat call is served from the memo, a new commit or an uncommitted
// change produces a fresh map, and the memo ages out.
func TestRepoMapMemo(t *testing.T) {
	reg, dataDir, _ := captureDeps(t)
	repo := repoFixture(t, dataDir)
	mustGit(t, repo, "init", "-q")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")

	out1, err := run(t, reg, "repo_map", map[string]any{"path": repo})
	if err != nil || !strings.Contains(out1, "serve.go") {
		t.Fatalf("map: %q %v", out1, err)
	}
	// the memo round-trips under the map's own key (the tool caches under the canonical path —
	// EvalSymlinks resolves /var to /private/var on macOS), and an expired entry is not served
	key := repoMapKey(context.Background(), canonical(repo), 4, true, 9000)
	if text, ok := cachedRepoMap(key); !ok || text != out1 {
		t.Fatal("the map was not memoized under its key")
	}
	repoMapCache.mu.Lock()
	e := repoMapCache.entries[key]
	e.at = time.Now().Add(-2 * repoMapTTL)
	repoMapCache.entries[key] = e
	repoMapCache.mu.Unlock()
	if _, ok := cachedRepoMap(key); ok {
		t.Fatal("an expired entry was served")
	}

	// a new commit moves HEAD: the map must be fresh and show the new file
	if err := os.WriteFile(filepath.Join(repo, "extra.go"), []byte("package main\n\nfunc Extra() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "extra.go")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "more")
	out2, err := run(t, reg, "repo_map", map[string]any{"path": repo})
	if err != nil || !strings.Contains(out2, "Extra") {
		t.Fatalf("the new commit did not produce a fresh map: %q %v", out2, err)
	}

	// an uncommitted file moves the working tree: fresh again
	if err := os.WriteFile(filepath.Join(repo, "dirty.go"), []byte("package main\n\nfunc Dirty() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out3, err := run(t, reg, "repo_map", map[string]any{"path": repo})
	if err != nil || !strings.Contains(out3, "Dirty") {
		t.Fatalf("the dirty working tree did not produce a fresh map: %q %v", out3, err)
	}
	// the identical call is served from the memo
	out4, err := run(t, reg, "repo_map", map[string]any{"path": repo})
	if err != nil || out4 != out3 {
		t.Fatalf("the repeat call differs: %q", out4)
	}
}
