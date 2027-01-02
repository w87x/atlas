package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"atlas/internal/browser"
	"atlas/internal/ingest"
	"atlas/internal/integrations/acf"
	"atlas/internal/integrations/discord"
	"atlas/internal/integrations/elevenlabs"
	"atlas/internal/integrations/jackett"
	"atlas/internal/integrations/lastfm"
	"atlas/internal/integrations/macos"
	"atlas/internal/integrations/obsidian"
	"atlas/internal/integrations/opds"
	"atlas/internal/integrations/rss"
	"atlas/internal/integrations/rutracker"
	"atlas/internal/integrations/synology"
	"atlas/internal/integrations/telegram"
	"atlas/internal/integrations/tvmaze"
	"atlas/internal/integrations/watchpage"
	"atlas/internal/kb"
	"atlas/internal/linkstore"
	"atlas/internal/mcp"
	"atlas/internal/plugins"
	"atlas/internal/rerank"
	"atlas/internal/scheduler"
	"atlas/internal/settings"
	"atlas/internal/skills"
	"atlas/internal/todo"
	"atlas/internal/tools/builtin"
	"atlas/internal/tracker"
	"atlas/internal/web"
)

// Extensions groups the optional subsystems.
type Extensions struct {
	Skills    *skills.Store
	Web       *web.Service
	Browser   *browser.Manager
	MCP       *mcp.Manager
	Vault     *obsidian.Vault
	Ingest    *ingest.Service
	Telegram  *telegram.Bot
	Discord   *discord.Bot
	Voice     *elevenlabs.Service
	Cal       *macos.Helper
	Plugins   *plugins.Manager
	Synology  *synology.Service
	Jackett   *jackett.Service
	Rutracker *rutracker.Service
	// ACF is the built-in Cloudflare-style challenge solver: the web fetch
	// ladder's first solver rung, with its clearance cache in the atlas
	// database. cf_cache inspects and clears it.
	ACF    *acf.Service
	Sched  *scheduler.Service
	RSS    *rss.Service
	TVMaze *tvmaze.Service
	OPDS   *opds.Service
	LastFM *lastfm.Service
	// WatchPage polls watched URLs for changes and alerts through notifications and briefings.
	WatchPage *watchpage.Service
	// Tracker keeps the user's trackable tables: typed-column rows refreshed by tracker_snapshot,
	// row events between refreshes, and deterministic alerts fired on real transitions.
	Tracker *tracker.Service
	// Todo is the agent's durable step list: written by todo_add from any run, completed by
	// todo_complete, and read at the start of the next run — an interrupted task's open steps survive.
	Todo *todo.Service
	// KB keeps the distillate pages written from memory banks, refreshed for staleness.
	KB *kb.Service
	// DownloadWatch polls the NAS for finished downloads and applies the user's move rules.
	DownloadWatch *synology.Watcher
	// Links holds the short-lived t: tokens that carry torrents between torrent_search and ds_add.
	Links *linkstore.Store
	// CanRead is the file-read policy shared by the agent file tools and the UI's attach/browse flows.
	CanRead func(ctx context.Context, path string) error
}

func (a *App) buildExtensions(ctx context.Context) error {
	x := &a.Ext

	// skills
	x.Skills = skills.NewStore(a.DB.Pool, a.Cfg.DataDir)
	x.Skills.LLM = a.LLM
	// The reranker is a separate endpoint from any chat/embedding provider (typically a local
	// text-embeddings-inference serving R3-rerank-0.6b) speaking the standard /rerank shape; unset
	// leaves skill search on its recall stage alone.
	if rr := settings.Load(ctx, a.Settings, settings.KeyReranker, settings.Reranker{}); rr.URL != "" {
		cl := &rerank.Client{URL: rr.URL, Key: rr.Key, Model: rr.Model}
		x.Skills.Rerank = cl.Rerank
	}
	skills.RegisterTools(a.Tools, x.Skills)
	skills.RegisterHubTools(a.Tools, x.Skills, skills.Adapter(a.LLM, func() []string {
		var out []string
		for _, t := range a.Tools.All() {
			if !t.Deferred {
				out = append(out, t.Name)
			}
		}
		return out
	}), func(ctx context.Context) string {
		return settings.Load(ctx, a.Settings, "skills", struct {
			GitHubToken string `json:"github_token"`
		}{}).GitHubToken
	})
	a.Engine.Skills = x.Skills

	// browser + web
	fsDeps := builtin.Deps{DB: a.DB.Pool, Settings: a.Settings, DataDir: a.Cfg.DataDir}
	x.CanRead = fsDeps.CanReadPath
	x.Browser = &browser.Manager{Settings: a.Settings, DataDir: a.Cfg.DataDir, CanRead: fsDeps.CanReadPath}
	// browser_type text of the form secret:<name> resolves against the vault here, at the edge:
	// the model sends the reference, the tool types the value, and the scrub keeps it out of
	// every snapshot that follows
	x.Browser.ResolveSecret = a.Secrets.Resolve
	x.Browser.Save = func(ctx context.Context, name, mime string, data []byte, by string) (int64, string, error) {
		var o builtin.ArtifactOpts
		if name == "screenshot.png" { // a look at a page is for the moment; a downloaded file is not
			o.TTL = 3 * 24 * time.Hour
		}
		art, err := builtin.SaveArtifactOpts(ctx, builtin.Deps{DB: a.DB.Pool, DataDir: a.Cfg.DataDir, Emit: a.Emit}, name, mime, data, by, o)
		if err != nil {
			return 0, "", err
		}
		return art.ID, art.Path, nil
	}
	x.Browser.RegisterTools(a.Tools)
	go func() { // a previous run that died without closing its Chrome leaves it holding the profile
		if n := x.Browser.Reap(); n > 0 {
			a.Logf("info", "browser", "stopped %d orphaned Chrome process(es) from an earlier run", n)
		}
	}()
	// acf: the in-process challenge solver (Cloudflare, Qrator, DDoS-Guard).
	// Its clearance cache is the atlas database; the web fetch ladder reaches
	// it before the browser, and cf_cache exposes what it holds.
	x.ACF = &acf.Service{Pool: a.DB.Pool, Settings: a.Settings, DataDir: a.Cfg.DataDir, Logf: a.Logf}
	acf.RegisterTools(a.Tools, x.ACF)
	fetcher := &web.Fetcher{Settings: a.Settings, Browser: x.Browser, Solver: x.ACF}
	x.Web = &web.Service{Settings: a.Settings, Fetcher: fetcher, LLM: a.LLM, TaskText: a.taskText, Extract: &web.Extractor{LLM: a.LLM},
		Bookmarks: func(ctx context.Context, query string, limit int) []web.BookmarkHit {
			bs, err := builtin.FindBookmarks(ctx, a.DB.Pool, query, limit)
			if err != nil {
				return nil
			}
			out := make([]web.BookmarkHit, len(bs))
			for i, b := range bs {
				out[i] = web.BookmarkHit{Title: b.Title, URL: b.URL, Description: b.Description}
			}
			return out
		}}
	x.Web.RegisterTools(a.Tools)

	// MCP
	x.MCP = mcp.NewManager(a.DB.Pool, a.Tools)
	x.MCP.OnState = func() { a.Emit("mcp.update", nil) }
	x.MCP.AllowPrivate = func() bool {
		return settings.Load(context.Background(), a.Settings, settings.KeyWeb, settings.Web{}).AllowPrivate
	}

	// macOS + Obsidian
	x.Cal = macos.NewHelper(a.Cfg.DataDir)
	macos.RegisterTools(a.Tools, a.Settings, x.Cal, a.Cfg.DataDir)
	a.Engine.Sinks = append(a.Engine.Sinks, &macos.Sink{Settings: a.Settings, Clients: a.Hub.NumClients})
	x.Vault = &obsidian.Vault{Settings: a.Settings}
	obsidian.RegisterTools(a.Tools, x.Vault)

	// memory inbox: documents dropped in are learned from
	x.Ingest = &ingest.Service{DB: a.DB.Pool, Mem: a.Memory, LLM: a.LLM, Settings: a.Settings, Text: a.readDocText,
		InboxDir: filepath.Join(a.Cfg.DataDir, "inbox"), CanRead: fsDeps.CanReadPath, Emit: a.Emit, Logf: a.Logf}
	if err := os.MkdirAll(x.Ingest.InboxDir, 0o755); err != nil {
		return err
	}
	x.Ingest.Recover(ctx)

	// ElevenLabs: speech, sound effects, images
	x.Voice = &elevenlabs.Service{Settings: a.Settings, Sim: a.Simulated, Save: func(ctx context.Context, name, mime string, data []byte, by string) (int64, error) {
		art, err := builtin.SaveArtifact(ctx, builtin.Deps{DB: a.DB.Pool, DataDir: a.Cfg.DataDir, Emit: a.Emit}, name, mime, data, by)
		if err != nil {
			return 0, err
		}
		return art.ID, nil
	}}
	elevenlabs.RegisterTools(a.Tools, x.Voice)

	// runtime plugins: Python tools the agent writes and the user approves (sandboxed)
	x.Plugins = &plugins.Manager{DB: a.DB.Pool, Reg: a.Tools, DataDir: a.Cfg.DataDir, DenyReads: fsDeps.DenyRoots, Emit: a.Emit}
	plugins.RegisterTools(a.Tools, x.Plugins)
	if err := x.Plugins.Sync(ctx); err != nil {
		a.Logf("warn", "plugins", "cannot load plugins: %v", err)
	}

	// Telegram
	x.Telegram = &telegram.Bot{Settings: a.Settings, Engine: a.Engine, DB: a.DB.Pool, Sim: a.Simulated, Logf: a.Logf, UploadDir: filepath.Join(a.Cfg.DataDir, "work", "uploads")}
	a.Engine.Sinks = append(a.Engine.Sinks, x.Telegram)

	// Discord (a second reach channel: DMs with the owner and threads for notices)
	x.Discord = &discord.Bot{Settings: a.Settings, Engine: a.Engine, DB: a.DB.Pool, Sim: a.Simulated, Logf: a.Logf, UploadDir: filepath.Join(a.Cfg.DataDir, "work", "uploads")}
	a.Engine.Sinks = append(a.Engine.Sinks, x.Discord)

	// Synology NAS and Jackett search share one staged-link store
	x.Links = linkstore.New(6*time.Hour, 512)
	x.Synology = &synology.Service{Settings: a.Settings, Links: x.Links, Sim: a.Simulated}
	synology.RegisterTools(a.Tools, x.Synology)
	x.Jackett = &jackett.Service{Settings: a.Settings, Links: x.Links, Sim: a.Simulated}
	jackett.RegisterTools(a.Tools, x.Jackett)
	// rutracker's challenge knob takes the built-in solver: a Cloudflare /
	// DDoS-Guard wall on the tracker is solved in place — acf's engine chain
	// passes it, and the solution's cookies plus the user agent the clearance
	// is bound to travel back into the tracker's session.
	x.Rutracker = &rutracker.Service{Settings: a.Settings, Links: x.Links, Sim: a.Simulated, Solver: acf.NewTrackerSolver(x.ACF)}
	rutracker.RegisterTools(a.Tools, x.Rutracker)

	// scheduler: user crons and the Heartbeat checklist
	x.Sched = &scheduler.Service{DB: a.DB.Pool, Settings: a.Settings, Tasks: a.Tasks, LLM: a.LLM,
		Emit: a.Emit, Logf: a.Logf, Notify: a.Notify}
	scheduler.RegisterTools(a.Tools, x.Sched)

	// RSS subscriptions with persistent read state
	x.RSS = rss.New(a.DB.Pool, a.Settings)
	x.RSS.Sim = a.Simulated
	rss.RegisterTools(a.Tools, x.RSS)

	// TVMaze watchlist
	x.TVMaze = tvmaze.New(a.DB.Pool)
	x.TVMaze.Sim = a.Simulated
	tvmaze.RegisterTools(a.Tools, x.TVMaze)

	// OPDS catalog and Last.fm lookups (credentials in Settings → Integrations)
	x.OPDS = opds.New(a.Settings)
	x.OPDS.Sim = a.Simulated
	opds.RegisterTools(a.Tools, x.OPDS)
	x.LastFM = lastfm.New(a.Settings)
	x.LastFM.Sim = a.Simulated
	lastfm.RegisterTools(a.Tools, x.LastFM)

	// page watches: poll watched URLs, alert on change
	x.WatchPage = watchpage.New(a.DB.Pool)
	x.WatchPage.Sim = a.Simulated
	x.WatchPage.Notify = func(title, body string) { a.Notify("watchpage", "info", title, body) }
	x.WatchPage.Brief = func(subject, title, body string) {
		_, _ = a.AddBriefing(context.Background(), "Atlas", title, body, 2, subject)
	}
	watchpage.RegisterTools(a.Tools, x.WatchPage)

	// trackers: typed tables the assistant refreshes with snapshots; alerts fire on real transitions
	x.Tracker = tracker.New(a.DB.Pool)
	x.Tracker.OnChange = func(id int64) { a.Emit("trackers.update", map[string]any{"id": id}) }
	x.Tracker.Notify = func(title, body string) { a.Notify("tracker", "info", title, body) }
	x.Tracker.Brief = func(subject, title, body string) {
		_, _ = a.AddBriefing(context.Background(), a.DisplayName(context.Background()), title, body, 2, subject)
	}
	x.Tracker.OnEvents = func(t *tracker.Tracker, evs []tracker.Event) {
		sched := x.Sched
		if sched == nil || len(evs) == 0 {
			return
		}
		go func() { _, _ = sched.FireEvents(context.Background(), t.Name, evs) }() // event intents: match + fire away from the snapshot's commit path
	}
	tracker.RegisterTools(a.Tools, x.Tracker)

	// todos: the durable step list — survives restarts and interrupted runs
	x.Todo = todo.New(a.DB.Pool)
	todo.RegisterTools(a.Tools, x.Todo)

	// knowledge base: pages distilled from memory banks
	x.KB = &kb.Service{DB: a.DB.Pool, Memory: a.Memory, LLM: a.LLM, Settings: a.Settings, Emit: a.Emit, Logf: a.Logf}
	kb.RegisterTools(a.Tools, x.KB)

	// torrent-completion watcher over the NAS (moves stay off until the user adds rules)
	x.DownloadWatch = &synology.Watcher{Service: x.Synology, DB: a.DB.Pool,
		Notify: func(title, body string) { a.Notify("download", "info", title, body) }}
	return nil
}

func (a *App) startExtensions(ctx context.Context) {
	x := &a.Ext
	x.MCP.Start(ctx)
	x.Sched.Start(ctx)
	if a.Simulated {
		// The sim lane: nothing dials out on its own — no bots, no page
		// poller, no NAS watcher. The integrations answer from fixtures when a
		// tool asks, and sink notices (telegram/discord Deliver) land in the
		// logs table as the sim's inbox.
		a.Logf("info", "sim", "simulation mode: integrations answer from fixtures")
		return
	}
	go x.Telegram.Run(ctx)
	go x.Discord.Run(ctx)
	go x.DownloadWatch.Run(ctx)
	go x.WatchPage.Run(ctx)
}

func (a *App) stopExtensions() {
	if a.Ext.Synology != nil {
		a.Ext.Synology.Close(context.Background())
	}
	if a.Ext.MCP != nil {
		a.Ext.MCP.Stop()
	}
	if a.Ext.Browser != nil {
		a.Ext.Browser.Stop()
	}
	if a.Ext.ACF != nil {
		_ = a.Ext.ACF.Close()
	}
}

func (a *App) extensionLEDs(ctx context.Context) []LED {
	x := &a.Ext
	var out []LED
	bs, bd := x.Browser.State()
	out = append(out, LED{ID: "browser", Label: "BROWSER", State: bs, Detail: bd})
	ts, td := x.Telegram.State()
	out = append(out, LED{ID: "telegram", Label: "TG", State: ts, Detail: td})
	ds, dd := x.Discord.State()
	out = append(out, LED{ID: "discord", Label: "DC", State: ds, Detail: dd})
	if c, tot := x.MCP.Counts(); tot > 0 {
		st := "ok"
		if c < tot {
			st = "warn"
		}
		out = append(out, LED{ID: "mcp", Label: "MCP", State: st, Detail: fmt.Sprintf("%d/%d servers", c, tot)})
	}
	if ok, d := x.Vault.Configured(ctx); ok {
		// green for a while after the vault was actually used (a search, a read, a write),
		// blue when it is merely configured — the old permanently-standby dot never moved and
		// read as broken
		st := "standby"
		if x.Vault.Recent(10 * time.Second) {
			st = "ok"
		}
		out = append(out, LED{ID: "obsidian", Label: "OBSIDIAN", State: st, Detail: d})
	}

	return out
}
