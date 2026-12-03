package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"atlas/internal/textmatch"
	"atlas/internal/textutil"
)

// Hub is a remote skill repository (a GitHub repo containing SKILL.md files), or the
// built-in ClawHub preset backed by clawhub.ai's API.
type Hub struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Repo    string `json:"repo"` // "owner/repo", a github.com URL, or "clawhub.ai" for the preset
	Path    string `json:"path"` // subdirectory to scan
	Ref     string `json:"ref"`  // branch/tag; empty → default
	Enabled bool   `json:"enabled"`
	Trusted bool   `json:"trusted"` // agents may search and install from this hub on their own
}

type Remote struct {
	Name        string `json:"name"`
	Path        string `json:"path"` // directory containing SKILL.md, or "owner/skill" on clawhub
	Description string `json:"description"`
}

// ClawHub (clawhub.ai) is OpenClaw's skill marketplace. It is not a GitHub repo but a searchable
// JSON API, so it is wired in as a preset hub that is always available: its results are merged
// into every hub search, and installs run through the same Import path (adapt + trust prompts)
// as GitHub-backed hubs.
const (
	clawhubRepo = "clawhub.ai" // Repo marker identifying the ClawHub hub
	clawhubID   = int64(-1)    // hub ID used until the user persists the preset
)

var clawhubBase = "https://clawhub.ai"

func clawhubPreset() Hub {
	return Hub{ID: clawhubID, Name: "clawhub", Repo: clawhubRepo, Enabled: true}
}

// isClawHub reports whether h is the ClawHub preset (or the row persisting its trust flag).
func isClawHub(h Hub) bool { return h.Repo == clawhubRepo }

// isClawhubRepo recognizes the ways a user may point a hub at ClawHub.
func isClawhubRepo(r string) bool {
	r = strings.TrimSuffix(strings.TrimSpace(strings.ToLower(r)), "/")
	r = strings.TrimPrefix(strings.TrimPrefix(r, "https://"), "http://")
	return r == clawhubRepo
}

func (s *Store) Hubs(ctx context.Context) ([]Hub, error) {
	rows, err := s.db.Query(ctx, `SELECT id,name,repo,path,ref,enabled,trusted FROM skill_hubs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hub
	preset := clawhubPreset()
	for rows.Next() {
		var h Hub
		if err := rows.Scan(&h.ID, &h.Name, &h.Repo, &h.Path, &h.Ref, &h.Enabled, &h.Trusted); err != nil {
			return nil, err
		}
		if isClawHub(h) {
			// a persisted clawhub row only carries the user's trust choice for the preset
			preset.ID, preset.Trusted = h.ID, h.Trusted
			continue
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out = append(out, preset) // the ClawHub preset survives resets and deletes
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) GetHub(ctx context.Context, id int64) (*Hub, error) {
	if id == clawhubID {
		hubs, err := s.Hubs(ctx)
		if err != nil {
			return nil, err
		}
		for _, h := range hubs {
			if isClawHub(h) {
				c := h
				return &c, nil
			}
		}
	}
	var h Hub
	err := s.db.QueryRow(ctx, `SELECT id,name,repo,path,ref,enabled,trusted FROM skill_hubs WHERE id=$1`, id).Scan(&h.ID, &h.Name, &h.Repo, &h.Path, &h.Ref, &h.Enabled, &h.Trusted)
	return &h, err
}

func (s *Store) SaveHub(ctx context.Context, h Hub) (int64, error) {
	if isClawhubRepo(h.Repo) {
		// saving the ClawHub preset persists only the user's trust choice; the hub itself is
		// built in and always available
		var id int64
		err := s.db.QueryRow(ctx, `INSERT INTO skill_hubs(name,repo,path,ref,enabled,trusted) VALUES('clawhub',$1,'','',true,$2)
			ON CONFLICT (name) DO UPDATE SET trusted=EXCLUDED.trusted, enabled=true WHERE skill_hubs.repo=$1
			RETURNING id`, clawhubRepo, h.Trusted).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, errors.New(`hub name "clawhub" is already used by another hub`)
		}
		return id, err
	}
	h.Repo = normalizeRepo(h.Repo)
	if h.Repo == "" || !strings.Contains(h.Repo, "/") {
		return 0, errors.New(`repo must look like "owner/repo"`)
	}
	if h.Name == "" {
		h.Name = h.Repo
	}
	if h.ID == 0 {
		var id int64
		err := s.db.QueryRow(ctx, `INSERT INTO skill_hubs(name,repo,path,ref,enabled,trusted) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, h.Name, h.Repo, strings.Trim(h.Path, "/"), h.Ref, true, h.Trusted).Scan(&id)
		return id, err
	}
	_, err := s.db.Exec(ctx, `UPDATE skill_hubs SET name=$2,repo=$3,path=$4,ref=$5,enabled=$6,trusted=$7 WHERE id=$1`, h.ID, h.Name, h.Repo, strings.Trim(h.Path, "/"), h.Ref, h.Enabled, h.Trusted)
	return h.ID, err
}

func (s *Store) DeleteHub(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM skill_hubs WHERE id=$1`, id)
	return err
}

func normalizeRepo(r string) string {
	r = strings.TrimSpace(r)
	if u, err := url.Parse(r); err == nil && u.Host != "" {
		r = strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		parts := strings.Split(r, "/")
		if len(parts) > 2 {
			r = strings.Join(parts[:2], "/")
		}
	}
	return strings.Trim(r, "/")
}

var httpc = &http.Client{Timeout: 30 * time.Second}

func ghGet(ctx context.Context, u, token string, out any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "atlas-skills")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 403 || resp.StatusCode == 429 {
		return errors.New("GitHub rate limit reached — add a GitHub token in Settings → Skills")
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("GitHub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func ghRaw(ctx context.Context, repo, ref, p string) ([]byte, error) {
	u := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", repo, ref, escapePath(p))
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "atlas-skills")
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, p)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

func (h Hub) tree(ctx context.Context, token string) (ref string, entries []treeEntry, err error) {
	ref = h.Ref
	if ref == "" {
		var repo struct {
			Default string `json:"default_branch"`
		}
		if err := ghGet(ctx, "https://api.github.com/repos/"+h.Repo, token, &repo); err != nil {
			return "", nil, err
		}
		ref = repo.Default
	}
	var t struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if err := ghGet(ctx, "https://api.github.com/repos/"+h.Repo+"/git/trees/"+url.PathEscape(ref)+"?recursive=1", token, &t); err != nil {
		return "", nil, err
	}
	return ref, t.Tree, nil
}

// browseRemote lists the skills available in a hub, fetching each one's description.
func (s *Store) browseRemote(ctx context.Context, h Hub, token string) ([]Remote, error) {
	ref, entries, err := h.tree(ctx, token)
	if err != nil {
		return nil, err
	}
	prefix := strings.Trim(h.Path, "/")
	var dirs []string
	for _, e := range entries {
		if e.Type == "blob" && path.Base(e.Path) == "SKILL.md" && (prefix == "" || strings.HasPrefix(e.Path, prefix+"/")) {
			dirs = append(dirs, path.Dir(e.Path))
		}
	}
	sort.Strings(dirs)
	if len(dirs) > 300 {
		dirs = dirs[:300]
	}
	out := make([]Remote, len(dirs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, d := range dirs {
		out[i] = Remote{Name: path.Base(d), Path: d}
		wg.Add(1)
		go func(i int, d string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if b, err := ghRaw(ctx, h.Repo, ref, path.Join(d, "SKILL.md")); err == nil {
				_, fm := ParseFrontmatter(string(b))
				if fm["name"] != "" {
					out[i].Name = fm["name"]
				}
				out[i].Description = textutil.Brief(fm["description"], 200)
			}
		}(i, d)
	}
	wg.Wait()
	return out, nil
}

// Import downloads a skill directory (SKILL.md plus bundled files) into the data dir and registers it.
// When adapt is set the body is rewritten for atlas through the adapter. GitHub hubs fetch from the
// repo tree; the ClawHub preset resolves through clawhub.ai but installs the very same way.
func (s *Store) Import(ctx context.Context, h Hub, remotePath, token string, adapt func(context.Context, string) (string, error)) (*Skill, error) {
	if isClawHub(h) {
		return s.importClawhub(ctx, h, remotePath, adapt)
	}
	ref, entries, err := h.tree(ctx, token)
	if err != nil {
		return nil, err
	}
	remotePath = strings.Trim(remotePath, "/")
	var files []treeEntry
	for _, e := range entries {
		if e.Type == "blob" && strings.HasPrefix(e.Path, remotePath+"/") && e.Size < 1<<20 {
			files = append(files, e)
		}
	}
	if len(files) > 80 {
		files = files[:80]
	}
	skillMd, err := ghRaw(ctx, h.Repo, ref, path.Join(remotePath, "SKILL.md"))
	if err != nil {
		return nil, fmt.Errorf("no SKILL.md in %s: %w", remotePath, err)
	}
	return s.installImported(ctx, h.Name, path.Base(remotePath), h.Trusted, skillMd, adapt, func(dir string) error {
		for _, f := range files {
			rel := strings.TrimPrefix(f.Path, remotePath+"/")
			dst := filepath.Join(dir, filepath.Clean("/"+rel))
			if !strings.HasPrefix(dst, dir) {
				continue
			}
			b, err := ghRaw(ctx, h.Repo, ref, f.Path)
			if err != nil {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(dst), 0o755)
			_ = os.WriteFile(dst, b, 0o644)
		}
		return nil
	})
}

// installImported registers a fetched skill directory under the data dir: SKILL.md becomes the
// body, writeFiles materializes the bundled files next to it, and adapt rewrites it for atlas.
// Both hub kinds end here, so ClawHub skills get the identical install treatment as GitHub ones.
// A package from an untrusted hub arrives DISABLED — its body is untrusted content that would be
// replayed into prompts, so it is enabled only after the user has looked at it — and a package
// that names itself like an existing skill never replaces it: the hub does not get to decide what
// the user's own skills say.
func (s *Store) installImported(ctx context.Context, hubName, fallbackName string, trusted bool, skillMd []byte, adapt func(context.Context, string) (string, error), writeFiles func(dir string) error) (*Skill, error) {
	_, fm := ParseFrontmatter(string(skillMd))
	name := SafeName(textutil.FirstNonEmpty(fm["name"], fallbackName))
	if cur, err := s.Get(ctx, name); err == nil && cur.Source != "hub:"+hubName {
		return nil, fmt.Errorf("a skill named %q already exists (from %s): the import would overwrite it. Remove or rename it first", name, cur.Source)
	}
	dir := filepath.Join(s.dataDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := writeFiles(dir); err != nil {
		return nil, err
	}
	sk := Skill{Name: name, Description: fm["description"], Body: string(skillMd), Source: "hub:" + hubName, Enabled: trusted, Dir: dir}
	if adapt != nil {
		adapted, err := adapt(ctx, string(skillMd))
		if err != nil {
			return nil, fmt.Errorf("adaptation failed: %w", err)
		}
		sk.Original, sk.Body, sk.Adapted = string(skillMd), adapted, true
		if _, fm2 := ParseFrontmatter(adapted); fm2["description"] != "" {
			sk.Description = fm2["description"]
		}
	}
	id, err := s.Save(ctx, sk)
	if err != nil {
		return nil, err
	}
	if !trusted { // Save turns new skills on by default (skill_write's contract); an untrusted hub's import does not
		if _, err := s.db.Exec(ctx, `UPDATE skills SET enabled=false WHERE id=$1`, id); err != nil {
			return nil, err
		}
	} else if _, err := s.db.Exec(ctx, `UPDATE skills SET enabled=true WHERE id=$1`, id); err != nil {
		return nil, err // the update path would otherwise keep the row's previous state
	}
	return s.GetID(ctx, id)
}

// importClawhub installs a skill from ClawHub. The "owner/skill" path is resolved through the
// registry, which answers with either a downloadable archive or a commit-pinned GitHub source:
// archives are extracted like a GitHub hub's files, GitHub sources go through the regular
// GitHub install so both get the identical treatment.
func (s *Store) importClawhub(ctx context.Context, h Hub, ref string, adapt func(context.Context, string) (string, error)) (*Skill, error) {
	owner, slug, ok := strings.Cut(strings.Trim(ref, "/"), "/")
	if !ok || owner == "" || slug == "" {
		return nil, errors.New(`clawhub path must look like "owner/skill"`)
	}
	res, err := clawhubResolve(ctx, owner, slug)
	if err != nil {
		return nil, err
	}
	if res.InstallKind == "github" {
		return s.Import(ctx, Hub{Name: h.Name, Repo: res.Github.Repo, Ref: res.Github.Commit, Enabled: true, Trusted: h.Trusted}, res.Github.Path, "", adapt)
	}
	if res.InstallKind != "archive" {
		return nil, fmt.Errorf("clawhub: %s cannot be installed (%s)", ref, res.InstallKind)
	}
	zipBytes, err := clawhubDownload(ctx, res.Archive.DownloadURL)
	if err != nil {
		return nil, err
	}
	prefix, skillMd, err := zipSkillMd(zipBytes)
	if err != nil {
		return nil, fmt.Errorf("clawhub %s: %w", ref, err)
	}
	return s.installImported(ctx, h.Name, slug, h.Trusted, skillMd, adapt, func(dir string) error {
		return extractZip(dir, zipBytes, prefix)
	})
}

type indexEntry struct {
	at    time.Time
	items []Remote
}

var (
	indexMu    sync.Mutex
	indexCache = map[int64]indexEntry{}
)

// Browse returns a hub's skills, cached for 30 minutes (GitHub is rate-limited and descriptions
// need one request per skill).
func (s *Store) Browse(ctx context.Context, h Hub, token string) ([]Remote, error) {
	indexMu.Lock()
	e, ok := indexCache[h.ID]
	indexMu.Unlock()
	if ok && time.Since(e.at) < 30*time.Minute {
		return e.items, nil
	}
	var items []Remote
	var err error
	if isClawHub(h) {
		items, err = clawhubCatalog(ctx, "", 100) // the most downloaded skills
	} else {
		items, err = s.browseRemote(ctx, h, token)
	}
	if err != nil {
		return nil, err
	}
	indexMu.Lock()
	indexCache[h.ID] = indexEntry{time.Now(), items}
	indexMu.Unlock()
	return items, nil
}

// Hit is a skill found by SearchHubs.
type Hit struct {
	HubID   int64  `json:"hub_id"`
	Hub     string `json:"hub"`
	Trusted bool   `json:"trusted"`
	Remote
}

// SearchHubs ranks the skills of every enabled hub (only trusted ones when trustedOnly) against
// query. The ClawHub preset is always searched: its catalog lives behind its own search API, so
// it is queried directly rather than listed — installing from it still requires trust like any
// other hub.
func (s *Store) SearchHubs(ctx context.Context, query, token string, trustedOnly bool, limit int) ([]Hit, error) {
	hubs, err := s.Hubs(ctx)
	if err != nil {
		return nil, err
	}
	var all []Hit
	var docs []string
	var errs []string
	var claw *Hub
	for _, h := range hubs {
		if isClawHub(h) {
			c := h
			claw = &c
			continue // handled below through ClawHub's own search API
		}
		if !h.Enabled || (trustedOnly && !h.Trusted) {
			continue
		}
		items, err := s.Browse(ctx, h, token)
		if err != nil {
			errs = append(errs, h.Name+": "+err.Error())
			continue
		}
		for _, it := range items {
			all = append(all, Hit{HubID: h.ID, Hub: h.Name, Trusted: h.Trusted, Remote: it})
			docs = append(docs, strings.ReplaceAll(it.Name, "-", " ")+" "+it.Description)
		}
	}
	if claw != nil {
		n := limit
		if n < 50 {
			n = 50
		}
		items, err := clawhubCatalog(ctx, query, n)
		if err != nil {
			errs = append(errs, claw.Name+": "+err.Error())
		}
		for _, it := range items {
			all = append(all, Hit{HubID: claw.ID, Hub: claw.Name, Trusted: claw.Trusted, Remote: it})
			docs = append(docs, strings.ReplaceAll(it.Name, "-", " ")+" "+it.Description)
		}
	}
	if len(all) == 0 && len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	if strings.TrimSpace(query) == "" {
		if limit > 0 && len(all) > limit {
			all = all[:limit]
		}
		return all, nil
	}
	var out []Hit
	for _, h := range textmatch.Rank(query, docs, limit) {
		out = append(out, all[h.Index])
	}
	return out, nil
}

// --- ClawHub (clawhub.ai) client ---

// clawhubRow is one row of ClawHub's search results (slug + ownerHandle identify the skill)
// or of its package catalog (name is the slug there).
type clawhubRow struct {
	DisplayName string `json:"displayName"`
	Summary     string `json:"summary"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	OwnerHandle string `json:"ownerHandle"`
	Source      string `json:"source"`
}

// clawhubCatalog searches ClawHub's skill catalog, or lists the most downloaded skills when
// the query is empty. Paths are "ownerHandle/slug", the reference ClawHub installs by.
func clawhubCatalog(ctx context.Context, query string, limit int) ([]Remote, error) {
	u := clawhubBase + "/api/v1/"
	if q := strings.TrimSpace(query); q != "" {
		u += "search?q=" + url.QueryEscape(q)
	} else {
		u += "packages?family=skill&sort=downloads"
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	u += "&limit=" + strconv.Itoa(limit)
	var resp struct {
		Results []clawhubRow `json:"results"`
		Items   []clawhubRow `json:"items"`
	}
	if err := clawhubGet(ctx, u, &resp); err != nil {
		return nil, err
	}
	rows := resp.Results
	if len(rows) == 0 {
		rows = resp.Items
	}
	out := make([]Remote, 0, len(rows))
	for _, r := range rows {
		slug := r.Slug
		if slug == "" {
			slug = r.Name
		}
		// rows mirroring external catalogs have no ClawHub registry entry to install from
		if r.OwnerHandle == "" || slug == "" || (r.Source != "" && r.Source != "clawhub") {
			continue
		}
		out = append(out, Remote{
			Name:        textutil.Brief(textutil.FirstNonEmpty(r.DisplayName, slug), 120),
			Path:        r.OwnerHandle + "/" + slug,
			Description: textutil.Brief(r.Summary, 200),
		})
	}
	return out, nil
}

type clawhubResolution struct {
	OK          bool   `json:"ok"`
	InstallKind string `json:"installKind"`
	Archive     struct {
		Version     string `json:"version"`
		DownloadURL string `json:"downloadUrl"`
	} `json:"archive"`
	Github struct {
		Repo   string `json:"repo"`
		Path   string `json:"path"`
		Commit string `json:"commit"`
	} `json:"github"`
}

// clawhubResolve asks ClawHub how a skill is delivered: an archive to download or a
// commit-pinned GitHub source.
func clawhubResolve(ctx context.Context, owner, slug string) (*clawhubResolution, error) {
	u := fmt.Sprintf("%s/api/v1/skills/%s/install?ownerHandle=%s", clawhubBase, url.PathEscape(slug), url.QueryEscape(owner))
	var res clawhubResolution
	if err := clawhubGet(ctx, u, &res); err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, fmt.Errorf("clawhub: %s/%s is not installable", owner, slug)
	}
	return &res, nil
}

func clawhubGet(ctx context.Context, u string, out any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "atlas-skills")
	resp, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("ClawHub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// clawhubDownload fetches a skill archive (a zip of SKILL.md plus bundled files).
func clawhubDownload(ctx context.Context, u string) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "atlas-skills")
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("ClawHub HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

// zipSkillMd finds the skill root inside a downloaded archive (marked by SKILL.md — ClawHub
// packs skills whose files may sit under a wrapper directory) and returns the SKILL.md body
// together with the root prefix.
func zipSkillMd(b []byte) (prefix string, md []byte, err error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return "", nil, err
	}
	best := -1
	for i, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if strings.EqualFold(path.Base(f.Name), "skill.md") && (best == -1 || len(f.Name) < len(zr.File[best].Name)) {
			best = i
		}
	}
	if best == -1 {
		return "", nil, errors.New("no SKILL.md in archive")
	}
	prefix = path.Dir(zr.File[best].Name)
	rc, err := zr.File[best].Open()
	if err != nil {
		return "", nil, err
	}
	defer rc.Close()
	md, err = io.ReadAll(io.LimitReader(rc, 2<<20))
	return prefix, md, err
}

// extractZip writes an archive's skill files into dir, relative to the skill root prefix, with
// the same caps and guards as the GitHub hub install (80 files, 1MB each, no traversal).
func extractZip(dir string, b []byte, prefix string) error {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	n := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := f.Name
		if prefix != "" && prefix != "." {
			if !strings.HasPrefix(name, prefix+"/") {
				continue
			}
			name = strings.TrimPrefix(name, prefix+"/")
		}
		if name == "" || strings.Contains(name, "..") || n >= 80 || f.UncompressedSize64 > 1<<20 {
			continue
		}
		dst := filepath.Join(dir, filepath.Clean("/"+name))
		if !strings.HasPrefix(dst, dir) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		rc.Close()
		if err != nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, body, 0o644); err != nil {
			return err
		}
		n++
	}
	return nil
}
