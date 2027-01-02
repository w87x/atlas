package synology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// Bound NAS traversal independently of output: a directory symlink reported
// as an ordinary directory must not lead to an endless walk. Hitting a bound
// is explicitly reported; there is no tool-level pagination.
const (
	treeMaxWalkEntries = 100000
	treeMaxWalkDirs    = 5000
	fsListPageSize     = 1000
	// treeWorkers bounds how many folders the FileStation fallback lists at
	// once. The walk costs one request per folder; sequential DFS pays the
	// NAS's round-trip latency for each of them, so a wide tree spends most
	// of its time waiting. Six concurrent listings cut that without enough
	// concurrent load for the NAS to notice.
	treeWorkers = 6
)

// fsFileEntry is one member of a FileStation listing response.
type fsFileEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsDir      bool   `json:"isdir"`
	Additional struct {
		Size int64 `json:"size"`
		Time struct {
			Mtime int64 `json:"mtime"`
		} `json:"time"`
	} `json:"additional"`
}

// treeNode is one entry in the walked tree. For a directory produced by the
// WebDAV backend, size/files/dirs are the totals rolled up from everything
// beneath it; the FileStation backend fills only the fields the rendered
// lines need.
type treeNode struct {
	name     string
	isDir    bool
	size     int64
	files    int
	dirs     int
	children []*treeNode
	expanded bool   // this directory was listed (an empty one has no children either)
	err      string // listing this directory failed; children are unknown
}

// treeFormat controls directory filtering.
type treeFormat struct {
	dirsOnly bool
}

// treeLine carries a path and an optional diagnostic, rendered separately.
type treeLine struct {
	text    string
	warning string
}

// treeListing holds one completed walk and any traversal-limit diagnostics.
type treeListing struct {
	header     string
	lines      []treeLine
	source     string // which backend produced it, for the footer
	hitEntries bool
	hitDirs    bool
	entries    int
	dirsSeen   int
}

// walkTree performs the walk and flattens it into path lines, preferring
// WebDAV when it's configured for these settings. The FileStation walk is the
// fallback rather than the other way round because it is the one that always
// works: WebDAV may be switched off, unreachable on its own port, or unwilling
// to serve an infinite-depth request, and none of those should turn into a
// failed tool call when a slower path is available.
func (c *dsmClient) walkTree(ctx context.Context, webdavURL, path string, depth int, opt treeFormat) (*treeListing, error) {
	if webdavURL != "" && !c.sim { // the sim lane has no WebDAV server: the FileStation lister answers
		root, dirs, err := c.walkTreeWebDAV(ctx, webdavURL, path, depth)
		switch {
		case err == nil:
			return newTreeListing(root, path, "WebDAV", opt, &treeWalker{dirsSeen: dirs}), nil
		case errors.Is(err, errDepthInfinityRefused):
			slog.Debug("synology: WebDAV refused Depth: infinity, walking over FileStation", "path", path)
		default:
			// A configured-but-broken WebDAV shouldn't take fs_tree down with
			// it; log loudly enough to be fixable and take the slow path.
			slog.Warn("synology: WebDAV walk failed, falling back to FileStation", "path", path, "err", err)
		}
	}

	w := &treeWalker{c: c, maxEntries: treeMaxWalkEntries, maxDepth: depth, sem: make(chan struct{}, treeWorkers)}
	root, err := w.walk(ctx, path)
	if err != nil {
		return nil, err
	}
	return newTreeListing(root, path, "FileStation", opt, w), nil
}

func newTreeListing(root *treeNode, path, source string, opt treeFormat, w *treeWalker) *treeListing {
	w.mu.Lock()
	snap := &treeListing{
		header:     strings.TrimRight(path, "/") + "/",
		lines:      flattenTree(root.children, path, opt, nil),
		source:     source,
		hitEntries: w.hitEntries,
		hitDirs:    w.hitDirs,
		entries:    w.entries,
		dirsSeen:   w.dirsSeen,
	}
	w.mu.Unlock()
	return snap
}

// treeWalker walks the FileStation listing API with a bounded pool of
// concurrent listers. Each goroutine owns the node it expands and its
// children slice, so no locking is needed around the tree itself; only the
// walk-wide counters and limit flags share a mutex.
type treeWalker struct {
	c          *dsmClient
	maxEntries int
	maxDepth   int // 0 = unlimited
	sem        chan struct{}

	mu         sync.Mutex
	entries    int
	dirsSeen   int
	hitEntries bool
	hitDirs    bool
}

// visitDir accounts one folder about to be listed, honoring the walk cap:
// beyond treeMaxWalkDirs the node stays unexpanded rather than the walk
// running away.
func (w *treeWalker) visitDir() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dirsSeen++
	if w.dirsSeen > treeMaxWalkDirs {
		w.hitDirs = true
		return false
	}
	return true
}

// entrySlot accounts one listed entry, honoring the output cap.
func (w *treeWalker) entrySlot() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries >= w.maxEntries {
		w.hitEntries = true
		return false
	}
	w.entries++
	return true
}

// stopped reports whether a walk limit has been hit and traversal must wind
// down.
func (w *treeWalker) stopped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hitEntries || w.hitDirs
}

// walk lists the root and its whole subtree in parallel. Only a failure to
// list the root is an error: a subfolder that can't be read (permissions, or
// one deleted mid-walk) is recorded on its own node so the rest of the tree
// still comes back.
func (w *treeWalker) walk(ctx context.Context, path string) (*treeNode, error) {
	root := &treeNode{name: path, isDir: true, expanded: true}
	if !w.visitDir() {
		root.expanded = false // over the cap before even the root
		return root, nil
	}
	entries, err := w.c.listFolder(ctx, path)
	if err != nil {
		return nil, err
	}
	sortEntries(entries)

	var wg sync.WaitGroup
	for _, e := range entries {
		if !w.entrySlot() || w.stopped() {
			break
		}
		w.expandEntry(ctx, root, &wg, e, 1)
	}
	wg.Wait()
	return root, nil
}

// expandEntry attaches one listed entry to its parent, descending into
// directories that are within the depth limit and don't trip the walk caps.
func (w *treeWalker) expandEntry(ctx context.Context, parent *treeNode, wg *sync.WaitGroup, e fsFileEntry, depth int) {
	if !e.IsDir {
		parent.children = append(parent.children, &treeNode{name: e.Name, size: e.Additional.Size})
		return
	}
	child := &treeNode{name: e.Name, isDir: true}
	parent.children = append(parent.children, child)
	if w.maxDepth > 0 && depth >= w.maxDepth {
		// At the depth limit: record the folder, don't descend. Its
		// contents are unknown, so they contribute nothing to the totals.
		return
	}
	if w.stopped() {
		return
	}
	select {
	case w.sem <- struct{}{}:
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-w.sem }()
			w.expand(ctx, child, e.Path, depth+1)
		}()
	default:
		// Worker pool busy: descend inline on this goroutine instead.
		w.expand(ctx, child, e.Path, depth+1)
	}
}

// expand lists a directory (recording failures on its node) and attaches its
// entries. It returns only when the whole subtree below node is complete,
// whether parts of it ran on spawned workers.
func (w *treeWalker) expand(ctx context.Context, node *treeNode, path string, depth int) {
	if !w.visitDir() {
		return
	}
	entries, err := w.c.listFolder(ctx, path)
	if err != nil {
		node.err = err.Error()
		node.expanded = false
		return
	}
	node.expanded = true
	sortEntries(entries)

	var wg sync.WaitGroup
	defer wg.Wait()
	for _, e := range entries {
		if !w.entrySlot() || w.stopped() {
			break
		}
		w.expandEntry(ctx, node, &wg, e, depth)
	}
}

// listFolder returns every entry in a folder, paging through DSM's response.
// FileStation caps how much one List call returns, so a single request would
// quietly stop at the first page on a folder with thousands of files.
func (c *dsmClient) listFolder(ctx context.Context, path string) ([]fsFileEntry, error) {
	fsPath := c.apiPath("SYNO.FileStation.List", "FileStation/file_share.cgi")
	fsVer := c.apiVersion("SYNO.FileStation.List", 2)

	var out []fsFileEntry
	for offset := 0; ; {
		p := url.Values{
			"api":         {"SYNO.FileStation.List"},
			"version":     {fmt.Sprint(fsVer)},
			"method":      {"list"},
			"folder_path": {path},
			"additional":  {`["size"]`},
			"offset":      {fmt.Sprint(offset)},
			"limit":       {fmt.Sprint(fsListPageSize)},
		}
		body, err := c.call(ctx, fsPath, p)
		if err != nil {
			return nil, err
		}
		var result struct {
			Data struct {
				Files []fsFileEntry `json:"files"`
				Total int           `json:"total"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, err
		}

		out = append(out, result.Data.Files...)
		// An empty page terminates the loop regardless of what total claims,
		// so a total DSM reports inconsistently can't spin here forever.
		if len(result.Data.Files) == 0 || len(out) >= result.Data.Total {
			return out, nil
		}
		offset = len(out)
	}
}

// listShares lists the top-level shared folders.
func (c *dsmClient) listShares(ctx context.Context) ([]fsFileEntry, error) {
	p := url.Values{
		"api":        {"SYNO.FileStation.List"},
		"version":    {fmt.Sprint(c.apiVersion("SYNO.FileStation.List", 2))},
		"method":     {"list_share"},
		"additional": {`["size","time"]`},
	}
	body, err := c.call(ctx, c.apiPath("SYNO.FileStation.List", "FileStation/file_share.cgi"), p)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data struct {
			Shares []fsFileEntry `json:"shares"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	return result.Data.Shares, nil
}

// listFolderFull lists a folder's contents with size and mtime extras, for
// fs_list (the tree walk only needs sizes and uses listFolder).
func (c *dsmClient) listFolderFull(ctx context.Context, path string) ([]fsFileEntry, error) {
	p := url.Values{
		"api":         {"SYNO.FileStation.List"},
		"version":     {fmt.Sprint(c.apiVersion("SYNO.FileStation.List", 2))},
		"method":      {"list"},
		"folder_path": {path},
		"additional":  {`["size","time"]`},
	}
	body, err := c.call(ctx, c.apiPath("SYNO.FileStation.List", "FileStation/file_share.cgi"), p)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data struct {
			Files []fsFileEntry `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	return result.Data.Files, nil
}

// sortEntries orders a folder's contents folders-first, then by name, so the
// rendered tree reads like a file manager's view rather than DSM's order.
func sortEntries(entries []fsFileEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

// flattenTree emits full paths depth-first, keeping diagnostics separate.
func flattenTree(nodes []*treeNode, parent string, opt treeFormat, out []treeLine) []treeLine {
	for _, n := range nodes {
		if opt.dirsOnly && !n.isDir {
			continue
		}
		p := parent + "/" + n.name
		warning := ""
		if n.err != "" {
			warning = fmt.Sprintf("Unreadable %s: %s", p, n.err)
		}
		text := p
		if n.isDir {
			text += "/"
		}
		out = append(out, treeLine{text: text, warning: warning})
		out = flattenTree(n.children, p, opt, out)
	}
	return out
}

// renderTree emits the whole listing, followed by any incomplete-walk notices.
func renderTree(snap *treeListing) string {
	var sb strings.Builder
	sb.WriteString(snap.header + "\n")
	for _, line := range snap.lines {
		sb.WriteString(line.text + "\n")
	}

	for _, line := range snap.lines {
		if line.warning != "" {
			sb.WriteString("\n" + line.warning + "\n")
		}
	}

	// Traversal limits mean the listing is incomplete, not that more pages exist.
	switch {
	case snap.hitEntries:
		fmt.Fprintf(&sb, "\nThe walk stopped at %d entries, so this tree is incomplete "+
			"— walk a subfolder, or pass depth to bound it.%s\n",
			snap.entries, webdavHint(snap))
	case snap.hitDirs:
		fmt.Fprintf(&sb, "\nThe walk stopped after visiting %d folders, so this tree is incomplete "+
			"— walk a subfolder, or pass depth to bound it.%s\n",
			snap.dirsSeen, webdavHint(snap))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// webdavHint points at the configuration that removes these limits outright,
// but only when the walk that hit them was the one WebDAV would replace.
func webdavHint(snap *treeListing) string {
	if snap.source != "FileStation" {
		return ""
	}
	return " (the webdav_url setting, if set, would fetch this whole tree in one request instead)"
}
