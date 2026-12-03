package synology

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"atlas/internal/tools"
)

// fallbackDestination is used by ds_add when no destination is given and
// Download Station's own configured default can't be resolved via the API.
// SYNO.DownloadStation.Info.getconfig's default_destination reports null
// for any DSM user account that has never logged into the web UI — DSM only
// initializes a user's default download folder on first web login, so a
// pure-API service account can genuinely have no default configured at all.
// Logging that account into the DSM web UI once is the real fix; this
// constant is just a safety net for whenever that hasn't happened.
const fallbackDestination = "downloads"

// pathNote is appended to every tool description that takes filesystem paths.
const pathNote = " Paths use /share/folder across tools; share/folder and /volume1/share/folder are also accepted."

// drive resolves a connected client for one tool call.
func (s *Service) drive(ctx context.Context, fn func(ctx context.Context, c *dsmClient) (string, error)) (string, error) {
	c, err := s.client(ctx)
	if err != nil {
		return "", err
	}
	return fn(ctx, c)
}

// stagedURI resolves a staged handoff token (see internal/linkstore) and
// reports whether uri was one. Anything else is passed through untouched, so
// an ordinary magnet or URL still works exactly as before.
func (s *Service) stagedURI(uri string) (resolved, name string, staged bool, err error) {
	// A token carries no scheme — a URI always does — and never a slash.
	if s.Links == nil || !strings.HasPrefix(uri, "t:") || strings.Contains(uri, "://") || strings.Contains(uri, "/") {
		return uri, "", false, nil
	}
	v, name, ok := s.Links.Resolve(uri)
	if !ok {
		return "", "", false, fmt.Errorf("unknown or expired staged token %q", uri)
	}
	return v, name, true, nil
}

// RegisterTools installs the ds_* (Download Station) and fs_* (File Station)
// tools. Reads are RiskRead (fan-out safe); everything that changes the NAS
// or its download list is RiskWrite, with the trivially reversible pause/
// resume/clear actions armed by default.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "ds_add", Category: "synology", Risk: tools.RiskWrite,
			Description: "Add a download task to Download Station. Accepts a magnet link, an http(s) URL, or " +
				"a staged token (t:…) from a search tool — staging first avoids passing a long magnet " +
				"through another hop, which is where they get mangled. " +
				"If destination is omitted, falls back to \"" + fallbackDestination + "\" — Download Station's " +
				"own configured default isn't reliably readable via the API on all DSM versions, so pass " +
				"destination explicitly if you need a different folder." + pathNote,
			Params: tools.Obj("uri",
				tools.Str("uri", "Magnet link, http(s)/ftp URL, or a staged token (t:…) from a search tool."),
				tools.Str("destination", "Shared-folder destination path on the NAS, e.g. \"/downloads/movies\". Omit to use \""+fallbackDestination+"\"."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URI         string `json:"uri"`
					Destination string `json:"destination"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.URI) == "" {
					return "", fmt.Errorf("uri is required")
				}
				// Validate before touching the NAS: a rejected destination
				// must not even open a session.
				canonical := ""
				if strings.TrimSpace(a.Destination) != "" {
					if canonical, err = s.canonPath(ctx, a.Destination); err != nil {
						return "", err
					}
					if canonical == "/" {
						return "", fmt.Errorf("destination must include a shared folder")
					}
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return dsAdd(ctx, s, c, a.URI, canonical)
				})
			},
		},

		&tools.Tool{
			Name: "ds_list", Category: "synology", Risk: tools.RiskRead, Untrusted: true,
			Description: "List Download Station tasks, with a header of current download/upload speeds and " +
				"per-state task counts. Per task: id, title, status, total size (human-readable), progress %, " +
				"download/upload speed, destination.",
			Params: tools.Obj("",
				tools.Enum("filter", "Filter tasks by state (default: all). \"downloading\" also covers the transient "+
					"states around it (finishing, hash-checking, extracting, post-processing); "+
					"\"waiting\" is queued-but-not-started; \"finished\" is done and no longer "+
					"transferring, while \"seeding\" is done but still uploading.",
					"all", "downloading", "waiting", "paused", "finished", "seeding", "error"),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Filter string `json:"filter"`
				}](raw)
				if err != nil {
					return "", err
				}
				filter := a.Filter
				if filter == "" {
					filter = "all"
				}
				switch filter {
				case "all", "downloading", "waiting", "paused", "finished", "seeding", "error":
				default:
					return "", fmt.Errorf("filter must be one of all/downloading/waiting/paused/finished/seeding/error")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return dsList(ctx, c, filter, s.cfg(ctx).Volume)
				})
			},
		},

		&tools.Tool{
			Name: "ds_pause", Category: "synology", Risk: tools.RiskWrite, Auto: true,
			Description: "Pause one or more Download Station tasks.",
			Params:      tools.Obj("id", tools.Str("id", "Task ID or comma-separated list of task IDs to pause.")),
			Run:         taskActionTool(s, "pause"),
		},

		&tools.Tool{
			Name: "ds_resume", Category: "synology", Risk: tools.RiskWrite, Auto: true,
			Description: "Resume one or more paused Download Station tasks.",
			Params:      tools.Obj("id", tools.Str("id", "Task ID or comma-separated list of task IDs to resume.")),
			Run:         taskActionTool(s, "resume"),
		},

		&tools.Tool{
			Name: "ds_complete", Category: "synology", Risk: tools.RiskWrite,
			Description: "Force a task to complete now (e.g. stop an indefinitely-seeding torrent and move it " +
				"to the finished state) — the equivalent of DSM's \"Force Complete\" action. Unlike ds_delete, " +
				"the task record and downloaded files are both kept. Requires DSM 7's DownloadStation2 API.",
			Params: tools.Obj("id", tools.Str("id", "Task ID or comma-separated list of task IDs to complete.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				ids, err := decodeIDs(raw)
				if err != nil {
					return "", err
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return dsComplete(ctx, c, ids)
				})
			},
		},

		&tools.Tool{
			Name: "ds_delete", Category: "synology", Risk: tools.RiskWrite,
			Description: "Remove one or more tasks from the Download Station list. " +
				"Files already downloaded to the NAS are always kept — DSM's API cannot delete them along " +
				"with the task; use fs_delete for that. force_complete only affects tasks that haven't " +
				"finished: it decides what happens to the partial data, not to completed downloads.",
			Params: tools.Obj("id",
				tools.Str("id", "Task ID or comma-separated list of task IDs to remove."),
				tools.Bool("force_complete", "For unfinished tasks only: when true, the partially-downloaded data is moved to the "+
					"task's destination and kept; when false (default), it is discarded."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					ID            string `json:"id"`
					ForceComplete bool   `json:"force_complete"`
				}](raw)
				if err != nil {
					return "", err
				}
				ids := splitCommaList(a.ID)
				if len(ids) == 0 {
					return "", fmt.Errorf("id is required")
				}
				force := fmt.Sprint(a.ForceComplete)
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return dsDelete(ctx, c, ids, force)
				})
			},
		},

		&tools.Tool{
			Name: "ds_clear_completed", Category: "synology", Risk: tools.RiskWrite, Auto: true,
			Description: "Remove finished tasks' records from the Download Station list (the \"Clear Completed\" " +
				"button). Downloaded files are kept — this only clears list entries, and only for tasks that " +
				"are done: still-seeding torrents are left alone (force them finished with ds_complete first " +
				"if you want them cleared too). Reports which tasks it removed.",
			Params: tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return dsClearCompleted(ctx, c)
				})
			},
		},

		&tools.Tool{
			Name: "fs_list", Category: "synology", Risk: tools.RiskRead, Untrusted: true,
			Description: "List files/folders on the NAS. " +
				"Returns full /share/path paths; directories end in /, files do not. " +
				"When path is omitted, lists all shared folders. " +
				"When path is given (e.g. \"/downloads\"), lists its contents." + pathNote,
			Params: tools.Obj("", tools.Str("path", "Shared-folder path to list, e.g. \"/downloads/movies\". Omit to list top-level shared folders.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path string `json:"path"`
				}](raw)
				if err != nil {
					return "", err
				}
				canonical := ""
				if p := strings.TrimSpace(a.Path); p != "" {
					if canonical, err = s.canonPath(ctx, p); err != nil {
						return "", err
					}
					// File Station lists shares itself via list_share.
					canonical = strings.TrimSuffix(canonical, "/")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsList(ctx, c, s.cfg(ctx).Volume, canonical)
				})
			},
		},

		&tools.Tool{
			Name: "fs_tree", Category: "synology", Risk: tools.RiskRead, Untrusted: true, Timeout: 5 * time.Minute,
			Description: "List a folder and its descendants as one full /share/path per line, including the root, like find. " +
				"Directories (including the root) end in /; files do not. Returned paths can be reused in filesystem tools; folder paths can also be used as ds_add destinations. " +
				"No sizes, indentation or format option. Use fs_list for metadata. " +
				"Returns the whole walk in one response, without pagination or caching. Unreadable folders and walk limits are reported explicitly. Use dirs_only for folders or depth to limit recursion." + pathNote,
			Params: tools.Obj("path",
				tools.Str("path", "Absolute folder path to walk, e.g. \"/downloads/movies\"."),
				tools.Int("depth", "How many levels below path to descend (1 = path's immediate contents only). Omit or 0 for the full subtree."),
				tools.Bool("dirs_only", "List only folder paths (default false)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path     string `json:"path"`
					Depth    int    `json:"depth"`
					DirsOnly bool   `json:"dirs_only"`
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Depth < 0 {
					return "", fmt.Errorf("depth must be an integer between 0 and 2147483647")
				}
				if strings.TrimSpace(a.Path) == "" {
					return "", fmt.Errorf(`path is required, e.g. "/downloads/movies"`)
				}
				canonical, err := s.canonPath(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if canonical == "/" {
					return "", fmt.Errorf("path must include a shared folder, e.g. /downloads")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					// WebDAV is read from the live settings: it can be turned
					// on or off without rebuilding the API session.
					listing, err := c.walkTree(ctx, s.cfg(ctx).WebdavURL, strings.TrimRight(canonical, "/"), a.Depth, treeFormat{dirsOnly: a.DirsOnly})
					if err != nil {
						return "", err
					}
					return renderTree(listing), nil
				})
			},
		},

		&tools.Tool{
			Name: "fs_share", Category: "synology", Risk: tools.RiskWrite,
			Description: "Create a public share link for a file or folder on the NAS. Returns the share URL." + pathNote,
			Params: tools.Obj("path",
				tools.Str("path", "Absolute path on the NAS, e.g. \"/downloads/file.mkv\"."),
				tools.Int("expire_days", "Number of days until the link expires. Omit for no expiry."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path       string `json:"path"`
					ExpireDays int    `json:"expire_days"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Path) == "" {
					return "", fmt.Errorf("path is required")
				}
				canonical, err := s.canonPath(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if canonical == "/" {
					return "", fmt.Errorf("path must include a shared folder, e.g. /downloads")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsShare(ctx, c, canonical, a.ExpireDays)
				})
			},
		},

		&tools.Tool{
			Name: "fs_upload", Category: "synology", Risk: tools.RiskWrite,
			Description: "Upload a file's raw content to a folder on the NAS. " +
				"Typical use: drop a .torrent file into Download Station's watch folder so it gets picked up " +
				"automatically — this only writes the file; it does not itself start a download or require " +
				"Download Station's watch-folder feature to be enabled elsewhere for that to happen. " +
				"For adding a magnet link or a direct download URL as a Download Station task instead, use ds_add." + pathNote,
			Params: tools.Obj("filename,content_base64",
				tools.Str("filename", "Destination filename, e.g. \"movie.torrent\"."),
				tools.Str("content_base64", "Base64-encoded file content."),
				tools.Str("destination", "Shared-folder destination path, e.g. \"/downloads/incoming\" (default: \"/downloads/incoming\")."),
				tools.Bool("overwrite", "Overwrite the destination file if it already exists (default false)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Filename      string `json:"filename"`
					ContentBase64 string `json:"content_base64"`
					Destination   string `json:"destination"`
					Overwrite     bool   `json:"overwrite"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Filename) == "" {
					return "", fmt.Errorf("filename is required")
				}
				if a.ContentBase64 == "" {
					return "", fmt.Errorf("content_base64 is required")
				}
				content, err := base64.StdEncoding.DecodeString(a.ContentBase64)
				if err != nil {
					return "", fmt.Errorf("content_base64: invalid base64: %v", err)
				}
				destination := a.Destination
				if strings.TrimSpace(destination) == "" {
					destination = "/downloads/incoming"
				}
				canonical, err := s.canonPath(ctx, destination)
				if err != nil {
					return "", err
				}
				if canonical == "" || canonical == "/" {
					return "", fmt.Errorf("destination must include a shared folder")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsUpload(ctx, c, a.Filename, content, canonical, a.Overwrite)
				})
			},
		},

		&tools.Tool{
			Name: "fs_mkdir", Category: "synology", Risk: tools.RiskWrite,
			Description: "Create a folder on the NAS, creating any missing intermediate folders along the way " +
				"(like mkdir -p). No-op if the folder already exists." + pathNote,
			Params: tools.Obj("path", tools.Str("path", "Absolute path of the folder to create, e.g. \"/downloads/movies/Action\".")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path string `json:"path"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Path) == "" {
					return "", fmt.Errorf("path is required")
				}
				canonical, err := s.canonPath(ctx, a.Path)
				if err != nil {
					return "", err
				}
				canonical = strings.TrimRight(canonical, "/")
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsMkdir(ctx, c, canonical)
				})
			},
		},

		&tools.Tool{
			Name: "fs_copy", Category: "synology", Risk: tools.RiskWrite, Timeout: 2 * time.Minute,
			Description: "Copy one or more files/folders to a destination folder on the NAS. " +
				"Copying is asynchronous in DSM's own API: this waits up to 60s for it to finish and reports the " +
				"result directly: if it's still running after that (large files/folders), it returns a task_id — " +
				"check on it later with fs_task_status. Note: if some sources fail individually (e.g. a name " +
				"collision with overwrite=false), DSM may still report the overall task as finished — use fs_list " +
				"on the destination afterward to confirm for anything critical." + pathNote,
			Params: tools.Obj("paths,destination",
				tools.Str("paths", "Comma-separated list of absolute source paths, e.g. \"/downloads/a.mkv,/downloads/b.mkv\"."),
				tools.Str("destination", "Absolute destination folder path, e.g. \"/media/movies\"."),
				tools.Enum("overwrite", "What to do if a destination file with the same name already exists (default \"false\").",
					"true", "false", "skip"),
			),
			Run: copyMoveTool(s, false),
		},

		&tools.Tool{
			Name: "fs_move", Category: "synology", Risk: tools.RiskWrite, Timeout: 2 * time.Minute,
			Description: "Move one or more files/folders to a destination folder on the NAS (source is removed). " +
				"Same async/60s-wait behavior and same caveats as fs_copy — see its description." + pathNote,
			Params: tools.Obj("paths,destination",
				tools.Str("paths", "Comma-separated list of absolute source paths, e.g. \"/downloads/a.mkv,/downloads/b.mkv\"."),
				tools.Str("destination", "Absolute destination folder path, e.g. \"/media/movies\"."),
				tools.Enum("overwrite", "What to do if a destination file with the same name already exists (default \"false\").",
					"true", "false", "skip"),
			),
			Run: copyMoveTool(s, true),
		},

		&tools.Tool{
			Name: "fs_task_status", Category: "synology", Risk: tools.RiskRead, Untrusted: true,
			Description: "Check whether a background fs_copy/fs_move task (one that outran its 60s wait) has finished.",
			Params:      tools.Obj("task_id", tools.Str("task_id", "Task id returned by fs_copy or fs_move.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					TaskID string `json:"task_id"`
				}](raw)
				if err != nil {
					return "", err
				}
				if a.TaskID == "" {
					return "", fmt.Errorf("task_id is required")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					finished, err := pollCopyMoveStatus(ctx, c, a.TaskID, 0)
					if err != nil {
						return "", err
					}
					if finished {
						return "Task finished.", nil
					}
					return "Task still running.", nil
				})
			},
		},

		&tools.Tool{
			Name: "fs_rename", Category: "synology", Risk: tools.RiskWrite,
			Description: "Rename a file or folder in place (same parent folder, new basename only). To relocate to a different folder, use fs_move instead." + pathNote,
			Params: tools.Obj("path,new_name",
				tools.Str("path", "Absolute path of the file/folder to rename, e.g. \"/downloads/old.mkv\"."),
				tools.Str("new_name", "New basename (no slashes), e.g. \"new.mkv\"."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Path    string `json:"path"`
					NewName string `json:"new_name"`
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Path) == "" {
					return "", fmt.Errorf("path is required")
				}
				if a.NewName == "" {
					return "", fmt.Errorf("new_name is required")
				}
				if strings.Contains(a.NewName, "/") {
					return "", fmt.Errorf("new_name must be a bare filename, not a path — use fs_move to relocate to a different folder")
				}
				canonical, err := s.canonPath(ctx, a.Path)
				if err != nil {
					return "", err
				}
				if canonical == "/" {
					return "", fmt.Errorf("path must include a shared folder, e.g. /downloads")
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsRename(ctx, c, canonical, a.NewName)
				})
			},
		},

		&tools.Tool{
			Name: "fs_delete", Category: "synology", Risk: tools.RiskWrite,
			Description: "Permanently delete one or more files/folders from the NAS (recursively for folders). " +
				"This does not go through DSM's Recycle Bin — deleted items are not recoverable. Blocks until " +
				"complete, so avoid using it on very large folders (thousands of files) in one call." + pathNote,
			Params: tools.Obj("paths",
				tools.Str("paths", "Comma-separated list of absolute paths to delete, e.g. \"/downloads/old,/downloads/tmp.txt\"."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Paths string `json:"paths"`
				}](raw)
				if err != nil {
					return "", err
				}
				if len(splitCommaList(a.Paths)) == 0 {
					return "", fmt.Errorf("paths is required")
				}
				// Validate before touching the NAS: a rejected path must not
				// even open a session.
				canonical, err := s.canonPaths(ctx, a.Paths, "paths")
				if err != nil {
					return "", err
				}
				return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
					return fsDelete(ctx, c, canonical)
				})
			},
		},
	)
}

// canonPath canonicalizes a user-supplied filesystem path against the
// configured volume (see sharePath). Validation errors surface here, before
// anything reaches the NAS.
func (s *Service) canonPath(ctx context.Context, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	return sharePath(s.cfg(ctx).Volume, raw)
}

// canonPaths canonicalizes a list of user-supplied filesystem paths, refusing
// a bare volume root (nothing except fs_list can operate on "/" as a whole).
func (s *Service) canonPaths(ctx context.Context, raw string, key string) ([]string, error) {
	var out []string
	for _, p := range splitCommaList(raw) {
		canonical, err := s.canonPath(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if canonical == "/" {
			return nil, fmt.Errorf("%s must include a shared folder, e.g. /downloads", key)
		}
		out = append(out, canonical)
	}
	return out, nil
}

// ── tool implementations ────────────────────────────────────────────────────

// taskActionTool builds the shared pause/resume handler: both take an id
// list and run one action on the Task API (keeps the wire format and the
// result text identical).
func taskActionTool(s *Service, method string) func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
	return func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
		ids, err := decodeIDs(raw)
		if err != nil {
			return "", err
		}
		return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
			apiName, cgiPath, ver := c.dsAPI()
			p, alt := taskIDParams(apiName, ver, method, ids)
			if _, err := c.callDS(ctx, cgiPath, p, alt); err != nil {
				return "", err
			}
			return fmt.Sprintf("Task(s) %s: %sd.", strings.Join(ids, ", "), method), nil
		})
	}
}

func decodeIDs(raw json.RawMessage) ([]string, error) {
	a, err := tools.Decode[struct {
		ID string `json:"id"`
	}](raw)
	if err != nil {
		return nil, err
	}
	ids := splitCommaList(a.ID)
	if len(ids) == 0 {
		return nil, fmt.Errorf("id is required")
	}
	return ids, nil
}

// taskIDParams builds the parameters for an id-addressed task method
// (pause/resume/delete), in the encoding the chosen Task API expects: a JSON
// array for DS2, a comma-joined string for DS1. alt is the other dialect's
// form when the API is DS2, and nil for DS1 — DS1's task.cgi has only ever
// taken the plain form.
func taskIDParams(apiName string, ver int, method string, ids []string) (params, alt url.Values) {
	base := func(id string) url.Values {
		return url.Values{
			"api":     {apiName},
			"version": {fmt.Sprint(ver)},
			"method":  {method},
			"id":      {id},
		}
	}
	if isDS2(apiName) {
		return base(jsonParam(ids)), base(strings.Join(ids, ","))
	}
	return base(strings.Join(ids, ",")), nil
}

// dsAdd adds a download. A staged magnet is resolved in-process rather than
// being fetched over HTTP: a magnet is a URI, not a file, so there is nothing
// for Download Station to download from the link. canonicalDest is the
// user-supplied destination already canonicalized by the tool handler ("" if
// omitted); the API-resolved default is canonicalized here.
func dsAdd(ctx context.Context, s *Service, c *dsmClient, uri, canonicalDest string) (string, error) {
	resolved, staged, wasStaged, err := s.stagedURI(uri)
	if err != nil {
		return "", err
	}
	uri = resolved

	apiName, cgiPath, ver := c.dsAPI()

	destination := canonicalDest
	if isDS2(apiName) && destination == "" {
		// Unlike the legacy DS1 API, DS2's create doesn't reliably fall back
		// to Download Station's configured default when destination is
		// omitted — it fails with error 120 instead, a known regression
		// reported across several *arr-style integrations (Prowlarr,
		// Sonarr, SickChill). Resolve and send the actual default
		// explicitly rather than relying on server-side fallback.
		if def, derr := c.defaultDestination(ctx); derr == nil && def != "" {
			if canonical, cerr := sharePath(c.cfg.Volume, def); cerr == nil && canonical != "/" {
				destination = canonical
			}
		}
		if destination == "" {
			// Still empty means this DSM account has no default configured
			// at all — most likely a service account that's never logged
			// into the web UI (DSM only initializes that per-user setting
			// on first web login). Fall back to a generic shared-folder
			// name rather than leaving destination empty and hitting DS2's
			// error 120.
			destination = fallbackDestination
		}
	}
	// Download Station addresses destinations relative to the volume on the
	// wire ("downloads/movies", no leading slash).
	destination = strings.TrimPrefix(destination, "/")
	var p, alt url.Values
	if isDS2(apiName) {
		// DS2 parameters are JSON values: the uri list is an array, and both
		// type and destination are quoted strings (see jsonParam). alt is the
		// plain-text form for DSM builds that reject the quoted one.
		p = url.Values{
			"api":         {apiName},
			"version":     {fmt.Sprint(ver)},
			"method":      {"create"},
			"type":        {jsonParam("url")},
			"url":         {jsonParam([]string{uri})},
			"create_list": {"false"},
		}
		alt = url.Values{
			"api":         {apiName},
			"version":     {fmt.Sprint(ver)},
			"method":      {"create"},
			"type":        {"url"},
			"url":         {jsonParam([]string{uri})},
			"create_list": {"false"},
		}
		if destination != "" {
			p.Set("destination", jsonParam(destination))
			alt.Set("destination", destination)
		}
	} else {
		// DS1 uses "uri" (singular), all params plain text.
		p = url.Values{
			"api":     {apiName},
			"version": {fmt.Sprint(ver)},
			"method":  {"create"},
			"uri":     {uri},
		}
		if destination != "" {
			p.Set("destination", destination)
		}
	}

	body, err := c.callDS(ctx, cgiPath, p, alt)
	if err != nil {
		return "", err
	}

	// DS2 may return a task id list under either key.
	var result struct {
		Data struct {
			ListID []string `json:"list_id"`
			TaskID []string `json:"task_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &result)

	ids := result.Data.TaskID
	if len(ids) == 0 {
		ids = result.Data.ListID
	}
	suffix := ""
	if wasStaged && staged != "" {
		suffix = fmt.Sprintf(" (%s)", staged)
	}
	if len(ids) > 0 {
		return "Task added" + suffix + ". ID: " + strings.Join(ids, ", "), nil
	}
	return "Task added to Download Station" + suffix + ".", nil
}

// dsList renders the absorbed status header — current speeds and per-state
// counts over all tasks — followed by one block per (optionally filtered)
// task.
func dsList(ctx context.Context, c *dsmClient, filter, volume string) (string, error) {
	stat, err := c.fetchStatistic(ctx)
	if err != nil {
		return "", err
	}
	tasks, err := c.listTasks(ctx)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Download speed: %s/s\n", humanBytes(int64(stat.SpeedDownload)))
	fmt.Fprintf(&sb, "Upload speed:   %s/s\n", humanBytes(int64(stat.SpeedUpload)))
	fmt.Fprintf(&sb, "Tasks total:    %d\n", len(tasks))
	counts := map[string]int{}
	for _, t := range tasks {
		counts[taskBucket(t.Status)]++
	}
	// Every bucket, in a fixed order, so the per-state lines always add up
	// to the total — a task in an unusual state shows up under "Other"
	// instead of vanishing from the summary.
	for _, bucket := range []string{"downloading", "waiting", "paused", "finished", "seeding", "error", "other"} {
		if n := counts[bucket]; n > 0 {
			fmt.Fprintf(&sb, "  %-13s %d\n", strings.ToUpper(bucket[:1])+bucket[1:]+":", n)
		}
	}

	if filter != "all" {
		filtered := tasks[:0]
		for _, t := range tasks {
			if taskBucket(t.Status) == filter {
				filtered = append(filtered, t)
			}
		}
		tasks = filtered
	}
	if len(tasks) == 0 {
		if filter == "all" {
			sb.WriteString("\nNo tasks found.")
		} else {
			fmt.Fprintf(&sb, "\nNo tasks in the %s state.", filter)
		}
		return sb.String(), nil
	}

	for _, t := range tasks {
		tr := t.Additional.Transfer
		progress := 0.0
		if t.Size > 0 {
			progress = float64(tr.SizeDownloaded) / float64(t.Size) * 100
		}
		dest := t.Additional.Detail.Destination
		if dest != "" {
			if canonical, err := sharePath(volume, dest); err == nil {
				dest = canonical
			}
		}
		if dest == "" {
			dest = "-"
		}
		sb.WriteString("\n")
		fmt.Fprintf(&sb, "[%s] %s\n", t.Status, t.Title)
		fmt.Fprintf(&sb, "  ID: %s\n", t.ID)
		fmt.Fprintf(&sb, "  Size: %s  Progress: %.1f%%\n", humanBytes(t.Size), progress)
		fmt.Fprintf(&sb, "  Down: %s/s  Up: %s/s\n",
			humanBytes(int64(tr.SpeedDownload)), humanBytes(int64(tr.SpeedUpload)))
		fmt.Fprintf(&sb, "  Destination: %s", dest)
	}
	return sb.String(), nil
}

// dsComplete force-completes tasks via SYNO.DownloadStation2.Task.Complete —
// a separate API from SYNO.DownloadStation2.Task itself (not a method on
// it), DS2-only, with no DS1 equivalent, so it's not part of dsAPI()'s
// DS1/DS2 fallback selection.
func dsComplete(ctx context.Context, c *dsmClient, ids []string) (string, error) {
	if _, ok := c.apiMap["SYNO.DownloadStation2.Task.Complete"]; !ok {
		return "", fmt.Errorf("this DSM doesn't expose SYNO.DownloadStation2.Task.Complete — " +
			"force-complete is DS2-only, with no DownloadStation 1 equivalent")
	}

	const compAPI = "SYNO.DownloadStation2.Task.Complete"
	p, alt := taskIDParams(compAPI, c.apiVersion(compAPI, 1), "start", ids)
	if _, err := c.callDS(ctx, c.apiPath(compAPI, "entry.cgi"), p, alt); err != nil {
		return "", err
	}
	return fmt.Sprintf("Task(s) %s marked complete.", strings.Join(ids, ", ")), nil
}

func dsDelete(ctx context.Context, c *dsmClient, ids []string, forceComplete string) (string, error) {
	apiName, cgiPath, ver := c.dsAPI()
	p, alt := taskIDParams(apiName, ver, "delete", ids)
	p.Set("force_complete", forceComplete)
	if alt != nil {
		alt.Set("force_complete", forceComplete)
	}
	if _, err := c.callDS(ctx, cgiPath, p, alt); err != nil {
		return "", err
	}
	return fmt.Sprintf("Removed %d task(s) from the list: %s.", len(ids), strings.Join(ids, ", ")), nil
}

// dsClearCompleted lists the tasks first and deletes the completed ones by
// id, rather than calling DS2's delete_condition. delete_condition takes the
// set to remove as a status filter, so any disagreement with DSM over how
// that filter is encoded fails open — a status parameter DSM parses as "no
// filter" deletes every task in the list, completed or not. Selecting the
// ids here costs one extra request and can only ever remove tasks this code
// has seen reported as completed.
func dsClearCompleted(ctx context.Context, c *dsmClient) (string, error) {
	tasks, err := c.listTasks(ctx)
	if err != nil {
		return "", err
	}

	var ids, titles []string
	for _, t := range tasks {
		// Deliberately not "seeding": those tasks have finished downloading
		// but are still actively uploading, and removing one silently stops
		// seeding it. ds_complete is the way to stop a seeder first.
		if t.Status == "finished" || t.Status == "downloaded" {
			ids = append(ids, t.ID)
			titles = append(titles, t.Title)
		}
	}
	if len(ids) == 0 {
		return "No completed tasks to clear.", nil
	}

	apiName, cgiPath, ver := c.dsAPI()
	p, alt := taskIDParams(apiName, ver, "delete", ids)
	p.Set("force_complete", "false")
	if alt != nil {
		alt.Set("force_complete", "false")
	}
	if _, err := c.callDS(ctx, cgiPath, p, alt); err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Cleared %d completed task(s) (downloaded files kept):\n", len(ids))
	for i, title := range titles {
		fmt.Fprintf(&sb, "  %s  [%s]\n", title, ids[i])
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// ── File Station ───────────────────────────────────────────────────────────

func fsList(ctx context.Context, c *dsmClient, volume, canonical string) (string, error) {
	var entries []fsFileEntry
	if canonical == "" {
		shares, err := c.listShares(ctx)
		if err != nil {
			return "", err
		}
		entries = shares
	} else {
		files, err := c.listFolderFull(ctx, canonical)
		if err != nil {
			return "", err
		}
		entries = files
	}

	if len(entries) == 0 {
		return "No entries found.", nil
	}

	var sb strings.Builder
	for _, e := range entries {
		kind := "file"
		if e.IsDir {
			kind = "dir"
		}
		mt := ""
		if e.Additional.Time.Mtime > 0 {
			mt = time.Unix(e.Additional.Time.Mtime, 0).UTC().Format("2006-01-02")
		}
		entryPath := e.Path
		if entryPath == "" {
			entryPath = strings.TrimRight(canonical, "/") + "/" + e.Name
		}
		if display, err := sharePath(volume, entryPath); err == nil {
			entryPath = display
		}
		if e.IsDir {
			entryPath = strings.TrimRight(entryPath, "/") + "/"
		}
		fmt.Fprintf(&sb, "[%s] %s  %s  %s\n", kind, entryPath, humanBytes(e.Additional.Size), mt)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

func fsShare(ctx context.Context, c *dsmClient, canonical string, expireDays int) (string, error) {
	p := url.Values{
		"api":     {"SYNO.FileStation.Sharing"},
		"version": {fmt.Sprint(c.apiVersion("SYNO.FileStation.Sharing", 3))},
		"method":  {"create"},
		"path":    {jsonParam([]string{canonical})},
	}
	if expireDays > 0 {
		t := time.Now().UTC().AddDate(0, 0, expireDays)
		p.Set("date_expired", t.Format("2006-01-02"))
	}

	body, err := c.call(ctx, c.apiPath("SYNO.FileStation.Sharing", "FileStation/file_sharing.cgi"), p)
	if err != nil {
		return "", err
	}

	var result struct {
		Data struct {
			Links []struct {
				ID  string `json:"id"`
				URL string `json:"url"`
			} `json:"links"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}
	if len(result.Data.Links) == 0 {
		return "Share created (no URL returned by API).", nil
	}
	link := result.Data.Links[0]
	shareURL := link.URL
	if shareURL == "" {
		// Build the URL from the NAS base + link id.
		shareURL = c.base + "/sharing/" + link.ID
	}
	return "Share URL: " + shareURL, nil
}

func fsUpload(ctx context.Context, c *dsmClient, filename string, content []byte, canonical string, overwrite bool) (string, error) {
	fields := map[string]string{
		"api":            "SYNO.FileStation.Upload",
		"version":        fmt.Sprint(c.apiVersion("SYNO.FileStation.Upload", 2)),
		"method":         "upload",
		"path":           canonical,
		"create_parents": "true",
		"overwrite":      fmt.Sprint(overwrite),
	}

	if _, err := c.upload(ctx, c.apiPath("SYNO.FileStation.Upload", "entry.cgi"), fields, filename, content); err != nil {
		return "", err
	}
	return fmt.Sprintf("Uploaded %q to %s (%s).", filename, canonical, humanBytes(int64(len(content)))), nil
}

func fsMkdir(ctx context.Context, c *dsmClient, canonical string) (string, error) {
	idx := strings.LastIndex(canonical, "/")
	if idx <= 0 {
		return "", fmt.Errorf(`path must be absolute with a parent, e.g. "/downloads/movies"`)
	}
	parent, name := canonical[:idx], canonical[idx+1:]
	if name == "" {
		return "", fmt.Errorf("path must not end at a shared-folder root with no folder name")
	}

	p := url.Values{
		"api":          {"SYNO.FileStation.CreateFolder"},
		"version":      {fmt.Sprint(c.apiVersion("SYNO.FileStation.CreateFolder", 2))},
		"method":       {"create"},
		"folder_path":  {jsonParam([]string{parent})},
		"name":         {jsonParam([]string{name})},
		"force_parent": {"true"},
	}
	if _, err := c.call(ctx, c.apiPath("SYNO.FileStation.CreateFolder", "entry.cgi"), p); err != nil {
		return "", err
	}
	return fmt.Sprintf("Created %s (and any missing parent folders).", canonical), nil
}

// copyMoveWaitTimeout bounds how long fs_copy/fs_move poll DSM's async
// CopyMove task before giving up and returning the task id for a later
// fs_task_status check instead. DSM has no synchronous copy/move API — every
// other operation here is a single request/response, so this bridges the gap
// for anything that finishes quickly while still not blocking indefinitely
// on a multi-GB transfer.
const (
	copyMoveWaitTimeout  = 60 * time.Second
	copyMovePollInterval = 1 * time.Second
)

// copyMoveTool builds the fs_copy/fs_move handler around copyOrMove.
func copyMoveTool(s *Service, removeSrc bool) func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
	return func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
		a, err := tools.Decode[struct {
			Paths       string `json:"paths"`
			Destination string `json:"destination"`
			Overwrite   string `json:"overwrite"`
		}](raw)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Paths) == "" {
			return "", fmt.Errorf("paths is required")
		}
		if strings.TrimSpace(a.Destination) == "" {
			return "", fmt.Errorf("destination is required")
		}
		switch a.Overwrite {
		case "", "true", "false", "skip":
		default:
			return "", fmt.Errorf(`overwrite must be "true", "false", or "skip"`)
		}
		if a.Overwrite == "" {
			a.Overwrite = "false"
		}
		paths, err := s.canonPaths(ctx, a.Paths, "paths")
		if err != nil {
			return "", err
		}
		dest, err := s.canonPath(ctx, a.Destination)
		if err != nil {
			return "", fmt.Errorf("destination: %w", err)
		}
		if dest == "/" {
			return "", fmt.Errorf("destination must include a shared folder, e.g. /media")
		}
		return s.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
			return copyOrMove(ctx, c, paths, dest, a.Overwrite, removeSrc)
		})
	}
}

// startCopyMove starts one SYNO.FileStation.CopyMove task and returns its
// task id, or "" when DSM completed the operation synchronously (small
// transfers). removeSrc picks move vs copy. copyOrMove uses this for the
// fs_copy/fs_move tools; the download watcher shares it with removeSrc=false
// and removes the source itself once the copy is confirmed (see watcher.go).
func startCopyMove(ctx context.Context, c *dsmClient, paths []string, dest, overwrite string, removeSrc bool) (string, error) {
	p := url.Values{
		"api":              {"SYNO.FileStation.CopyMove"},
		"version":          {fmt.Sprint(c.apiVersion("SYNO.FileStation.CopyMove", 3))},
		"method":           {"start"},
		"path":             {jsonParam(paths)},
		"dest_folder_path": {dest},
		"overwrite":        {overwrite},
		"remove_src":       {fmt.Sprint(removeSrc)},
	}
	body, err := c.call(ctx, c.apiPath("SYNO.FileStation.CopyMove", "entry.cgi"), p)
	if err != nil {
		return "", err
	}

	var result struct {
		Data struct {
			TaskID string `json:"taskid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}
	return result.Data.TaskID, nil
}

func copyOrMove(ctx context.Context, c *dsmClient, paths []string, dest, overwrite string, removeSrc bool) (string, error) {
	verbLower, verbPast, verbCap := "copy", "Copied", "Copy"
	if removeSrc {
		verbLower, verbPast, verbCap = "move", "Moved", "Move"
	}

	taskID, err := startCopyMove(ctx, c, paths, dest, overwrite, removeSrc)
	if err != nil {
		return "", err
	}
	if taskID == "" {
		// Some DSM versions complete trivially small copy/moves synchronously
		// and never hand back a taskid at all.
		return fmt.Sprintf("%s %d item(s) to %s.", verbPast, len(paths), dest), nil
	}

	finished, perr := pollCopyMoveStatus(ctx, c, taskID, copyMoveWaitTimeout)
	if perr != nil {
		return "", fmt.Errorf("started %s (task %s) but checking its status failed: %v", verbLower, taskID, perr)
	}
	if !finished {
		return fmt.Sprintf(
			"%s of %d item(s) to %s is still running in the background (task %s) — check again with fs_task_status.",
			verbCap, len(paths), dest, taskID), nil
	}
	return fmt.Sprintf("%s %d item(s) to %s.", verbPast, len(paths), dest), nil
}

// pollCopyMoveStatus polls SYNO.FileStation.CopyMove's status method until
// data.finished is true or timeout elapses (a single immediate check when
// timeout is 0). Returns finished=false, err=nil on timeout — that's not a
// failure, just "still running".
func pollCopyMoveStatus(ctx context.Context, c *dsmClient, taskID string, timeout time.Duration) (finished bool, err error) {
	deadline := time.Now().Add(timeout)

	for {
		p := url.Values{
			"api":     {"SYNO.FileStation.CopyMove"},
			"version": {fmt.Sprint(c.apiVersion("SYNO.FileStation.CopyMove", 3))},
			"method":  {"status"},
			"taskid":  {taskID},
		}
		body, cerr := c.call(ctx, c.apiPath("SYNO.FileStation.CopyMove", "entry.cgi"), p)
		if cerr != nil {
			return false, cerr
		}
		var result struct {
			Data struct {
				Finished bool `json:"finished"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return false, err
		}
		if result.Data.Finished {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(copyMovePollInterval):
		}
	}
}

func fsRename(ctx context.Context, c *dsmClient, canonical, newName string) (string, error) {
	p := url.Values{
		"api":     {"SYNO.FileStation.Rename"},
		"version": {fmt.Sprint(c.apiVersion("SYNO.FileStation.Rename", 2))},
		"method":  {"rename"},
		"path":    {jsonParam([]string{canonical})},
		"name":    {jsonParam([]string{newName})},
	}
	if _, err := c.call(ctx, c.apiPath("SYNO.FileStation.Rename", "entry.cgi"), p); err != nil {
		return "", err
	}
	return fmt.Sprintf("Renamed %s to %s.", canonical, newName), nil
}

func fsDelete(ctx context.Context, c *dsmClient, canonical []string) (string, error) {
	p := url.Values{
		"api":     {"SYNO.FileStation.Delete"},
		"version": {fmt.Sprint(c.apiVersion("SYNO.FileStation.Delete", 2))},
		"method":  {"delete"},
		"path":    {jsonParam(canonical)},
	}
	if _, err := c.call(ctx, c.apiPath("SYNO.FileStation.Delete", "entry.cgi"), p); err != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted %d item(s).", len(canonical)), nil
}

// ── Download Station task model ───────────────────────────────────────────

type dsTransfer struct {
	SizeDownloaded int64 `json:"size_downloaded"`
	SizeUploaded   int64 `json:"size_uploaded"`
	SpeedDownload  int   `json:"speed_download"`
	SpeedUpload    int   `json:"speed_upload"`
}

type dsStatistic struct {
	SpeedDownload int `json:"speed_download"`
	SpeedUpload   int `json:"speed_upload"`
}

type dsDetail struct {
	Destination string `json:"destination"`
}

type dsAdditional struct {
	Transfer dsTransfer `json:"transfer"`
	Detail   dsDetail   `json:"detail"`
}

type dsTask struct {
	ID         string       `json:"id"`
	Title      string       `json:"title"`
	Status     dsTaskStatus `json:"status"`
	Size       int64        `json:"size"`
	Additional dsAdditional `json:"additional"`
}

// dsTaskStatus normalizes the two Download Station Task APIs' different
// status encodings into one canonical string: SYNO.DownloadStation.Task
// (DS1) reports status as a string ("downloading", "finished", ...), while
// SYNO.DownloadStation2.Task (DS2, preferred by dsAPI() when available)
// reports the same information as a numeric code. Without this, list/status
// against a DS2-only DSM would fail json.Unmarshal outright (a JSON number
// into a Go string field is a hard error), not just misreport.
type dsTaskStatus string

func (s *dsTaskStatus) UnmarshalJSON(b []byte) error {
	var asStr string
	if err := json.Unmarshal(b, &asStr); err == nil {
		*s = dsTaskStatus(asStr)
		return nil
	}
	var asNum int
	if err := json.Unmarshal(b, &asNum); err != nil {
		return fmt.Errorf("dsTaskStatus: unexpected status value %s", b)
	}
	*s = dsTaskStatus(dsStatusName(asNum))
	return nil
}

// dsStatusName maps DS2's numeric status codes to the same string vocabulary
// DS1 uses for the states both APIs share (waiting/downloading/paused/
// finishing/finished/seeding/error, ...) — see the DS2 TaskStatus enum
// (SYNO.DownloadStation2.Task's status field). Every code >= 101 is one of
// DS2's many specific error subtypes (broken link, disk full, quota
// reached, ...); this module doesn't distinguish between them anywhere, so
// they're all folded into the same "error" bucket DS1 itself uses.
func dsStatusName(code int) string {
	if code >= 101 {
		return "error"
	}
	switch code {
	case 1:
		return "waiting"
	case 2:
		return "downloading"
	case 3:
		return "paused"
	case 4:
		return "finishing"
	case 5:
		return "finished"
	case 6:
		return "hash_checking"
	case 7:
		return "pre_seeding"
	case 8:
		return "seeding"
	case 9:
		return "filehosting_waiting"
	case 10:
		return "extracting"
	case 11:
		return "preprocessing"
	case 12:
		return "preprocess_pass"
	case 13:
		return "downloaded"
	case 14:
		return "postprocessing"
	case 15:
		return "captcha_needed"
	default:
		return fmt.Sprintf("unknown(%d)", code)
	}
}

// dsTaskList is one page of a Task list response. The two APIs disagree on
// the key: DS1 returns "tasks", DS2 returns "task". Reading only one of them
// fails silently — DSM answers success with an array this code never looks at,
// so ds_list reports no tasks while downloads are plainly running.
type dsTaskList struct {
	Total  int      `json:"total"`
	Offset int      `json:"offset"`
	Tasks  []dsTask `json:"tasks"`
	Task   []dsTask `json:"task"`
}

func (l dsTaskList) items() []dsTask {
	if len(l.Tasks) > 0 {
		return l.Tasks
	}
	return l.Task
}

// taskBucket groups the many DS2 status codes (and DS1's status strings) into
// the handful of states a caller actually filters or counts by. Anything
// unrecognized lands in "other" rather than being dropped: ds_list must never
// silently omit a task that DSM is showing.
func taskBucket(status dsTaskStatus) string {
	switch status {
	case "downloading", "finishing", "hash_checking", "extracting",
		"preprocessing", "preprocess_pass", "postprocessing":
		return "downloading"
	case "waiting", "filehosting_waiting":
		return "waiting"
	case "paused":
		return "paused"
	case "finished", "downloaded":
		return "finished"
	case "seeding", "pre_seeding":
		return "seeding"
	case "error":
		return "error"
	default:
		return "other"
	}
}

// ── utility ────────────────────────────────────────────────────────────────

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
