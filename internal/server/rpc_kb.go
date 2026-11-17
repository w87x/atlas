package server

import (
	"context"
	"errors"
	"strings"

	"atlas/internal/kb"
)

// registerKB exposes the knowledge base behind the Knowledge page: pages distilled from the user's memory
// banks, kept current by the regeneration pass (kb.Service.RefreshDue) the app schedules, and folders —
// smart ones carrying a query the expand pass turns into pages proposed and created from memory. The
// Service is a thin, stateless handle over the tables, built per call from the live app pointers
// (registerScheduler's pattern: a cached one would hold a dead pool across a re-connect).
func (s *Server) registerKB() {
	a := s.App
	k := func() *kb.Service {
		return &kb.Service{DB: a.DB.Pool, Memory: a.Memory, LLM: a.LLM, Settings: a.Settings, Emit: a.Emit, Logf: a.Logf}
	}
	rpc(s, "kb.list", func(ctx context.Context, r struct {
		Folder *int64 `json:"folder"` // only this folder's pages; unset = every page
	}) (map[string]any, error) {
		return k().Tree(ctx, r.Folder)
	})
	// id or title — the palette knows the id, a human names the page
	rpc(s, "kb.get", func(ctx context.Context, r struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
	}) (kb.Page, error) {
		if id := r.ID; id != 0 {
			return k().GetPage(ctx, id)
		}
		if title := strings.TrimSpace(r.Title); title != "" {
			return k().FindPage(ctx, title)
		}
		return kb.Page{}, errors.New("kb.get needs a page id or title")
	})
	// one call for the page editor: metadata always, body when the user edited the prose
	rpc(s, "kb.save", func(ctx context.Context, r struct {
		ID       int64   `json:"id"`
		Title    string  `json:"title"`
		Query    string  `json:"query"`
		Folder   string  `json:"folder"`    // folder name; found or created
		FolderID int64   `json:"folder_id"` // used when folder name is empty
		Auto     bool    `json:"auto"`      // rebuild automatically when memory changed
		Body     *string `json:"body"`      // user-edit of the prose; nil leaves the written body alone
	}) (int64, error) {
		svc := k()
		var fid *int64
		if name := strings.TrimSpace(r.Folder); name == "" {
			if r.FolderID != 0 {
				id := r.FolderID
				fid = &id
			}
		} else {
			id, err := svc.EnsureFolder(ctx, name)
			if err != nil {
				return 0, err
			}
			fid = &id
		}
		p := kb.Page{ID: r.ID, FolderID: fid, Title: r.Title, Query: r.Query, Auto: r.Auto}
		id, err := svc.SavePage(ctx, p)
		if err != nil {
			return 0, err
		}
		if r.Body != nil {
			// an edit of the prose never disturbs the facts the page rests on (WriteBody keeps them)
			if err := svc.WriteBody(ctx, id, *r.Body); err != nil {
				return 0, err
			}
		}
		return id, nil
	})
	// generation can take minutes on local models: run it in the background, progress arrives as kb.update
	rpc(s, "kb.refresh", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		if r.ID == 0 {
			return false, errors.New("page id is required")
		}
		svc := k()
		if _, err := svc.GetPage(ctx, r.ID); err != nil {
			return false, err
		}
		go func() {
			if err := svc.Generate(context.Background(), r.ID); err != nil {
				a.Emit("toast", map[string]any{"level": "err", "text": "Knowledge page failed: " + err.Error()})
			}
		}()
		return true, nil
	})
	rpc(s, "kb.folder_save", func(ctx context.Context, f kb.Folder) (int64, error) {
		return k().SaveFolder(ctx, f)
	})
	rpc(s, "kb.folder_delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		if r.ID == 0 {
			return false, errors.New("folder id is required")
		}
		if err := k().DeleteFolder(ctx, r.ID); err != nil {
			return false, err
		}
		return true, nil
	})
	// let a smart folder propose its pages; with generate the new pages are built right after, in the
	// background like kb.refresh (the proposal and the builds each take minutes on local models)
	rpc(s, "kb.folder_expand", func(ctx context.Context, r struct {
		ID       int64 `json:"id"`
		Generate bool  `json:"generate"`
	}) (bool, error) {
		if r.ID == 0 {
			return false, errors.New("folder id is required")
		}
		go func() {
			svc := k()
			created, err := svc.Expand(context.Background(), r.ID)
			if err != nil {
				a.Emit("toast", map[string]any{"level": "err", "text": "Smart folder: " + err.Error()})
				return
			}
			if r.Generate {
				for _, p := range created {
					if err := svc.Generate(context.Background(), p.ID); err != nil {
						a.Emit("toast", map[string]any{"level": "err", "text": "Smart folder: " + err.Error()})
					}
				}
			}
		}()
		return true, nil
	})
}
