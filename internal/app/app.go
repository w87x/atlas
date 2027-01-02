// Package app wires atlas's services together and owns their lifecycle. Before a
// database is configured the app runs in "setup mode" and exposes only the setup RPCs.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"atlas/internal/agent"
	"atlas/internal/config"
	"atlas/internal/db"
	"atlas/internal/harvest"
	"atlas/internal/hub"
	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/metrics"
	"atlas/internal/notify"
	"atlas/internal/search"
	"atlas/internal/secrets"
	"atlas/internal/settings"
	"atlas/internal/simulation"
	"atlas/internal/tasks"
	"atlas/internal/tasksum"
	"atlas/internal/textutil"
	"atlas/internal/tools"
	"atlas/internal/tools/builtin"
)

// Version is overridden at release build time via -ldflags "-X atlas/internal/app.Version=vX.Y.Z"
// (see .github/workflows/release.yml); a plain `go build` keeps this default. The number is
// bumped as we build: a shipped feature round bumps the minor, a fix round the patch — the
// status bar shows it, so what is running is always one glance away.
var Version = "0.49.0"

type App struct {
	Cfg *config.Config
	Hub *hub.Hub
	// Simulated: the runtime sim lane (ATLAS_SIMULATION=true) — integrations
	// answer from fixtures, the database is the simulation's own, and the UI
	// wears a visible label so the world is never mistaken for the live one.
	Simulated bool

	live liveFeed // tails of in-flight runs, for windows that join mid-run (see livefeed.go)

	mu      sync.RWMutex
	ready   atomic.Bool // set once Connect has finished; read by every request, so never behind mu (Connect runs long)
	connect sync.Mutex  // one Connect at a time
	startup startupTracker
	cancel  context.CancelFunc
	ctx     context.Context

	DB        *db.DB
	Settings  *settings.Store
	LLM       *llm.Router
	Tools     *tools.Registry
	Memory    *memory.Service
	Sessions  *agent.SessionStore
	Tasks     *tasks.Store
	TaskSum   *tasksum.Store
	Secrets   *secrets.Store
	Engine    *agent.Engine
	Downloads *builtin.Downloader
	Processes *builtin.ProcessManager
	Notifs    *notify.Store
	Metrics   *metrics.Store
	Search    *search.Service

	Ext Extensions // optional subsystems (web, mcp, skills, integrations)

	memStepV    atomic.Value // string: what the memory loop is doing right now ("" = idle)
	memPassAt   atomic.Int64 // unix seconds the last pass finished
	memNextAt   atomic.Int64 // unix seconds the next timer-driven pass is due
	memJobsMu   sync.Mutex
	memJobs     map[string]*MemoryJob
	memJobOrder []string
	memNudge    chan struct{} // wakes memoryLoop when facts/raw messages arrive (see Memory.OnNew)
	lastStatus  string
	logSeq      atomic.Int64
}

func New(cfg *config.Config, h *hub.Hub) *App {
	return &App{Cfg: cfg, Hub: h, memNudge: make(chan struct{}, 1)}
}

func (a *App) Ready() bool { return a.ready.Load() }

// Starting reports whether Connect is still working — the UI must show progress, not the first-run wizard.
func (a *App) Starting() bool { return a.Startup().State == "starting" }

// Emit broadcasts an event to all UI clients.
func (a *App) Emit(typ string, data any) {
	a.Hub.Broadcast(typ, data)
	a.live.observe(typ, data)
	a.observe(typ, data)
}

// Logf records an entry in the logs table (when available) and stdout.
func (a *App) Logf(level, source, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Printf("[%s] %s: %s", level, source, msg)
	if a.DB == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.DB.Exec(ctx, `INSERT INTO logs(level,source,message) VALUES($1,$2,$3)`, level, source, msg)
		if a.logSeq.Add(1)%500 == 0 { // trim the table now and then, not on every line
			_, _ = a.DB.Exec(ctx, `DELETE FROM logs WHERE id < (SELECT COALESCE(max(id),0)-20000 FROM logs)`)
		}
	}()
	if level == "warn" || level == "error" {
		a.Emit("log", map[string]any{"level": level, "source": source, "message": msg})
	}
}

// Connect opens the database (running migrations) and starts every service.
func (a *App) Connect(ctx context.Context, dsn string) (err error) {
	if !a.connect.TryLock() {
		return errors.New("already connecting")
	}
	defer a.connect.Unlock()
	if a.Ready() {
		return errors.New("already connected")
	}
	a.startupBegin()
	db.Progress = a.startupStage
	defer func() { db.Progress = nil; a.startupFinish(err) }()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.DB = d
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.mu.Unlock()
	if err := a.build(a.ctx); err != nil {
		a.cancel()
		d.Close()
		a.mu.Lock()
		a.DB = nil
		a.mu.Unlock()
		return err
	}
	a.ready.Store(true)
	return nil
}

func (a *App) build(ctx context.Context) error {
	a.startupStage("Starting services", "")
	a.Simulated = simulation.Enabled()
	// the database says which world it belongs to, once: a simulated instance
	// must not pick up the live one and the live one must not pick up a
	// simulated one (see internal/simulation)
	if err := simulation.EnsureMode(ctx, a.DB.Pool, a.Simulated); err != nil {
		return err
	}
	a.Settings = settings.New(a.DB.Pool)
	a.LLM = llm.NewRouter(a.DB.Pool, a.Settings)
	a.Tools = tools.NewRegistry(a.DB.Pool)
	// Tool cards become searchable semantically: the embedding-role model (bge-m3) embeds every card
	// once per registry content and each query at search time, fused with the lexical rank — the same
	// formula memory Find and skill Match use. A missing model or a failed call falls back to the
	// lexical ranker inside Search, so this is safe to set unconditionally.
	a.Tools.Embed = func(ctx context.Context, texts []string) ([][]float32, error) {
		return a.LLM.Embed(ctx, "", texts)
	}
	a.Memory = memory.New(a.DB.Pool, a.LLM, a.Settings)
	a.Memory.VectorOn = a.DB.VectorOn
	// the secret vault is wired before the tools: secret_list registers with the registry and the
	// browser resolves card references against it (app/ext.go)
	a.Secrets = secrets.New(a.DB.Pool)
	a.Memory.OnChange = func() { a.Emit("memory.update", nil) }
	a.Memory.OnNew = func() {
		select {
		case a.memNudge <- struct{}{}:
		default:
		}
	}
	a.Memory.AskUser = func(ctx context.Context, bank, title, body string, importance int) error {
		_, err := a.AddQuestion(ctx, "Memory", "Question — "+textutil.Cut(title, 70), body, importance)
		return err
	}
	// dreaming verifies a fact against the very transcript of the task that stored it; the engine
	// renders that transcript (the same one task_get_transcript shows). The engine is built below,
	// but the closure reads the field when dreaming runs, long after Connect has finished.
	a.Memory.Transcript = func(ctx context.Context, taskID int64) (string, bool, bool, error) {
		return a.Engine.Transcript(ctx, taskID)
	}
	a.Search = search.New(a.DB.Pool)
	a.Sessions = agent.NewSessionStore(a.DB.Pool)
	a.Tasks = tasks.NewStore(a.DB.Pool)
	a.TaskSum = &tasksum.Store{DB: a.DB.Pool}
	a.Notifs = &notify.Store{DB: a.DB.Pool}
	// asks live in memory: after a restart none can still be waiting, so their notifications are stale
	_, _ = a.DB.Exec(ctx, `UPDATE notifications SET read=true WHERE kind='ask' AND NOT read`)
	a.Tasks.OnChange = func(t tasks.Task) { a.Emit("task.update", t) }

	a.Engine = agent.NewEngine(agent.Deps{DB: a.DB.Pool, LLM: a.LLM, Tools: a.Tools, Sessions: a.Sessions,
		Tasks: a.Tasks, Memory: a.Memory, TaskSum: a.TaskSum, Settings: a.Settings, Emit: a.Emit, DefaultBanks: a.defaultBanks})
	a.Engine.OnTaskDone = a.taskDone // the interview's answers are filed here; coding reviews fall through (see onboard.go)
	a.Engine.Bell = a.Notify         // housekeeping notices go to the bell, not the chat
	a.Engine.NoticeBell = func(kind, level, title, text, ref string) { a.storeNotification(kind, level, title, text, ref, false) }
	a.Memory.ChatProject = a.Engine.ChatProject

	// tools
	a.startupStage("Registering tools", "")
	memory.RegisterTools(a.Tools, a.Memory, a.defaultBanks)
	tasksum.RegisterTools(a.Tools, a.TaskSum)
	secrets.RegisterTools(a.Tools, a.Secrets)
	a.Downloads, a.Processes = builtin.Register(a.Tools, builtin.Deps{DB: a.DB.Pool, Settings: a.Settings, LLM: a.LLM, DataDir: a.Cfg.DataDir, Emit: a.Emit,
		Notify:       func(ctx context.Context, ag, text string) { a.Engine.Notify(ctx, agent.Notice{Agent: ag, Text: text}) },
		RememberRepo: a.Memory.StoreRepoFacts})
	a.Engine.SaveImage = func(ctx context.Context, name, mime string, data []byte) (int64, error) {
		art, err := builtin.SaveArtifact(ctx, builtin.Deps{DB: a.DB.Pool, DataDir: a.Cfg.DataDir, Emit: a.Emit}, name, mime, data, "user")
		if err != nil {
			return 0, err
		}
		return art.ID, nil
	}
	a.Engine.LoadImage = func(ctx context.Context, id int64) (string, []byte, error) {
		var mime, path string
		if err := a.DB.QueryRow(ctx, `SELECT mime,path FROM artifacts WHERE id=$1`, id).Scan(&mime, &path); err != nil {
			return "", nil, err
		}
		b, err := os.ReadFile(path)
		return mime, b, err
	}
	a.Engine.Export = func(ctx context.Context, name, content string) (string, error) {
		art, err := builtin.SaveArtifact(ctx, builtin.Deps{DB: a.DB.Pool, DataDir: a.Cfg.DataDir, Emit: a.Emit}, name, "text/markdown", []byte(content), "user")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Saved as artifact #%d: %s (Library → Artifacts)", art.ID, art.Name), nil
	}
	a.Engine.RegisterTools(a.Tools)
	a.startupStage("Loading extensions", "web, MCP servers, skills")
	if err := a.buildExtensions(ctx); err != nil {
		return err
	}
	a.startupStage("Loading tool settings", "")
	if err := a.Tools.Load(ctx); err != nil {
		return err
	}
	master := settings.Load(ctx, a.Settings, "tools_master", struct {
		Armed       bool `json:"armed"`
		IgnoreTaint bool `json:"ignore_taint"`
	}{})
	a.Tools.SetMaster(master.Armed)
	a.Tools.SetIgnoreTaint(master.IgnoreTaint)
	a.LLM.OnUsage(func(model string, u llm.Usage) {
		a.Emit("llm.usage", map[string]any{"model": model, "in": u.Prompt, "out": u.Completion})
	})

	a.Metrics = &metrics.Store{DB: a.DB.Pool}
	a.LLM.OnCall(a.Metrics.RecordLLM)
	a.Engine.OnTool = func(agent, tool string, ms int64, ok bool, errText string, taskID, runID int64) {
		a.Metrics.RecordTool(agent, tool, ms, ok, errText, taskID, runID, 0) // parent-run cost belonged to delegation, which is gone
	}
	a.LLM.OnBusy(func(n int, model string) { a.Emit("llm.busy", map[string]any{"active": n, "model": model}) })

	// workers
	a.startupStage("Recovering interrupted work", "background processes, downloads, queued tasks")
	if n, err := a.Processes.Reconcile(ctx); err == nil && n > 0 {
		a.Notify("error", "attention", "Background processes lost on restart", fmt.Sprintf("%d process(es) were still running when atlas stopped; their status is now unknown.", n))
	}
	if a.Downloads != nil {
		if n, err := a.Downloads.Reconcile(ctx); err == nil && n > 0 {
			a.Logf("info", "downloads", "%d download(s) were still running when atlas stopped; marked interrupted", n)
		}
	}
	a.Engine.SetLLMConcurrency(settings.Load(ctx, a.Settings, settings.KeyRuntime, settings.DefaultRuntime()).LLMConcurrency)
	a.Engine.StartDispatcher(ctx, 6)
	a.startupStage("Starting background workers", "")
	go a.memoryLoop(ctx)
	go a.cleanupLoop(ctx)
	go a.statusLoop(ctx)
	go a.keepAwakeLoop(ctx)
	go a.stallLoop(ctx)
	go a.housekeepLoop(ctx)
	go a.kbLoop(ctx)
	a.startupStage("Starting extensions", "")
	a.startExtensions(ctx)
	return nil
}

// defaultBanks are the banks an agent searches when memory_find gets no explicit list:
// the user bank and its own profile bank.
func (a *App) defaultBanks(ctx context.Context, name string) []string {
	banks := []string{"user", "profile:" + name}
	// a chat focused on a project searches that project's bank instead of every project's
	if ch, topic, ok := agent.ChatFrom(ctx); ok && a.Engine != nil {
		if label := a.Engine.ChatProject(ctx, ch, topic); label != "" {
			return append(banks, label)
		}
	}
	// active project banks are cheap to include and often what a follow-up refers to
	if bs, err := a.Memory.Banks(ctx); err == nil {
		for _, b := range bs {
			if b.Kind == memory.KindProject && b.Status == "active" {
				banks = append(banks, b.Label())
			}
		}
	}
	return banks
}

// VerifyMemory sends an agent to check unverified facts and hypotheses against the web (see memory.VerifyBrief).
// ids limits it to specific facts (a manual request); otherwise it takes what is due, at most every three days and
// only when at least three items wait. It returns how many items were sent.
func (a *App) VerifyMemory(ctx context.Context, ids []int64, auto bool) (int, error) {
	type st struct {
		LastAt time.Time `json:"last_at"`
	}
	var items []memory.VerifyItem
	var err error
	if len(ids) > 0 {
		items, err = a.Memory.VerifyItems(ctx, ids)
	} else {
		if auto {
			if last := settings.Load(ctx, a.Settings, "memory.verify", st{}); time.Since(last.LastAt) < 3*24*time.Hour {
				return 0, nil
			}
		}
		items, err = a.Memory.VerifyQueue(ctx, 6)
		if auto && len(items) < 3 {
			return 0, err
		}
	}
	if err != nil || len(items) == 0 {
		return 0, err
	}
	title, input := a.Memory.VerifyBrief(items)
	from := "user"
	if auto {
		from = "system"
		input += "\nReply NO_REPLY after the last line if everything went as expected."
	}
	if _, err := a.Engine.Enqueue(ctx, tasks.Task{FromKind: from, FromName: "memory verification", ToAgent: "Atlas", Title: title, Input: input}); err != nil {
		return 0, err
	}
	if auto {
		_ = a.Settings.Set(ctx, "memory.verify", st{LastAt: time.Now()})
	}
	return len(items), nil
}

// MemoryDigest writes the memory digest briefing; force ignores the schedule and the "nothing happened" check.
func (a *App) MemoryDigest(ctx context.Context, cfg settings.Memory, force bool) (bool, error) {
	type st struct {
		LastAt time.Time `json:"last_at"`
	}
	days := cfg.DigestDays
	if days <= 0 {
		days = 7
	}
	last := settings.Load(ctx, a.Settings, "memory.digest", st{})
	if !force {
		if cfg.DigestOff || (!last.LastAt.IsZero() && time.Since(last.LastAt) < time.Duration(days)*24*time.Hour) {
			return false, nil
		}
		if last.LastAt.IsZero() { // first run: start the clock, report after a full period
			return false, a.Settings.Set(ctx, "memory.digest", st{LastAt: time.Now()})
		}
	}
	since := last.LastAt
	if since.IsZero() || force {
		since = time.Now().AddDate(0, 0, -days)
	}
	d, err := a.Memory.Digest(ctx, since)
	if err != nil {
		return false, err
	}
	if !force {
		_ = a.Settings.Set(ctx, "memory.digest", st{LastAt: time.Now()})
	}
	if d.Empty() && !force {
		return false, nil
	}
	// The digest has a stable subject, so a digest the user never read retires when a newer one
	// files (AddBriefing supersedes unread same-subject briefings): yesterday's unread digest must
	// not nag beside today's, which already contains everything that mattered.
	_, err = a.AddBriefing(ctx, "Memory", "Memory digest — "+time.Now().Format("2 Jan"), d.Markdown(), 2, "memory:digest")
	return err == nil, err
}

// HarvestBookmarks bookmarks pages the agents visited (see harvest.Bookmarks); pages a plain fetch cannot read are
// handed to an agent that can use the acf solver and browser fallbacks.
func (a *App) HarvestBookmarks(ctx context.Context) (int, error) {
	return harvest.Bookmarks(ctx, a.DB.Pool, a.LLM, a.Settings, func(ctx context.Context, title, input string) error {
		_, err := a.Engine.Enqueue(ctx, tasks.Task{FromKind: "system", FromName: "bookmark harvest", ToAgent: "Atlas", Title: title, Input: input})
		return err
	})
}

// reviewWorkspaces runs when a task finished: for each coding workspace it opened that has changes, the checks are
// run (if the agent did not) and Atlas is asked to judge the diff. The verdict shows up next to the workspace
// in Library → Code. It runs in the background so the finishing task is not held up.
func (a *App) reviewWorkspaces(ctx context.Context, t tasks.Task) {
	if settings.Load(ctx, a.Settings, settings.KeyGuardrails, settings.DefaultGuardrails()).CodeReviewOff {
		return
	}
	ws, err := builtin.OpenWorkspacesOfTask(ctx, a.DB.Pool, t.ID)
	if err != nil || len(ws) == 0 {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		for _, w := range ws {
			diff, err := builtin.WorkspaceDiff(bg, a.DB.Pool, w.ID, true)
			if err != nil || strings.HasPrefix(diff, "(no changes") {
				continue
			}
			if w.VerifyStatus == "" {
				if _, _, err := builtin.VerifyWorkspace(bg, a.DB.Pool, w.ID); err != nil {
					a.Logf("warn", "code", "checks of workspace #%d failed to run: %v", w.ID, err)
				}
			}
			cur, _ := builtin.Workspaces(bg, a.DB.Pool)
			checks := "not run"
			for _, c := range cur {
				if c.ID == w.ID && c.VerifyStatus != "" {
					checks = c.VerifyStatus + "\n" + c.VerifyOutput
				}
			}
			input := fmt.Sprintf("Review workspace #%d (%s, branch %s), work done by %s for this request:\n%s\n\nStart with workspace_diff(id=%d). The project checks reported: %s\n\nFollow your review method and finish with the single line VERDICT: approve, VERDICT: approve with fixes, or VERDICT: reject.", w.ID, filepath.Base(w.Repo), w.Branch, t.ToAgent, trimText(t.Input, 600), w.ID, checks)
			nt, err := a.Engine.Enqueue(bg, tasks.Task{FromKind: "user", FromName: "auto review", ToAgent: "Atlas", Title: fmt.Sprintf("Review workspace #%d", w.ID), Input: input})
			if err != nil {
				a.Logf("warn", "code", "could not queue the review of workspace #%d: %v", w.ID, err)
				continue
			}
			_ = builtin.SetWorkspaceReview(bg, a.DB.Pool, w.ID, nt.ID)
			a.Emit("workspaces.update", map[string]any{"id": w.ID})
		}
	}()
}

// MemoryStatus tells what the memory maintenance loop is doing and when it last and next runs.
type MemoryStatus struct {
	Step   string      `json:"step"`
	LastAt int64       `json:"last_at"`
	NextAt int64       `json:"next_at"`
	Jobs   []MemoryJob `json:"jobs"`
}

// MemoryJob is the last outcome of one of the memory loop's jobs, so a job that never does anything (or keeps
// failing) is visible instead of silent.
type MemoryJob struct {
	Name   string `json:"name"`
	LastAt int64  `json:"last_at"`
	Result string `json:"result"`
	Error  string `json:"error"`
	Runs   int    `json:"runs"`
	Acted  int64  `json:"acted_at"` // last time it actually changed something
}

func (a *App) MemoryStatus() MemoryStatus {
	st, _ := a.memStepV.Load().(string)
	a.memJobsMu.Lock()
	jobs := make([]MemoryJob, 0, len(a.memJobs))
	for _, name := range a.memJobOrder {
		jobs = append(jobs, *a.memJobs[name])
	}
	a.memJobsMu.Unlock()
	return MemoryStatus{Step: st, LastAt: a.memPassAt.Load(), NextAt: a.memNextAt.Load(), Jobs: jobs}
}

// memJob records the outcome of one job of the loop; acted says it changed something.
func (a *App) memJob(name, result string, acted bool, err error) {
	a.memJobsMu.Lock()
	defer a.memJobsMu.Unlock()
	if a.memJobs == nil {
		a.memJobs = map[string]*MemoryJob{}
	}
	j := a.memJobs[name]
	if j == nil {
		j = &MemoryJob{Name: name}
		a.memJobs[name] = j
		a.memJobOrder = append(a.memJobOrder, name)
	}
	j.LastAt, j.Result, j.Error = time.Now().Unix(), result, ""
	j.Runs++
	if err != nil {
		j.Error = err.Error()
	}
	if acted {
		j.Acted = j.LastAt
	}
}

// MemRunStart makes a maintenance job (memory synthesis/analysis/reflection and similar) visible in Active
// Agents / the Thinking Wall / "N agents working" — these call the LLM directly rather than through the
// agent engine, so without this they're invisible there even while real work (and real token spend) is
// happening. The run id is negative, so it can never collide with a real (positive) task/run id. Returns a
// function to call once with the outcome when the job finishes.
func (a *App) MemRunStart(title string) func(err error) {
	id := -time.Now().UnixNano()
	a.Emit("run.start", map[string]any{"run": id, "agent": "Memory", "kind": "job", "title": title})
	return func(err error) {
		status := "done"
		msg := ""
		if err != nil {
			status, msg = "failed", err.Error()
		}
		a.Emit("run.end", map[string]any{"run": id, "agent": "Memory", "status": status, "error": msg})
	}
}

func (a *App) memStage(step string) {
	a.memStepV.Store(step)
	a.Emit("memory.step", map[string]any{"step": step})
}

// housekeepLoop ticks the engine's housekeeping passes every ten minutes; each pass throttles itself to
// at most once a day, so most ticks return at once.
func (a *App) housekeepLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.Engine.Housekeep(ctx)
		}
	}
}

// kbLoop keeps the knowledge base current: due smart folders first (they may file new page
// stubs), then a rebuild pass over stale/due pages — a first pass shortly after boot, then every
// ten minutes.
func (a *App) kbLoop(ctx context.Context) {
	sweep := func() {
		if n := a.Ext.KB.ExpandDue(ctx); n > 0 {
			a.Logf("info", "kb", "expanded %d smart folder(s)", n)
		}
		if n := a.Ext.KB.RefreshDue(ctx); n > 0 {
			a.Logf("info", "kb", "rebuilt %d page(s)", n)
		}
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Minute):
	}
	sweep()
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}

func (a *App) memoryLoop(ctx context.Context) {
	for {
		cfg := settings.Load(ctx, a.Settings, settings.KeyMemory, settings.Memory{ProcessEvery: 300, RawBatch: 40, CrossCheck: true})
		if cfg.ProcessEvery < 30 {
			cfg.ProcessEvery = 300
		}
		a.memNextAt.Store(time.Now().Add(time.Duration(cfg.ProcessEvery) * time.Second).Unix())
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(cfg.ProcessEvery) * time.Second):
		case <-a.memNudge:
			// something new arrived: run soon (each job checks its own "after N" threshold), but let a burst of
			// facts/messages settle first so one pass covers it
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
			}
		}
		select { // a nudge that arrived during the wait is already covered by this pass
		case <-a.memNudge:
		default:
		}
		off := "switched off"
		a.memStage("digesting raw messages")
		n, err := a.Memory.ProcessMin(ctx, cfg.RawBatch, cfg.ProcessMin, false)
		if err != nil {
			a.Logf("warn", "memory", "raw processing failed: %v", err)
		} else if n > 0 {
			a.Logf("info", "memory", "distilled %d facts from raw messages", n)
		}
		a.memJob("digest raw messages", fmt.Sprintf("%d facts", n), n > 0, err)

		a.memStage("summarizing finished tasks")
		sn, serr := a.Engine.SummarizeDue(ctx, 5)
		if serr != nil {
			a.Logf("warn", "memory", "task summarization failed: %v", serr)
		} else if sn > 0 {
			a.Logf("info", "memory", "summarized %d finished task(s)", sn)
		}
		a.memJob("summarize tasks", fmt.Sprintf("%d tasks", sn), sn > 0, serr)

		a.memStage("merging banks")
		if cfg.AutoMergeOff {
			a.memJob("merge banks", off, false, nil)
		} else {
			merged := 0
			var merr error
			if n > 0 { // only worth asking the model right after new facts may have created new banks
				ms, err := a.Memory.AutoMergeBanks(ctx)
				if err != nil {
					a.Logf("warn", "memory", "bank auto-merge failed: %v", err)
					merr = err
				}
				for _, r := range ms {
					merged++
					a.Logf("info", "memory", "auto-merged into %s: %d facts, %d duplicates collapsed", r.Bank.Label(), r.Moved, r.Dropped)
				}
			}
			ms, err := a.Memory.DedupeBanks(ctx) // spelling variants of one bank name need no model and no new facts
			if err != nil {
				a.Logf("warn", "memory", "bank de-duplication failed: %v", err)
				merr = err
			}
			for _, r := range ms {
				merged++
				a.Logf("info", "memory", "merged same-name banks into %s: %d facts, %d duplicates collapsed", r.Bank.Label(), r.Moved, r.Dropped)
			}
			a.memJob("merge banks", fmt.Sprintf("%d merges", merged), merged > 0, merr)
		}

		// a conclusion whose premises were retired is repaired or retired by plain rules (Reflect only sees its own, and only if its model chooses to)
		hr, herr := a.Memory.HealConclusions(ctx)
		if herr != nil {
			a.Logf("warn", "memory", "stale conclusions: %v", herr)
		}
		if hr.Changes() > 0 {
			a.Logf("info", "memory", "%s", hr)
		}
		a.memJob("stale conclusions", fmt.Sprintf("%d swapped, %d dropped, %d retired", hr.Swapped, hr.Dropped, hr.Retired), hr.Changes() > 0, herr)

		a.memStage("reflecting")
		if cfg.ReflectOff {
			a.memJob("reflection", off, false, nil)
		} else {
			rs, err := a.Memory.ReflectDue(ctx, cfg.ReflectAfter, 2)
			if err != nil {
				a.Logf("warn", "memory", "reflection failed: %v", err)
			}
			ch := 0
			for _, r := range rs {
				ch += r.Changes()
				if r.Changes() > 0 {
					a.Logf("info", "memory", "reflection — %s", r)
				}
			}
			a.memJob("reflection", fmt.Sprintf("%d banks due, %d changes", len(rs), ch), ch > 0, err)
		}

		a.memStage("deep analysis")
		if cfg.AnalyzeOff {
			a.memJob("deep analysis", off, false, nil)
			a.memJob("mental models", off, false, nil)
		} else {
			rs, err := a.Memory.AnalyzeDue(ctx, cfg.AnalyzeAfter, 1)
			if err != nil {
				a.Logf("warn", "memory", "deep analysis failed: %v", err)
			}
			ch := 0
			for _, r := range rs {
				ch += r.Changes()
				if r.Changes() > 0 {
					a.Logf("info", "memory", "analysis — %s", r)
				}
			}
			a.memJob("deep analysis", fmt.Sprintf("%d banks due, %d changes", len(rs), ch), ch > 0, err)
			// per-bank analysis cannot see across banks: this pass compares new facts with the closest ones elsewhere
			cr, err := a.Memory.AnalyzeAcrossDue(ctx, 0)
			if err != nil {
				a.Logf("warn", "memory", "cross-bank analysis failed: %v", err)
			}
			if cr.Changes() > 0 {
				a.Logf("info", "memory", "%s", cr)
			}
			a.memJob("cross-bank analysis", fmt.Sprintf("%d pairs, %d changes", cr.Pairs, cr.Changes()), cr.Changes() > 0, err)
			// storing a fact only compares it with its nearest neighbours; this looks at every look-alike pair, once
			sw, err := a.Memory.Sweep(ctx, false)
			if err != nil {
				a.Logf("warn", "memory", "duplicate sweep failed: %v", err)
			}
			if sw.Changes() > 0 {
				a.Logf("info", "memory", "%s", sw)
			}
			a.memJob("duplicate sweep", fmt.Sprintf("%d pairs, %d merged", sw.Pairs, sw.Merged), sw.Changes() > 0, err)
			cw, cerr := a.Memory.SweepConclusions(ctx, false)
			if cerr != nil {
				a.Logf("warn", "memory", "conclusion sweep failed: %v", cerr)
			}
			a.memJob("conclusion sweep", fmt.Sprintf("%d pairs, %d merged", cw.Pairs, cw.Merged), cw.Changes() > 0, cerr)
			// neither storing nor the pair sweep ever shows a bank to the model as a whole; the cross-check
			// sends batches of unchecked facts from one bank together, so duplicates and complementary
			// fragments get folded even when they never looked alike enough to become a pair
			a.memStage("cross-checking")
			if cfg.CrossCheck {
				crs, err := a.Memory.CrossCheckRun(ctx, 3)
				if err != nil {
					a.Logf("warn", "memory", "cross-check failed: %v", err)
				}
				folded := 0
				for _, cr := range crs {
					folded += cr.Changes()
					if cr.Changes() > 0 {
						a.Logf("info", "memory", "%s", cr)
					}
				}
				a.memJob("cross-check", fmt.Sprintf("%d batches, %d facts folded", len(crs), folded), folded > 0, err)
			} else {
				a.memJob("cross-check", off, false, nil)
			}

			// the person model: how to work with the user, learned from their own messages and their
			// ratings of results. The pass keeps its own clock inside RefreshPersonModel — a profile
			// less than a day old is left alone; person.refresh forces it.
			a.memStage("refreshing the person model")
			pt, perr := a.Engine.RefreshPersonModel(ctx, false)
			if perr != nil {
				a.Logf("warn", "memory", "person model refresh failed: %v", perr)
			} else if pt != "" {
				a.Logf("info", "memory", "person model refreshed (%d characters)", len([]rune(pt)))
			}
			summary := "fresh"
			if pt != "" {
				summary = fmt.Sprintf("%d characters", len([]rune(pt)))
			}
			a.memJob("person model", summary, pt != "", perr)

			// dreaming: every extracted fact is checked ONCE against the very conversation it was
			// extracted from — receipts are filed so nothing is re-checked, a fact its own
			// transcript contradicts is corrected, and the verbatim pre-check resolves the rest for
			// free. Budgeted: at most DreamCalls model calls, at most every 12h (the memory loop
			// ticks every few minutes, so the pass keeps its own clock), and nothing at all when
			// there is nothing new to verify.
			type dst struct {
				LastAt time.Time `json:"last_at"`
			}
			a.memStage("dreaming")
			if cfg.DreamOff {
				a.memJob("dreaming", off, false, nil)
			} else if time.Since(settings.Load(ctx, a.Settings, "memory.dream", dst{}).LastAt) < 12*time.Hour {
				a.memJob("dreaming", "not due yet", false, nil)
			} else {
				dr, derr := a.Memory.Dream(ctx, cfg.DreamBatch, cfg.DreamCalls)
				if derr != nil {
					a.Logf("warn", "memory", "dreaming failed: %v", derr)
				} else if dr.Changes() > 0 {
					a.Logf("info", "memory", "%s", dr)
				}
				// the clock is set after the pass whether it went well or not: a broken pass must
				// not retry every few minutes — the budget is the point of the design
				_ = a.Settings.Set(ctx, "memory.dream", dst{LastAt: time.Now()})
				a.memJob("dreaming", fmt.Sprintf("%d fact(s), %d model call(s)", dr.Checked, dr.Calls), dr.Changes() > 0, derr)
			}

			if cfg.SynthOff {
				a.memJob("synthesis", off, false, nil)
			} else {
				a.memStage("synthesising")
				rs, err := a.Memory.SynthesizeDue(ctx, cfg.SynthAfter)
				if err != nil {
					a.Logf("warn", "memory", "synthesis failed: %v", err)
				}
				ch := 0
				for _, r := range rs {
					ch += r.Changes()
					if r.Changes() > 0 {
						a.Logf("info", "memory", "synthesis — %s", r)
					}
				}
				a.memJob("synthesis", fmt.Sprintf("%d changes", ch), ch > 0, err)
			}
			a.memStage("refreshing mental models") // models follow the analysis: they read its insights too
			ms, err := a.Memory.ModelsDue(ctx, 0, 2)
			if err != nil {
				a.Logf("warn", "memory", "mental model refresh failed: %v", err)
			}
			for _, m := range ms {
				a.Logf("info", "memory", "mental model refreshed — %s", m.Name)
			}
			a.memJob("mental models", fmt.Sprintf("%d refreshed", len(ms)), len(ms) > 0, err)
		}

		a.memStage("extracting entities")
		if cfg.EntitiesOff {
			a.memJob("entities", off, false, nil)
		} else {
			rs, err := a.Memory.EntitiesDue(ctx, cfg.EntitiesAfter, 2)
			if err != nil {
				a.Logf("warn", "memory", "entity extraction failed: %v", err)
			}
			cnt := 0
			for _, r := range rs {
				cnt += r.Entities + r.Relations + r.Merged
				if r.Entities+r.Relations+r.Merged > 0 {
					a.Logf("info", "memory", "entities — %s", r)
				}
			}
			a.memJob("entities", fmt.Sprintf("%d banks due, %d entities/relations", len(rs), cnt), cnt > 0, err)

			// global entity identity (identities.go): the deterministic link runs every pass —
			// no model, cheap; the model pass only runs when extraction produced something new,
			// mirroring how bank auto-merge is gated.
			linked, lerr := a.Memory.LinkGlobalEntities(ctx)
			if lerr != nil {
				a.Logf("warn", "memory", "entity identity linking failed: %v", lerr)
			}
			if linked > 0 {
				a.Logf("info", "memory", "entity identities — %d rows linked to cross-bank groups", linked)
			}
			if cnt > 0 {
				groups, gerr := a.Memory.AutoLinkIdentities(ctx)
				if gerr != nil {
					a.Logf("warn", "memory", "entity identity suggestion failed: %v", gerr)
				}
				for _, g := range groups {
					a.Logf("info", "memory", "entity identities — model linked group %v into one thing", []int64(g.IDs))
				}
			}
		}

		if cfg.BookmarksOff {
			a.memJob("bookmarks", off, false, nil)
		} else {
			a.memStage("bookmarking visited pages")
			n, err := a.HarvestBookmarks(ctx)
			if err != nil {
				a.Logf("warn", "memory", "bookmark harvest failed: %v", err)
			} else if n > 0 {
				a.Logf("info", "memory", "bookmarked %d page(s) the agents visited", n)
			}
			a.memJob("bookmarks", fmt.Sprintf("%d added", n), n > 0, err)
		}

		if cfg.VerifyOff {
			a.memJob("verification", off, false, nil)
		} else {
			n, err := a.VerifyMemory(ctx, nil, true)
			if err != nil {
				a.Logf("warn", "memory", "verification request failed: %v", err)
			} else if n > 0 {
				a.Logf("info", "memory", "asked an agent to verify %d unverified claim(s)", n)
			}
			a.memJob("verification", fmt.Sprintf("%d claims sent", n), n > 0, err)
		}

		if a.Ext.Ingest != nil {
			n, err := a.Ext.Ingest.Scan(ctx, !cfg.AutoIngestOff)
			if err != nil {
				a.Logf("warn", "memory", "inbox scan failed: %v", err)
			} else if n > 0 {
				a.Logf("info", "memory", "started learning from %d new document(s) in the inbox", n)
			}
			a.memJob("inbox documents", fmt.Sprintf("%d started, %d waiting for you", n, len(a.Ext.Ingest.Waiting())), n > 0, err)
		}
		made, derr := a.MemoryDigest(ctx, cfg, false)
		if derr != nil {
			a.Logf("warn", "memory", "memory digest failed: %v", derr)
		} else if made {
			a.Logf("info", "memory", "memory digest briefing written")
		}
		if cfg.DigestOff {
			a.memJob("digest briefing", off, false, nil)
		} else {
			a.memJob("digest briefing", map[bool]string{true: "written", false: "not due"}[made], made, derr)
		}
		a.memPassAt.Store(time.Now().Unix())
		a.memStage("")
	}
}

// Close stops workers and closes the database, reporting each step (see BeginShutdown).
func (a *App) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.startupStage("Stopping workers", "")
	if a.cancel != nil {
		a.cancel()
	}
	a.startupStage("Stopping extensions", "browser, MCP servers")
	a.stopExtensions()
	if a.DB != nil {
		// the asks still pending die with the process unless they are parked first: every one
		// becomes durable here, BEFORE the database they must be written to closes — a restart
		// must never again leave a running task with its question gone and nowhere to answer
		// (the workers' contexts above are already cancelled, so the pass runs on its own)
		a.startupStage("Parking unanswered questions", "")
		a.parkAsks()
		a.startupStage("Closing the database", "waiting for running queries to finish")
		a.DB.Close()
	}
	a.ready.Store(false)
}

// parkAsks is the stop-time reconcile pass (Engine.ReconcileOnStop): each still-pending ask is
// converted into state the next boot can serve — a task parks in waiting_input carrying its
// question, a chat-born question without one leaves a visible note in its conversation. The app's
// own context is dead by now (the workers were cancelled), so it runs on a fresh one.
func (a *App) parkAsks() {
	if a.Engine == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n, err := a.Engine.ReconcileOnStop(ctx)
	if err != nil {
		a.Logf("warn", "asks", "could not park the pending asks before stopping: %v", err)
		return
	}
	if n > 0 {
		a.Logf("info", "asks", "parked %d unanswered ask(s) before stopping", n)
	}
}

func trimText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
