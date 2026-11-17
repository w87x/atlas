package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"assistant/internal/app"
	"assistant/internal/consult"
	"assistant/internal/ingest"
	"assistant/internal/integrations/elevenlabs"
	"assistant/internal/integrations/macos"
	"assistant/internal/integrations/obsidian"
	"assistant/internal/mcp"
	"assistant/internal/scheduler"
	"assistant/internal/settings"
	"assistant/internal/skills"
	"assistant/internal/web"
)

// SkillsConfig (settings key "skills").
type SkillsConfig struct {
	GitHubToken string `json:"github_token"`
}

func (s *Server) registerExtensions() {
	s.registerSkills()
	s.registerMCP()
	s.registerWeb()
	s.registerBriefings()
	s.registerIntegrations()
	s.registerScheduler()
	s.registerCronReview()
	s.registerSearch()
}

func (s *Server) registerSkills() {
	a := s.App
	sk := func() *skills.Store { return a.Ext.Skills }
	toolNames := func() []string {
		var out []string
		for _, t := range a.Tools.All() {
			if !t.Deferred {
				out = append(out, t.Name)
			}
		}
		return out
	}
	token := func(ctx context.Context) string {
		return settings.Load(ctx, a.Settings, "skills", SkillsConfig{}).GitHubToken
	}
	rpc(s, "skills.list", func(ctx context.Context, _ none) ([]skills.Skill, error) { return sk().List(ctx) })
	// how much each skill is really used (injected into a task or loaded by an agent) — so dead ones show
	rpc(s, "skills.usage", func(ctx context.Context, _ none) (map[string]skillUsage, error) {
		out := map[string]skillUsage{}
		rows, err := a.DB.Pool.Query(ctx, `SELECT skill, count(*) FILTER (WHERE at > now()-interval '30 days'), count(*), max(at) FROM skill_uses GROUP BY skill`)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var name string
			var u skillUsage
			if rows.Scan(&name, &u.Last30, &u.Total, &u.LastAt) == nil {
				out[name] = u
			}
		}
		rows.Close()
		return out, nil
	})
	rpc(s, "skills.get", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (*skills.Skill, error) {
		return sk().GetID(ctx, r.ID)
	})
	rpc(s, "skills.save", func(ctx context.Context, k skills.Skill) (int64, error) { return sk().Save(ctx, k) })
	rpc(s, "skills.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sk().Delete(ctx, r.ID)
	})
	// adapt rewrites a skill in place for assistant, keeping the original for revert
	rpc(s, "skills.adapt", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (*skills.Skill, error) {
		k, err := sk().GetID(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		src := k.Body
		if k.Original != "" {
			src = k.Original
		}
		out, err := skills.Adapter(a.LLM, toolNames)(ctx, src)
		if err != nil {
			return nil, err
		}
		k.Original, k.Body, k.Adapted = src, out, true
		if _, fm := skills.ParseFrontmatter(out); fm["description"] != "" {
			k.Description = fm["description"]
		}
		if _, err := sk().Save(ctx, *k); err != nil {
			return nil, err
		}
		return sk().GetID(ctx, r.ID)
	})
	rpc(s, "skills.revert", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (*skills.Skill, error) {
		k, err := sk().GetID(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		if k.Original == "" {
			return k, errors.New("this skill has no original to restore")
		}
		k.Body, k.Original, k.Adapted = k.Original, "", false
		if _, err := sk().Save(ctx, *k); err != nil {
			return nil, err
		}
		return sk().GetID(ctx, r.ID)
	})
	rpc(s, "skills.hubs", func(ctx context.Context, _ none) ([]skills.Hub, error) { return sk().Hubs(ctx) })
	rpc(s, "skills.hub_save", func(ctx context.Context, h skills.Hub) (int64, error) { return sk().SaveHub(ctx, h) })
	rpc(s, "skills.hub_delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sk().DeleteHub(ctx, r.ID)
	})
	rpc(s, "skills.hub_browse", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) ([]skills.Remote, error) {
		h, err := sk().GetHub(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return sk().Browse(cctx, *h, token(ctx))
	})
	rpc(s, "skills.hub_search", func(ctx context.Context, r struct {
		Query string `json:"query"`
	}) ([]skills.Hit, error) {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return sk().SearchHubs(cctx, r.Query, token(ctx), false, 40)
	})
	rpc(s, "skills.hub_import", func(ctx context.Context, r struct {
		HubID int64  `json:"hub_id"`
		Path  string `json:"path"`
		Adapt bool   `json:"adapt"`
	}) (*skills.Skill, error) {
		h, err := sk().GetHub(ctx, r.HubID)
		if err != nil {
			return nil, err
		}
		var adapt func(context.Context, string) (string, error)
		if r.Adapt {
			adapt = skills.Adapter(a.LLM, toolNames)
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		return sk().Import(cctx, *h, r.Path, token(ctx), adapt)
	})
}

func (s *Server) registerMCP() {
	a := s.App
	type row struct {
		mcp.Server
		Status mcp.Status `json:"status"`
	}
	rpc(s, "mcp.list", func(ctx context.Context, _ none) ([]row, error) {
		srvs, err := a.Ext.MCP.List(ctx)
		if err != nil {
			return nil, err
		}
		st := a.Ext.MCP.Statuses()
		out := make([]row, 0, len(srvs))
		for _, sv := range srvs {
			r := row{Server: sv, Status: st[sv.ID]}
			if r.Status.State == "" {
				r.Status.State = map[bool]string{true: "connecting", false: "disabled"}[sv.Enabled]
			}
			out = append(out, r)
		}
		return out, nil
	})
	rpc(s, "mcp.save", func(ctx context.Context, sv mcp.Server) (int64, error) {
		id, err := a.Ext.MCP.Save(ctx, sv)
		if err != nil {
			return 0, err
		}
		go func() { // connect in the background (npx may download)
			_ = a.Ext.MCP.Reload(context.Background(), id)
		}()
		return id, nil
	})
	rpc(s, "mcp.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.MCP.Delete(ctx, r.ID)
	})
	// sign-in for servers that use OAuth: returns the address to open in the browser; the callback is /oauth/callback
	rpc(s, "mcp.oauth_start", func(ctx context.Context, r struct {
		ID     int64  `json:"id"`
		Origin string `json:"origin"` // where the user reaches assistant (the callback lands there)
	}) (string, error) {
		return a.Ext.MCP.OAuthStart(ctx, r.ID, r.Origin)
	})
	rpc(s, "mcp.oauth_signout", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.MCP.OAuthSignOut(ctx, r.ID)
	})
	rpc(s, "mcp.reload", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		go func() { _ = a.Ext.MCP.Reload(context.Background(), r.ID) }()
		return true, nil
	})
}

func (s *Server) registerWeb() {
	a := s.App
	rpc(s, "web.providers", func(ctx context.Context, _ none) (map[string]any, error) {
		cfg := settings.Load(ctx, a.Settings, settings.KeyWeb, settings.Web{})
		if len(cfg.SearchOrder) == 0 {
			cfg.SearchOrder = web.DefaultOrder()
		}
		return map[string]any{"providers": web.ProviderList(cfg), "config": cfg}, nil
	})
	rpc(s, "web.search", func(ctx context.Context, r struct {
		Query string `json:"query"`
	}) (map[string]any, error) {
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		res, used, err := web.Search(cctx, settings.Load(ctx, a.Settings, settings.KeyWeb, settings.Web{}), r.Query, 6)
		if err != nil {
			return nil, err
		}
		return map[string]any{"provider": used, "results": res}, nil
	})
	rpc(s, "browser.status", func(ctx context.Context, _ none) (map[string]any, error) {
		st, d := a.Ext.Browser.State()
		return map[string]any{"state": st, "detail": d, "available": a.Ext.Browser.Available()}, nil
	})
	rpc(s, "consult.status", func(ctx context.Context, _ none) (map[string]any, error) { return a.Ext.Consult.Status(ctx), nil })
	rpc(s, "consult.test", func(ctx context.Context, r struct {
		Provider string `json:"provider"`
	}) (map[string]any, error) {
		return a.Ext.Consult.Test(ctx, r.Provider)
	})
	rpc(s, "consult.tune", func(ctx context.Context, r struct {
		Provider string `json:"provider"`
	}) (*consult.TuneReport, error) {
		return a.Ext.Consult.Tune(ctx, r.Provider)
	})
	rpc(s, "consult.cancel", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.Consult.Cancel(r.ID)
	})
	rpc(s, "browser.stop", func(ctx context.Context, _ none) (bool, error) { a.Ext.Browser.Stop(); return true, nil })
	rpc(s, "browser.test", func(ctx context.Context, r struct {
		URL string `json:"url"`
	}) (map[string]any, error) {
		if r.URL == "" {
			r.URL = "https://example.com"
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		start := time.Now()
		html, err := a.Ext.Browser.Render(cctx, r.URL, "", 0)
		if err != nil {
			return nil, err
		}
		doc, _ := web.Parse(html)
		return map[string]any{"title": web.Title(doc), "bytes": len(html), "ms": time.Since(start).Milliseconds()}, nil
	})
}

// registerBriefings keeps what survives of autonomy in the single-agent app: the briefings themselves
// (the memory digest, questions), written straight into the briefings table — plus the bookmark harvest.
func (s *Server) registerBriefings() {
	a := s.App
	rpc(s, "briefings.list", func(ctx context.Context, r struct {
		Status string `json:"status"`
	}) ([]app.Briefing, error) {
		return a.ListBriefings(ctx, r.Status)
	})
	rpc(s, "briefings.reply", func(ctx context.Context, r struct {
		ID   int64  `json:"id"`
		Text string `json:"text"`
	}) (bool, error) {
		_, err := a.ReplyBriefing(ctx, r.ID, r.Text)
		return err == nil, err
	})
	rpc(s, "briefings.status", func(ctx context.Context, r struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}) (bool, error) {
		return true, a.SetBriefingStatus(ctx, r.ID, r.Status)
	})
	rpc(s, "briefings.save_obsidian", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (string, error) {
		b, err := a.GetBriefing(ctx, r.ID)
		if err != nil {
			return "", err
		}
		content := fmt.Sprintf("---\nagent: %s\ndate: %s\nimportance: %d\n---\n\n# %s\n\n%s\n", b.Agent, b.CreatedAt.Format("2006-01-02"), b.Importance, b.Title, b.Body)
		rel, err := a.Ext.Vault.WriteNote(ctx, "Briefings/"+b.CreatedAt.Format("2006-01-02")+" "+obsidianSafeTitle(b.Title), content, false)
		if err != nil {
			return "", err
		}
		if b.Status == "new" {
			_ = a.SetBriefingStatus(ctx, r.ID, "delivered")
		}
		return rel, nil
	})
	rpc(s, "bookmarks.harvest", func(ctx context.Context, _ none) (int, error) {
		n, err := a.HarvestBookmarks(ctx)
		if err == nil && n > 0 {
			a.Logf("info", "memory", "bookmarked %d page(s) the agents visited (manual)", n)
		}
		return n, err
	})
}

func (s *Server) registerIntegrations() {
	a := s.App
	rpc(s, "telegram.status", func(ctx context.Context, _ none) (map[string]any, error) {
		st, d := a.Ext.Telegram.State()
		cfg := settings.Load(ctx, a.Settings, settings.KeyTelegram, settings.Telegram{MirrorNotices: true})
		rows, _ := a.DB.Query(ctx, `SELECT chat_id, thread_id, name, purpose, created_by FROM telegram_topics ORDER BY id DESC LIMIT 50`)
		type topic struct {
			ChatID    int64  `json:"chat_id"`
			ThreadID  int64  `json:"thread_id"`
			Name      string `json:"name"`
			Purpose   string `json:"purpose"`
			CreatedBy string `json:"created_by"`
		}
		var topics []topic
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var t topic
				if rows.Scan(&t.ChatID, &t.ThreadID, &t.Name, &t.Purpose, &t.CreatedBy) == nil {
					topics = append(topics, t)
				}
			}
		}
		return map[string]any{"state": st, "detail": d, "paired": cfg.OwnerID != 0, "owner_id": cfg.OwnerID, "group_id": cfg.GroupID, "pair_code": cfg.PairCode, "topics": topics}, nil
	})
	// telegram.topic_delete removes one topic from the group (and the list); forget_only drops it from the list without touching Telegram
	rpc(s, "telegram.topic_delete", func(ctx context.Context, r struct {
		ChatID     int64 `json:"chat_id"`
		ThreadID   int64 `json:"thread_id"`
		ForgetOnly bool  `json:"forget_only"`
	}) (bool, error) {
		return true, a.Ext.Telegram.RemoveTopic(ctx, r.ChatID, r.ThreadID, r.ForgetOnly)
	})
	// telegram.topics_unused lists the topics nothing points at any more: they are not one of the fixed ones
	// and not a project's topic. They are candidates for the user to confirm, never removed by themselves.
	rpc(s, "telegram.topics_unused", func(ctx context.Context, _ none) ([]map[string]any, error) {
		used := map[string]bool{"briefings": true, "questions": true}
		mark := func(n string) { used[strings.ToLower(strings.TrimSpace(n))] = true }
		if bs, err := a.Memory.Banks(ctx); err == nil {
			for _, b := range bs {
				if b.Kind == "project" && b.Status == "active" {
					mark(b.Name)
				}
			}
		}
		rows, err := a.DB.Query(ctx, `SELECT chat_id, thread_id, name FROM telegram_topics ORDER BY id DESC LIMIT 200`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []map[string]any{}
		for rows.Next() {
			var chat, thread int64
			var name string
			if rows.Scan(&chat, &thread, &name) == nil && !used[strings.ToLower(strings.TrimSpace(name))] {
				out = append(out, map[string]any{"chat_id": chat, "thread_id": thread, "name": name})
			}
		}
		return out, rows.Err()
	})
	rpc(s, "telegram.pair", func(ctx context.Context, _ none) (string, error) { return a.Ext.Telegram.NewPairCode(ctx) })
	rpc(s, "telegram.unpair", func(ctx context.Context, _ none) (bool, error) {
		c := settings.Load(ctx, a.Settings, settings.KeyTelegram, settings.Telegram{MirrorNotices: true})
		c.OwnerID, c.PairCode = 0, ""
		return true, a.Settings.Set(ctx, settings.KeyTelegram, c)
	})
	rpc(s, "telegram.test", func(ctx context.Context, r struct {
		Token string `json:"token"`
	}) (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return a.Ext.Telegram.Test(cctx, r.Token)
	})

	// ElevenLabs: test a key (saved or typed), read the plan/credits, list voices
	rpc(s, "elevenlabs.status", func(ctx context.Context, r struct {
		Key string `json:"key"`
	}) (map[string]any, error) {
		key := strings.TrimSpace(r.Key)
		if key == "" && !a.Ext.Voice.Configured(ctx) {
			return map[string]any{"configured": false}, nil
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		sub, err := a.Ext.Voice.Subscription(cctx, key)
		if err != nil {
			return map[string]any{"configured": true, "ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"configured": true, "ok": true, "tier": sub.Tier, "used": sub.Used, "limit": sub.Limit, "reset_unix": sub.ResetUnix}, nil
	})
	rpc(s, "elevenlabs.voices", func(ctx context.Context, r struct {
		Key string `json:"key"`
	}) ([]elevenlabs.Voice, error) {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		vs, err := a.Ext.Voice.Voices(cctx, strings.TrimSpace(r.Key))
		if vs == nil {
			vs = []elevenlabs.Voice{}
		}
		return vs, err
	})

	rpc(s, "obsidian.detect", func(ctx context.Context, _ none) ([]string, error) { return obsidian.Detect(), nil })
	rpc(s, "obsidian.status", func(ctx context.Context, _ none) (map[string]any, error) {
		ok, d := a.Ext.Vault.Configured(ctx)
		return map[string]any{"configured": ok, "detail": d}, nil
	})
	// obsidian.set binds the vault for notes
	rpc(s, "obsidian.set", func(ctx context.Context, r struct {
		Path string `json:"path"`
	}) (map[string]any, error) {
		path := strings.TrimSpace(r.Path)
		if err := a.Settings.Set(ctx, settings.KeyObsidian, settings.Obsidian{VaultPath: path}); err != nil {
			return nil, err
		}
		if path == "" {
			return map[string]any{"configured": false}, nil
		}
		ok, d := a.Ext.Vault.Configured(ctx)
		if !ok {
			return nil, errors.New(d)
		}
		return map[string]any{"configured": true, "path": d}, nil
	})

	// Calendar & Reminders: the first call compiles the helper and makes macOS ask for permission
	rpc(s, "calendar.check", func(ctx context.Context, _ none) (map[string]any, error) {
		if !macos.Available() {
			return map[string]any{"ok": false, "error": "only available on macOS"}, nil
		}
		var r struct {
			Calendars []struct {
				Title    string `json:"title"`
				Kind     string `json:"kind"`
				Writable bool   `json:"writable"`
				Source   string `json:"source"`
			} `json:"calendars"`
		}
		if err := a.Ext.Cal.Run(ctx, "cals", nil, &r); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "calendars": r.Calendars}, nil
	})
	rpc(s, "shortcuts.list", func(ctx context.Context, _ none) ([]string, error) {
		if !macos.Available() {
			return []string{}, nil
		}
		names, err := macos.ShortcutNames(ctx)
		if names == nil {
			names = []string{}
		}
		return names, err
	})
	rpc(s, "macos.test", func(ctx context.Context, _ none) (bool, error) {
		if !macos.Available() {
			return false, errors.New("not running on macOS")
		}
		return true, macos.Notify(ctx, "assistant", "Notifications are working.", "Glass")
	})

	// teaching documents to memory (chat exports, notes, articles…)
	rpc(s, "ingest.files", func(ctx context.Context, _ none) ([]ingest.File, error) { return a.Ext.Ingest.Files(ctx) })
	rpc(s, "ingest.upload", func(ctx context.Context, r struct {
		Name string `json:"name"`
		Data []byte `json:"data"`
	}) (string, error) {
		return a.Ext.Ingest.Save(r.Name, r.Data)
	})
	rpc(s, "ingest.inspect", func(ctx context.Context, r struct {
		Ref string `json:"ref"`
	}) (map[string]any, error) {
		info, err := a.Ext.Ingest.Inspect(ctx, r.Ref)
		if err != nil {
			return nil, err
		}
		return map[string]any{"info": info, "me": a.Ext.Ingest.GuessMe(ctx, info)}, nil
	})
	rpc(s, "ingest.delete", func(ctx context.Context, r struct {
		Name   string `json:"name"`
		Forget bool   `json:"forget"`
	}) (bool, error) {
		return true, a.Ext.Ingest.Delete(ctx, r.Name, r.Forget)
	})
	rpc(s, "ingest.forget_job", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.Ingest.ForgetJob(ctx, r.ID)
	})
	rpc(s, "ingest.start", func(ctx context.Context, r ingest.StartReq) (*ingest.Job, error) { return a.Ext.Ingest.Start(ctx, r) })
	rpc(s, "ingest.jobs", func(ctx context.Context, _ none) ([]ingest.Job, error) { return a.Ext.Ingest.Jobs(ctx) })
	rpc(s, "ingest.cancel", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.Ingest.Cancel(ctx, r.ID)
	})
	rpc(s, "ingest.resume", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Ext.Ingest.Resume(ctx, r.ID)
	})
}

// registerScheduler exposes the cron/heartbeat store behind the Schedules and Heartbeat tabs of the
// Autonomy page. The Service is a thin, stateless handle over the tables, built per call from the live
// app pointers (a cached one would hold a dead pool across a re-connect).
func (s *Server) registerScheduler() {
	a := s.App
	sc := func() *scheduler.Service {
		return &scheduler.Service{DB: a.DB.Pool, Settings: a.Settings, Tasks: a.Tasks, LLM: a.LLM,
			Emit: a.Emit, Logf: a.Logf, Notify: a.Notify}
	}
	rpc(s, "crons.list", func(ctx context.Context, _ none) ([]scheduler.Cron, error) { return sc().Crons(ctx) })
	rpc(s, "crons.preview", func(ctx context.Context, r struct {
		Expr string `json:"expr"`
	}) (scheduler.CronPreview, error) {
		return sc().PreviewCron(ctx, r.Expr)
	})
	rpc(s, "crons.save", func(ctx context.Context, c scheduler.Cron) (int64, error) { return sc().SaveCron(ctx, c) })
	rpc(s, "crons.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sc().DeleteCron(ctx, r.ID)
	})
	rpc(s, "crons.run", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sc().RunCronNow(ctx, r.ID)
	})
	// heartbeat: the user's standing checklist, looked through quietly every so often
	rpc(s, "heartbeat.get", func(ctx context.Context, _ none) (map[string]any, error) { return sc().HeartbeatState(ctx), nil })
	rpc(s, "heartbeat.save", func(ctx context.Context, r settings.Heartbeat) (bool, error) {
		return true, sc().SaveHeartbeat(ctx, r)
	})
	rpc(s, "heartbeat.run", func(ctx context.Context, _ none) (bool, error) { return true, sc().RunHeartbeatNow(ctx) })
}

// registerCronReview serves the job-hygiene review (the port of PRISM's ReviewJobs): the pass runs on the
// scheduler's weekly knob; crons.review with run_now forces one regardless. Proposals wait for the user
// (Autonomy → Schedules → Suggestions) unless the autonomy dial applies them itself.
func (s *Server) registerCronReview() {
	a := s.App
	sc := func() *scheduler.Service {
		return &scheduler.Service{DB: a.DB.Pool, Settings: a.Settings, Tasks: a.Tasks, LLM: a.LLM,
			Emit: a.Emit, Logf: a.Logf, Notify: a.Notify}
	}
	// the review pass is async: a slow local model may take minutes per cluster
	rpc(s, "crons.review", func(_ context.Context, r struct {
		RunNow bool `json:"run_now"`
	}) (bool, error) {
		ctx := context.Background()
		if r.RunNow {
			go func() { _, _ = sc().ReviewJobs(ctx) }()
		} else {
			go func() { sc().MaybeReviewJobs(ctx) }()
		}
		return true, nil
	})
	rpc(s, "crons.proposals", func(ctx context.Context, r struct {
		Status string `json:"status"`
	}) ([]scheduler.JobProposal, error) {
		status := r.Status
		if status == "" {
			status = "pending"
		}
		return sc().JobProposals(ctx, status)
	})
	rpc(s, "crons.apply_proposal", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sc().ApplyJobProposal(ctx, r.ID, false)
	})
	rpc(s, "crons.dismiss_proposal", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sc().DismissJobProposal(ctx, r.ID)
	})
	rpc(s, "crons.undo_proposal", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, sc().UndoJobProposal(ctx, r.ID)
	})
}

type skillUsage struct {
	Last30 int        `json:"last30"`
	Total  int        `json:"total"`
	LastAt *time.Time `json:"last_at,omitempty"`
}
