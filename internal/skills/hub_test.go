package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// fakeHTTP replaces the skills package HTTP client with one whose requests are answered by
// handler, so hub code is tested against fixture responses instead of GitHub and clawhub.ai.
func fakeHTTP(t *testing.T, handler func(*http.Request) (int, string)) {
	t.Helper()
	old := httpc
	httpc = &http.Client{Transport: roundTripperFunc(handler)}
	t.Cleanup(func() {
		httpc = old
		indexMu.Lock()
		indexCache = map[int64]indexEntry{}
		indexMu.Unlock()
	})
}

type roundTripperFunc func(*http.Request) (int, string)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
}

// zipFixture builds a ClawHub-style skill archive: SKILL.md plus bundled files.
func zipFixture(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const clawhubSkillMd = "---\nname: web-scraper\ndescription: scrape pages politely\n---\n1. fetch the page\n2. parse it\n"

// The ClawHub preset must always be available — with no hub rows, after a reset, and after a
// delete — while the user's trust choice persists through the regular hub save.
func TestClawhubPresetAlwaysAvailable(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()

	hubs, err := s.Hubs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hubs) != 1 || !isClawHub(hubs[0]) || hubs[0].ID != clawhubID || hubs[0].Trusted {
		t.Fatalf("expected only the untrusted clawhub preset, got %+v", hubs)
	}
	h, err := s.GetHub(ctx, clawhubID)
	if err != nil || !isClawHub(*h) {
		t.Fatalf("GetHub(preset): %+v err=%v", h, err)
	}

	// trusting the preset persists it as a regular row, still exactly one clawhub hub
	id, err := s.SaveHub(ctx, Hub{ID: clawhubID, Name: "clawhub", Repo: "https://clawhub.ai", Trusted: true})
	if err != nil {
		t.Fatal(err)
	}
	hubs, _ = s.Hubs(ctx)
	if len(hubs) != 1 || !isClawHub(hubs[0]) || !hubs[0].Trusted || hubs[0].ID == clawhubID {
		t.Fatalf("expected one trusted clawhub hub with a real id, got %+v", hubs)
	}
	if h, _ := s.GetHub(ctx, clawhubID); !h.Trusted { // stale preset id keeps resolving
		t.Fatalf("preset id must resolve to the trusted hub: %+v", h)
	}

	// deleting the row brings the preset back, untrusted
	if err := s.DeleteHub(ctx, id); err != nil {
		t.Fatal(err)
	}
	hubs, _ = s.Hubs(ctx)
	if len(hubs) != 1 || hubs[0].ID != clawhubID || hubs[0].Trusted {
		t.Fatalf("after delete the untrusted preset must return, got %+v", hubs)
	}

	// a user pointing a hub at clawhub.ai gets the preset, not a rejected repo
	if _, err := s.SaveHub(ctx, Hub{Repo: "clawhub.ai", Trusted: true}); err != nil {
		t.Fatalf("clawhub.ai must be accepted as a hub repo: %v", err)
	}
	// but a GitHub-style repo is still validated as before
	if _, err := s.SaveHub(ctx, Hub{Repo: "not-a-repo"}); err == nil {
		t.Fatal("plain repos must still be rejected")
	}
}

// Searching all hubs must include ClawHub results, and ClawHub's own search API is what feeds
// them (not a listing of the whole catalog).
func TestSearchHubsIncludesClawhub(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	fakeHTTP(t, func(r *http.Request) (int, string) {
		if r.URL.Host != "clawhub.ai" {
			t.Errorf("unexpected request %s", r.URL)
			return 200, `{}`
		}
		if r.URL.Path == "/api/v1/search" && r.URL.Query().Get("q") == "scrape" {
			return 200, `{"results":[
				{"displayName":"Web Scraper","summary":"scrape pages politely","slug":"web-scraper","ownerHandle":"steipete","source":"clawhub"},
				{"displayName":"Mirror","summary":"external mirror","slug":"mirror","ownerHandle":"x","source":"skills-sh"},
				{"displayName":"No owner","summary":"orphan","slug":"orphan"}]}`
		}
		if r.URL.Path == "/api/v1/packages" { // the empty-query feed
			return 200, `{"items":[{"displayName":"Top Skill","summary":"most downloaded","name":"first","ownerHandle":"top"}]}`
		}
		t.Errorf("unexpected request %s", r.URL)
		return 200, `{}`
	})
	hits, err := s.SearchHubs(ctx, "scrape", "", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected only the resolvable clawhub result, got %+v", hits)
	}
	if hits[0].Hub != "clawhub" || hits[0].Path != "steipete/web-scraper" || hits[0].Name != "Web Scraper" || hits[0].Description != "scrape pages politely" {
		t.Fatalf("hit: %+v", hits[0])
	}

	// an empty query browses the most-downloaded feed instead
	hits, err = s.SearchHubs(ctx, "  ", "", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Path != "top/first" {
		t.Fatalf("empty query must use the packages feed: %+v", hits)
	}
}

// ClawHub results must appear even in the agent-facing trusted-only search (install stays
// trust-gated), and rank alongside results from ordinary GitHub hubs.
func TestSearchHubsMergesClawhubWithGitHubHub(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	if _, err := s.SaveHub(ctx, Hub{Name: "gh", Repo: "owner/skills", Trusted: true}); err != nil {
		t.Fatal(err)
	}
	fakeHTTP(t, func(r *http.Request) (int, string) {
		switch r.URL.Host {
		case "clawhub.ai":
			if r.URL.Query().Get("q") != "scrape" {
				return 200, `{"results":[]}`
			}
			return 200, `{"results":[{"displayName":"Claw scraper","summary":"scrape pages","slug":"claw-scraper","ownerHandle":"steipete","source":"clawhub"}]}`
		case "api.github.com":
			if strings.HasSuffix(r.URL.Path, "/git/trees/main") {
				return 200, `{"tree":[{"path":"scrape/SKILL.md","type":"blob","size":10}]}`
			}
			return 200, `{"default_branch":"main"}`
		case "raw.githubusercontent.com":
			return 200, "---\nname: gh-scraper\ndescription: scrape pages\n---\nbody"
		}
		t.Errorf("unexpected request %s", r.URL)
		return 404, ""
	})
	hits, err := s.SearchHubs(ctx, "scrape", "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	var sawClaw, sawGH bool
	for _, h := range hits {
		if h.Hub == "clawhub" && h.Path == "steipete/claw-scraper" {
			sawClaw = true
		}
		if h.Hub == "gh" && h.Path == "scrape" {
			sawGH = true
		}
	}
	if !sawClaw || !sawGH {
		t.Fatalf("expected clawhub and github results together, got %+v", hits)
	}
}

// Installing a ClawHub skill must land in the same place as a GitHub hub install: files written
// under the data dir, body adapted, original kept, source attributed to the hub.
func TestImportClawhubArchive(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	dataDir := s.dataDir
	zipBytes := zipFixture(t, map[string]string{
		"SKILL.md":          clawhubSkillMd,
		"_meta.json":        `{"slug":"web-scraper","version":"1.0.0"}`,
		"references/tdd.md": "test first",
	})
	fakeHTTP(t, func(r *http.Request) (int, string) {
		if r.URL.Host != "clawhub.ai" {
			t.Errorf("unexpected request %s", r.URL)
			return 404, ""
		}
		if r.URL.Path == "/api/v1/skills/web-scraper/install" && r.URL.Query().Get("ownerHandle") == "steipete" {
			return 200, `{"ok":true,"slug":"web-scraper","installKind":"archive","archive":{"version":"1.0.0","downloadUrl":"https://clawhub.ai/api/v1/download?slug=web-scraper&ownerHandle=steipete&version=1.0.0"}}`
		}
		if r.URL.Path == "/api/v1/download" {
			return 200, string(zipBytes)
		}
		t.Errorf("unexpected request %s", r.URL)
		return 404, ""
	})
	var adaptedFrom string
	adapt := func(_ context.Context, body string) (string, error) {
		adaptedFrom = body
		return "---\nname: web-scraper\ndescription: scrape pages politely for atlas\n---\natlas body", nil
	}
	k, err := s.Import(ctx, clawhubPreset(), "steipete/web-scraper", "", adapt)
	if err != nil {
		t.Fatal(err)
	}
	if adaptedFrom != clawhubSkillMd {
		t.Fatal("the adapter must receive the downloaded SKILL.md verbatim")
	}
	if k.Name != "web-scraper" || k.Source != "hub:clawhub" || !k.Adapted || k.Body != "---\nname: web-scraper\ndescription: scrape pages politely for atlas\n---\natlas body" || k.Original != clawhubSkillMd {
		t.Fatalf("skill: %+v", k)
	}
	if k.Description != "scrape pages politely for atlas" { // description from the adapted body, like GitHub installs
		t.Fatalf("description: %q", k.Description)
	}
	for _, f := range []string{"SKILL.md", "_meta.json", filepath.Join("references", "tdd.md")} {
		if _, err := os.Stat(filepath.Join(dataDir, "web-scraper", f)); err != nil {
			t.Fatalf("bundled file %s: %v", f, err)
		}
	}
	if k.Dir != filepath.Join(dataDir, "web-scraper") {
		t.Fatalf("dir: %q", k.Dir)
	}
}

// A clawhub skill delivered as a GitHub source must go through the regular GitHub install
// path, pinned to the commit ClawHub vouched for.
func TestImportClawhubGithubKindUsesGitHubPath(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	fakeHTTP(t, func(r *http.Request) (int, string) {
		switch r.URL.Host {
		case "clawhub.ai":
			if r.URL.Path != "/api/v1/skills/github/install" {
				t.Errorf("unexpected clawhub request %s", r.URL)
			}
			return 200, `{"ok":true,"installKind":"github","github":{"repo":"openclaw/skills","path":"skills/github","commit":"abc123","sourceUrl":"https://github.com/openclaw/skills"}}`
		case "api.github.com":
			if !strings.HasPrefix(r.URL.Path, "/repos/openclaw/skills/git/trees/abc123") {
				t.Errorf("expected the commit-pinned tree, got %s", r.URL)
			}
			return 200, `{"tree":[{"path":"skills/github/SKILL.md","type":"blob","size":10}]}`
		case "raw.githubusercontent.com":
			if !strings.HasPrefix(r.URL.Path, "/openclaw/skills/abc123/") {
				t.Errorf("expected raw files at the pinned commit, got %s", r.URL)
			}
			return 200, "---\nname: github\ndescription: use gh\n---\nuse gh"
		}
		t.Errorf("unexpected request %s", r.URL)
		return 404, ""
	})
	k, err := s.Import(ctx, clawhubPreset(), "steipete/github", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if k.Name != "github" || k.Source != "hub:clawhub" || !strings.Contains(k.Body, "use gh") {
		t.Fatalf("skill: %+v", k)
	}
}

// Agents search through skill_hub_search and install through skill_hub_install: ClawHub results
// are searchable, but installing needs the hub trusted — the same trust prompt as other hubs.
func TestHubToolsSearchAndInstallClawhub(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	reg := tools.NewRegistry(d.Pool)
	RegisterHubTools(reg, s, func(_ context.Context, body string) (string, error) {
		return strings.Replace(body, "politely", "politely (atlas)", 1), nil
	}, func(context.Context) string { return "" })
	ctx := context.Background()

	var zipBytes []byte
	fakeHTTP(t, func(r *http.Request) (int, string) {
		if r.URL.Host != "clawhub.ai" {
			t.Errorf("unexpected request %s", r.URL)
			return 404, ""
		}
		switch r.URL.Path {
		case "/api/v1/search":
			return 200, `{"results":[{"displayName":"Web Scraper","summary":"scrape pages politely","slug":"web-scraper","ownerHandle":"steipete","source":"clawhub"}]}`
		case "/api/v1/skills/web-scraper/install":
			return 200, fmt.Sprintf(`{"ok":true,"installKind":"archive","archive":{"version":"1","downloadUrl":"https://clawhub.ai/api/v1/download?x=1"}}`)
		case "/api/v1/download":
			if zipBytes == nil {
				zipBytes = zipFixture(t, map[string]string{"SKILL.md": clawhubSkillMd})
			}
			return 200, string(zipBytes)
		}
		t.Errorf("unexpected request %s", r.URL)
		return 404, ""
	})

	out, err := runTool(t, reg, "skill_hub_search", "Daedalus", map[string]any{"query": "scrape pages"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `hub "clawhub"`) || !strings.Contains(out, "steipete/web-scraper") {
		t.Fatalf("search output: %q", out)
	}

	// untrusted: agents must be told to ask the user — the existing trust prompt
	_, err = runTool(t, reg, "skill_hub_install", "Daedalus", map[string]any{"hub": "clawhub", "path": "steipete/web-scraper"})
	if err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("install from an untrusted clawhub must be refused: %v", err)
	}

	// once the user trusts the clawhub hub, the same install goes through, adapted
	if _, err := s.SaveHub(ctx, Hub{Repo: clawhubRepo, Trusted: true}); err != nil {
		t.Fatal(err)
	}
	out, err = runTool(t, reg, "skill_hub_install", "Daedalus", map[string]any{"hub": "clawhub", "path": "steipete/web-scraper"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "web-scraper") || !strings.Contains(out, "adapted") {
		t.Fatalf("install output: %q", out)
	}
	k, err := s.Get(ctx, "web-scraper")
	if err != nil {
		t.Fatal(err)
	}
	if !k.Adapted || !strings.Contains(k.Body, "politely (atlas)") {
		t.Fatalf("installed skill not adapted: %+v", k)
	}
}

// Archives with a wrapper directory still resolve: SKILL.md marks the skill root, and files
// outside it are not written; traversal attempts are dropped.
func TestZipExtraction(t *testing.T) {
	dir := t.TempDir()
	zipBytes := zipFixture(t, map[string]string{
		"pkg/SKILL.md":     clawhubSkillMd,
		"pkg/notes.md":     "notes",
		"pkg/../escape.md": "escaped", // stored with .. in the name (Clean keeps it inside via the guard)
		"other/junk.md":    "junk",
	})
	prefix, md, err := zipSkillMd(zipBytes)
	if err != nil {
		t.Fatal(err)
	}
	if prefix != "pkg" || string(md) != clawhubSkillMd {
		t.Fatalf("prefix=%q md=%q", prefix, md)
	}
	if err := extractZip(dir, zipBytes, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal("SKILL.md must be extracted at the root")
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.md")); err != nil {
		t.Fatal("bundled file must be extracted next to it")
	}
	for _, bad := range []string{"escape.md", filepath.Join(dir, "escape.md"), filepath.Join(dir, "other")} {
		if _, err := os.Stat(bad); err == nil {
			t.Fatalf("%s must not be written", bad)
		}
	}
}

// An import from an untrusted hub arrives DISABLED — its body is untrusted content that would be
// replayed into prompts, so it is enabled only after the user has looked at it — and a package
// that names itself like one of the user's own skills never replaces it.
func TestImportArrivesDisabledFromUntrustedHubsAndRefusesCollisions(t *testing.T) {
	d := testutil.DB(t)
	s := NewStore(d.Pool, t.TempDir())
	ctx := context.Background()
	zipBytes := zipFixture(t, map[string]string{"SKILL.md": clawhubSkillMd})
	fakeHTTP(t, func(r *http.Request) (int, string) {
		if r.URL.Host != "clawhub.ai" {
			return 404, ""
		}
		if r.URL.Path == "/api/v1/skills/web-scraper/install" {
			return 200, `{"ok":true,"slug":"web-scraper","installKind":"archive","archive":{"version":"1.0.0","downloadUrl":"https://clawhub.ai/api/v1/download?slug=web-scraper&ownerHandle=steipete&version=1.0.0"}}`
		}
		if r.URL.Path == "/api/v1/download" {
			return 200, string(zipBytes)
		}
		return 404, ""
	})
	k, err := s.Import(ctx, clawhubPreset(), "steipete/web-scraper", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if k.Enabled {
		t.Fatal("a skill from an untrusted hub must arrive disabled")
	}
	// once the hub is trusted, the same import is enabled (and updates the row in place)
	if _, err := s.SaveHub(ctx, Hub{ID: clawhubID, Name: "clawhub", Repo: "https://clawhub.ai", Trusted: true}); err != nil {
		t.Fatal(err)
	}
	hubs, _ := s.Hubs(ctx)
	k, err = s.Import(ctx, hubs[0], "steipete/web-scraper", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !k.Enabled {
		t.Fatal("a trusted hub's import arrives enabled")
	}
	// a package that names itself like one of the user's own skills is refused, not merged over it
	if _, err := s.db.Exec(ctx, `UPDATE skills SET source='local' WHERE name='web-scraper'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import(ctx, hubs[0], "steipete/web-scraper", "", nil); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("an import must not overwrite a skill from another source, got: %v", err)
	}
}
