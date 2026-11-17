package synology

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// WebDAV is an optional second way to read the filesystem, used by fs_tree
// only. FileStation has no recursive listing, so walking a tree over it costs
// one HTTP request per folder — the expensive part of fs_tree is latency, not
// bytes. WebDAV's PROPFIND with Depth: infinity returns an entire subtree in a
// single request, which is the difference between one round trip and a few
// thousand sequential ones.
//
// It runs on its own port (DSM's WebDAV Server package defaults to 5005 for
// HTTP, 5006 for HTTPS), so it needs its own base URL rather than sharing
// the API one. Every other tool stays on FileStation: WebDAV offers nothing
// for task management, and fewer moving parts is worth more there than a
// marginal speedup.

// errDepthInfinityRefused means the server rejected an infinite-depth
// PROPFIND. Refusing it is a legitimate, common server policy (it is expensive
// to serve), so this is a routing decision rather than a failure: the caller
// falls back to the FileStation walk.
var errDepthInfinityRefused = errors.New("webdav: server refused Depth: infinity")

// davMultistatus is the 207 response body. The fields are matched on local
// name, so any namespace prefix the server picks (D:, d:, lp1:) works.
type davMultistatus struct {
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href     string        `xml:"href"`
	Propstat []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

type davProp struct {
	ResourceType struct {
		Collection *struct{} `xml:"collection"`
	} `xml:"resourcetype"`
	ContentLength int64 `xml:"getcontentlength"`
}

const propfindBody = `<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getcontentlength/></D:prop></D:propfind>`

// davEntry is one member of a PROPFIND result, as a path relative to the
// requested root.
type davEntry struct {
	rel   []string // path segments below the root
	isDir bool
	size  int64
}

// propfind fetches root and everything under it in one request. depth is the
// DAV Depth header value ("1" or "infinity"). The WebDAV base URL and the
// Basic-auth credentials come from the current settings, since those can
// change without rebuilding the API session.
func (c *dsmClient) propfind(ctx context.Context, webdavURL, root, depth string) ([]davEntry, error) {
	base := strings.TrimRight(webdavURL, "/")
	target := base + "/" + strings.TrimLeft(pathEscape(root), "/")

	req, err := http.NewRequestWithContext(ctx, "PROPFIND", target, strings.NewReader(propfindBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", depth)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	req.SetBasicAuth(c.cfg.Account, c.cfg.Password)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, sanitizeErr(err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusMultiStatus, http.StatusOK:
	case http.StatusForbidden, http.StatusBadRequest, http.StatusNotImplemented:
		// The usual answers to an infinite-depth PROPFIND a server won't
		// serve. Depth "1" reaching here is a real error, not a policy one.
		if depth == "infinity" {
			return nil, errDepthInfinityRefused
		}
		return nil, fmt.Errorf("webdav: %s on %s", resp.Status, root)
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("webdav: authentication failed — the WebDAV service may require a "+
			"separate login, or the account may lack access to %s", root)
	case http.StatusNotFound:
		return nil, fmt.Errorf("webdav: %s not found (paths are relative to the WebDAV root, which "+
			"may differ from FileStation's)", root)
	default:
		return nil, fmt.Errorf("webdav: unexpected %s on %s", resp.Status, root)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, err
	}
	var ms davMultistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("webdav: parse response: %w", err)
	}

	rootRel := strings.Trim(root, "/")
	out := make([]davEntry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		href, err := url.PathUnescape(r.Href)
		if err != nil {
			continue
		}
		// Hrefs may be absolute URLs or absolute paths; either way the part
		// that matters is the path below the requested root.
		if u, uerr := url.Parse(href); uerr == nil && u.Path != "" {
			href = u.Path
		}
		trimmed := strings.Trim(href, "/")
		if trimmed == rootRel {
			continue // the root itself
		}
		rel := strings.TrimPrefix(trimmed, rootRel+"/")
		if rel == trimmed {
			continue // outside the requested root — ignore rather than misplace it
		}

		prop, ok := okProp(r)
		if !ok {
			continue
		}
		out = append(out, davEntry{
			rel:   strings.Split(rel, "/"),
			isDir: prop.ResourceType.Collection != nil,
			size:  prop.ContentLength,
		})
	}
	return out, nil
}

// okProp returns the propstat block that carries the properties, skipping the
// 404 block servers include for properties they don't have.
func okProp(r davResponse) (davProp, bool) {
	for _, ps := range r.Propstat {
		if strings.Contains(ps.Status, " 200 ") {
			return ps.Prop, true
		}
	}
	if len(r.Propstat) == 1 {
		return r.Propstat[0].Prop, true
	}
	return davProp{}, false
}

// pathEscape percent-encodes each path segment, leaving the separators intact.
func pathEscape(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// walkTreeWebDAV builds the same tree walkTree produces, from a single
// PROPFIND. maxDepth prunes client-side: one infinite-depth request is still
// cheaper than one request per level, and the server does the walking either
// way.
func (c *dsmClient) walkTreeWebDAV(ctx context.Context, webdavURL, path string, maxDepth int) (*treeNode, int, error) {
	entries, err := c.propfind(ctx, webdavURL, path, "infinity")
	if err != nil {
		return nil, 0, err
	}

	root := &treeNode{name: path, isDir: true, expanded: true}
	dirs := 1
	// Shallowest first, so a directory node always exists before its children
	// are attached and no entry has to synthesise its own parents.
	sort.SliceStable(entries, func(i, j int) bool { return len(entries[i].rel) < len(entries[j].rel) })

	index := map[string]*treeNode{"": root}
	for _, e := range entries {
		if maxDepth > 0 && len(e.rel) > maxDepth {
			continue
		}
		parentKey := strings.Join(e.rel[:len(e.rel)-1], "/")
		parent, ok := index[parentKey]
		if !ok {
			// Parent was pruned by maxDepth, or the server returned a member
			// whose parent it never described. Either way there's nowhere to
			// hang this entry; dropping it beats inventing a folder.
			continue
		}
		node := &treeNode{name: e.rel[len(e.rel)-1], isDir: e.isDir, size: e.size}
		if e.isDir {
			node.expanded = maxDepth == 0 || len(e.rel) < maxDepth
			index[strings.Join(e.rel, "/")] = node
			dirs++
		}
		parent.children = append(parent.children, node)
	}

	sortTree(root)
	rollUp(root)
	return root, dirs, nil
}

// sortTree puts each folder's children in the same order the FileStation walk
// produces — folders first, then by name — so both backends render identically.
func sortTree(n *treeNode) {
	sort.SliceStable(n.children, func(i, j int) bool {
		if n.children[i].isDir != n.children[j].isDir {
			return n.children[i].isDir
		}
		return strings.ToLower(n.children[i].name) < strings.ToLower(n.children[j].name)
	})
	for _, c := range n.children {
		sortTree(c)
	}
}

// rollUp computes each directory's totals from its subtree. The FileStation
// walk accumulates these as it descends; PROPFIND hands back a flat list, so
// they're derived here instead.
func rollUp(n *treeNode) {
	if !n.isDir {
		return
	}
	var size int64
	files, dirs := 0, 0
	for _, c := range n.children {
		rollUp(c)
		if c.isDir {
			dirs += 1 + c.dirs
			files += c.files
			size += c.size
		} else {
			files++
			size += c.size
		}
	}
	n.size, n.files, n.dirs = size, files, dirs
}
