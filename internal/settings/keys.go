package settings

// Well-known keys and their value shapes. Every one of these is editable in the UI.

const (
	KeyGeneral       = "general"
	KeyModelRoles    = "models.roles"
	KeyContext       = "context"
	KeyWeb           = "web"
	KeyTelegram      = "telegram"
	KeyObsidian      = "obsidian"
	KeyMacOS         = "macos"
	KeyBrowser       = "browser"
	KeyAutonomy      = "autonomy"
	KeyModelActions  = "model_actions"
	KeyModelChecks   = "model_checks"
	KeyHeartbeat     = "heartbeat"
	KeyReview        = "review"
	KeyStandup       = "standup"
	KeyCharter       = "charter"
	KeyOnboarding    = "onboarding"
	KeyMemory        = "memory"
	KeyRuntime       = "runtime"
	KeyElevenLabs    = "elevenlabs"
	KeyGuardrails    = "guardrails"
	KeySynology      = "synology"
	KeyJackett       = "jackett"
	KeyRutracker     = "rutracker"
	KeyFlaresolverr  = "flaresolverr"
	KeyACF           = "acf"
	KeyDownloadWatch = "download_watch"
	KeyPersonality   = "personality"
	KeyOpds          = "opds"
	KeyLastfm        = "lastfm"
	KeySubtasks      = "subtasks"
	KeyDiscord       = "discord"
	KeyExec          = "exec"
	KeyReranker      = "reranker"
)

// Reranker is a cross-encoder endpoint for two-stage search (see internal/rerank). Empty URL keeps
// reranking off — every search that would use it simply keeps its recall-stage order.
type Reranker struct {
	URL   string `json:"url"`   // full endpoint, e.g. http://localhost:8080/rerank (TEI) or a hosted /v1/rerank
	Key   string `json:"key"`   // bearer token when the endpoint needs one
	Model string `json:"model"` // model name the endpoint expects ("" = its default)
}

type General struct {
	UserName string `json:"user_name"`
	Timezone string `json:"timezone"` // IANA, empty → system
	Language string `json:"language"` // preferred reply language, free text
	Locale   string `json:"locale"`
	// PlannerOff turns off the advisory classification and plan card for chat messages;
	// RoutingOff keeps messages in the chat they were typed in instead of taking them to the chat of the project they are about.
	PlannerOff  bool `json:"planner_off"`
	RoutingOff  bool `json:"routing_off"`
	DeferredMCP bool `json:"deferred_mcp"` // reveal assigned MCP schemas on request
	// ChatHousekeepingOff stops the daily pass that suggests merging, splitting, archiving and re-titling chats (empty chats are still removed).
	ChatHousekeepingOff bool `json:"chat_housekeeping_off"`
}

// Heartbeat is the user's standing checklist, looked through quietly every so often (see internal/scheduler/heartbeat.go).
type Heartbeat struct {
	Enabled   bool   `json:"enabled"`
	EveryMin  int    `json:"every_min"` // 15 | 30 | 60 | 120 | 360; 0 → 30
	Agent     string `json:"agent"`     // who works through the checklist; "" → Atlas
	Checklist string `json:"checklist"` // free text, one item per line
}

// ModelActions lets the user re-assign which model a behind-the-scenes action uses: id → "main" (the chat model) or "aux" (the fast
// model); an action with no entry uses its default (see llm.Actions).
type ModelActions struct {
	Choice map[string]string `json:"choice"`
}

// ModelRoles maps roles to a model or model-list name.
type ModelRoles struct {
	Chat      string `json:"chat"`      // default agent model
	Fast      string `json:"fast"`      // cheap tasks: summaries, extraction, tool selection
	Embedding string `json:"embedding"` // embedding model
}

type Context struct {
	CompactAt float64 `json:"compact_at"` // fraction of the window that triggers compaction
	Target    float64 `json:"target"`     // fraction to compact down to
}

type Web struct {
	SearchOrder     []string `json:"search_order"` // provider ids in fallback order
	TavilyKey       string   `json:"tavily_key"`
	YandexKey       string   `json:"yandex_key"`
	YandexFolder    string   `json:"yandex_folder"`
	YandexRegion    string   `json:"yandex_region"`
	AnySearchKey    string   `json:"anysearch_key"`
	AnySearchURL    string   `json:"anysearch_url"`
	FlareSolverrURL string   `json:"flaresolverr_url"`
	TranslateKey    string   `json:"translate_key"` // Google Cloud Translation API key
	UserAgent       string   `json:"user_agent"`
	AllowPrivate    bool     `json:"allow_private"`   // let web tools reach localhost/LAN addresses
	GuardOff        bool     `json:"guard_off"`       // do not clean and check search queries before they are sent
	GuardModelOff   bool     `json:"guard_model_off"` // do not ask the model about each search (the rule-based cleaning, repeat and budget checks stay)
}

type Telegram struct {
	Enabled  bool   `json:"enabled"`
	Token    string `json:"token"`
	OwnerID  int64  `json:"owner_id"`  // the single allowed user
	GroupID  int64  `json:"group_id"`  // forum supergroup for topics
	PairCode string `json:"pair_code"` // one-time code to bind the owner
	// PairExpires is when the pairing code stops working (unix seconds); zero means expired.
	PairExpires int64  `json:"pair_expires"`
	BotName     string `json:"bot_name"`
	// MirrorNotices sends agent notices (background results, briefings) to the DM as well as the UI.
	MirrorNotices bool `json:"mirror_notices"`
	// Interims pushes the agent's progress lines to the phone while it works (throttled), instead
	// of going quiet until the final answer. Off restores the old silent behavior.
	Interims bool `json:"interims"`
}

type Obsidian struct {
	VaultPath string `json:"vault_path"`
}

type MacOS struct {
	Notifications bool   `json:"notifications"`
	Sound         string `json:"sound"`
}

type Browser struct {
	Headless  bool   `json:"headless"`
	RemoteURL string `json:"remote_url"` // ws:// or http:// DevTools endpoint of a running Chrome
	ChromeBin string `json:"chrome_bin"`
}

type Autonomy struct {
	Enabled      bool `json:"enabled"`
	DreamEnabled bool `json:"dream_enabled"`
	AutoEvolve   bool `json:"auto_evolve"` // apply soul proposals without review
	// HireLimit is how many agents other agents may hire per week (each starts on probation); 0 forbids it.
	HireLimit int `json:"hire_limit"`
	// PromiseReview: after an autonomous run (cron, standing intent) a reviewer checks that what the agent said it did, or would
	// do, really happened. "" or "fix" (the default): tell the user and ask the agent once to make it real; "report": only tell
	// the user (and list it in Today); "off": no review.
	PromiseReview string `json:"promise_review"`
	// NoticeFilter: what an autonomous run (cron, standing intent) may tell the user. "smart" (the default): the agent is asked to
	// stay silent (NO_REPLY) when its condition is not met, a stray NO_REPLY anywhere in a message silences it, and a cheap
	// check drops messages that merely say nothing was found or nothing changed. "all": every reply is delivered as before.
	NoticeFilter string `json:"notice_filter"`
	// RoutineModel: which model runs cron and standing-intent jobs (checking listings, polling pages…). "" or "fast" (the default):
	// the small, cheap fast model, which may call the core_escalate tool to ask the main model when it is unsure; "main": the main
	// chat model like any other task; or the name of a specific model. An agent whose profile pins a model keeps it.
	RoutineModel string `json:"routine_model"`
	// RunbooksOff stops the learning of runbooks (the default is on: a routine job runs on the main model until it has succeeded
	// twice, the main model writes down how, and the small model follows that from then on, going back to the main model when it
	// fails). AuditOneIn: how often the main model silently re-checks a small-model run: one in N (0 → 8, negative → never).
	// EvolveMode / JobsMode are the autonomy dial for changes atlas proposes to itself: agents' souls, tools and traits (EvolveMode) and
	// the scheduled jobs (JobsMode: merging near-duplicates, rewriting one that keeps failing). "" or "safe": every change waits for
	// you; "guarded": small, low-risk changes are applied and watched (and rolled back if results get worse), the rest wait;
	// "armed": every change is applied, watched, and undoable. The older AutoEvolve switch means armed for EvolveMode.
	EvolveMode  string `json:"evolve_mode"`
	JobsMode    string `json:"jobs_mode"`
	RunbooksOff bool   `json:"runbooks_off"`
	AuditOneIn  int    `json:"audit_one_in"`
}

// DialLevel normalises a dial setting to safe | guarded | armed.
func DialLevel(mode string) string {
	switch mode {
	case "guarded", "armed":
		return mode
	}
	return "safe"
}

// EvolveLevel is the effective dial for agent evolution.
func (a Autonomy) EvolveLevel() string {
	if a.EvolveMode == "" && a.AutoEvolve {
		return "armed"
	}
	return DialLevel(a.EvolveMode)
}

// JobsLevel is the effective dial for scheduled-job changes.
func (a Autonomy) JobsLevel() string { return DialLevel(a.JobsMode) }

// AuditEvery is the effective sampling rate: 0 means never.
func (a Autonomy) AuditEvery() int {
	switch {
	case a.AuditOneIn < 0:
		return 0
	case a.AuditOneIn == 0:
		return 8
	}
	return a.AuditOneIn
}

// Review is the four-eyes setting: with Enabled, a tool call that would ask the user for approval is first judged by the main
// model, which approves what clearly follows from the request, refuses what clearly does not and leaves the rest to the user.
// Untrusted content in the turn, and tools that send, delete or pay, always go to the user (see agent/review.go).
type Review struct {
	Enabled   bool     `json:"enabled"`
	AlwaysAsk []string `json:"always_ask"` // extra tool names that always go to the user
}

// Standup is the weekly digest of what the team did. Off turns it off; Weekday is 0 (Sunday) to 6, Hour 0-23 in the user's time zone.
type Standup struct {
	Off     bool `json:"off"`
	Weekday int  `json:"weekday"`
	Hour    int  `json:"hour"`
}

// RoutineModelRef is the model reference for routine jobs, or "" to leave the agent's own choice alone.
func (a Autonomy) RoutineModelRef() string {
	switch a.RoutineModel {
	case "", "fast":
		return "role:fast"
	case "main":
		return ""
	}
	return a.RoutineModel
}

// QuietNotices reports whether autonomous replies are filtered (the default).
func (a Autonomy) QuietNotices() bool { return a.NoticeFilter != "all" }

func DefaultAutonomy() Autonomy { return Autonomy{HireLimit: 3} }

// PromiseReviewMode is the effective promise-review setting: fix | report | off.
func (a Autonomy) PromiseReviewMode() string {
	switch a.PromiseReview {
	case "off", "report":
		return a.PromiseReview
	}
	return "fix"
}

type Memory struct {
	ProcessEvery int `json:"process_every_s"` // raw → facts cadence
	RawBatch     int `json:"raw_batch"`
	// Reflection turns facts into conclusions (see memory.Reflect): after ReflectAfter new facts in a bank
	// (0 = the default of 8) unless ReflectOff.
	ReflectOff   bool `json:"reflect_off"`
	ReflectAfter int  `json:"reflect_after"`
	// AutoMergeOff disables merging project/domain banks the model judges to be the same topic (see
	// memory.AutoMergeBanks), run after distillation creates new facts.
	AutoMergeOff bool `json:"auto_merge_off"`
	// Hints is free text from the user, shown to the model whenever memory distils, reflects or extracts
	// entities ("I am Danil; agent names are not people", "treat X as a project, not a person"…).
	Hints string `json:"hints"`
	// ProcessMin is how many raw messages must be waiting before a digest pass runs on its own (0 = the default
	// of 6); a smaller backlog is still digested once its oldest message is 20 minutes old.
	ProcessMin int `json:"process_min"`
	// Entity extraction (people, products, places… and their relations) runs on its own after EntitiesAfter new
	// facts in a bank (0 = the default of 8) unless EntitiesOff.
	EntitiesOff   bool `json:"entities_off"`
	EntitiesAfter int  `json:"entities_after"`
	// Deep analysis (memory.Analyze: patterns, hypotheses, trends, contradictions, duplicates, profile card) runs
	// on its own after AnalyzeAfter new facts in a bank (0 = the default of 12) unless AnalyzeOff.
	// BookmarksOff stops the memory jobs from bookmarking pages the agents fetched (see harvest.Bookmarks).
	BookmarksOff bool `json:"bookmarks_off"`
	// DigestOff / DigestDays: a briefing that sums up what memory learned, worked out and doubts, every DigestDays
	// days (0 = 7).
	// VerifyOff stops the memory loop from sending an agent to check unverified web facts and hypotheses.
	VerifyOff bool `json:"verify_off"`
	// AutoIngestOff stops new files in the inbox from being learned automatically (see ingest.Scan).
	AutoIngestOff bool `json:"auto_ingest_off"`
	DigestOff     bool `json:"digest_off"`
	DigestDays    int  `json:"digest_days"`
	AnalyzeOff    bool `json:"analyze_off"`
	AnalyzeAfter  int  `json:"analyze_after"`
	// Synthesis (memory.Synthesize) reads the analysis output across all banks and derives level-2 syntheses and
	// level-3 principles once SynthAfter new lower-level items exist (0 = 6) unless SynthOff.
	SynthOff   bool `json:"synth_off"`
	SynthAfter int  `json:"synth_after"`
	// Cross-check (memory.CrossCheckRun): whole batches of one bank's unchecked facts go to the model
	// together — full duplicates are retired and complementary fragments merged into one enriched fact —
	// batch after resumable batch. On by default; a settings blob saved before this field existed reads
	// false, so the Settings page pre-checks the switch. CrossCheckBatch is how many facts one batch holds
	// (0 = 24, clamped to 8-60).
	CrossCheck      bool `json:"cross_check"`
	CrossCheckBatch int  `json:"cross_check_batch"`
	// Dreaming (memory.Dream) verifies each extracted fact ONCE against the transcript of the task
	// that stored it: a receipt is filed, a fact its own transcript contradicts is corrected, and
	// an absent one is only noted — dreaming never deletes. It runs at most every 12h, spends at
	// most DreamCalls model calls a pass and nothing at all when there is nothing new to verify.
	// DreamBatch is facts per model call (0 = 12), DreamCalls the hard cap (0 = 4).
	DreamOff   bool `json:"dream_off"`
	DreamBatch int  `json:"dream_batch"`
	DreamCalls int  `json:"dream_calls"`
}

type Onboarding struct {
	Done  bool   `json:"done"`
	Hints string `json:"hints"`
}

// Runtime tunes how hard atlas drives the model server.
type Runtime struct {
	LLMConcurrency int `json:"llm_concurrency"` // simultaneous model calls across all agents (local models like 1–2)
	// KeepAwakeOff lets the Mac go to sleep while agents are working. By default (macOS) atlas holds a `caffeinate`
	// assertion while any run is active: a sleeping laptop froze one task for almost two hours mid-run.
	KeepAwakeOff bool `json:"keep_awake_off"`
}

func DefaultRuntime() Runtime { return Runtime{LLMConcurrency: 4} }

// Guardrails tunes the loop detector (internal/agent's loopGuard) and the extra iteration budget
// autonomous (cron/intent-fired) runs get — see runner.go. Defaults match the values that shipped
// hardcoded before these became configurable, so leaving this unset changes nothing.
type Guardrails struct {
	// ToolRepeatWarn/ToolRepeatAbort: an identical tool call (same name + arguments) warns the model after
	// this many repeats within its recent history, and hard-aborts the run after this many.
	ToolRepeatWarn  int `json:"tool_repeat_warn"`
	ToolRepeatAbort int `json:"tool_repeat_abort"`
	// TextRepeatAbort: a would-be-final answer caught stuck regenerating the same phrase aborts the run
	// after this many occurrences (lower than the tool threshold — regenerating a whole response is far
	// more expensive than retrying one call).
	TextRepeatAbort int `json:"text_repeat_abort"`
	// AutonomousBoostPct/AutonomousMaxIterations: a cron- or intent-fired run gets its agent's own
	// MaxIterations increased by this percentage (nobody is watching to ask for more time), capped here.
	AutonomousBoostPct      int `json:"autonomous_boost_pct"`
	AutonomousMaxIterations int `json:"autonomous_max_iterations"`
	// ChatMaxIterations overrides the agent's own MaxIterations for interactive chat turns (the
	// budget a message you type runs on). 0 keeps the built-in default. Chores in the Background
	// chat and unattended tasks always keep at least their own floor, whatever this says.
	ChatMaxIterations int `json:"chat_max_iterations"`
	// ToolFailWarn / ToolFailBlock: a tool that keeps failing inside one run (any arguments) is called out to the model
	// after this many failures since its last success, and refused for the rest of the run after ToolFailBlock, so the
	// agent reports the problem instead of burning its budget on variations.
	ToolFailWarn  int `json:"tool_fail_warn"`
	ToolFailBlock int `json:"tool_fail_block"`
	// ToolStreakWarn: a READ tool called this many times in the recent window (different arguments each time)
	// draws a loop-guard note — the model rephrasing a search at memory instead of using what it returned.
	// Writes are exempt: producing state is progress. 0 keeps the default (4).
	ToolStreakWarn int `json:"tool_streak_warn"`
	// MaxExtensions: how many times a run that reached its iteration budget while still making visible progress (its
	// recent tool calls all new, no tool failing repeatedly, no repeated output) is given more room, 50% of its
	// budget each time. Nobody can guess the right budget up front; a loop is cut off by the loop guard instead.
	// 0 turns it off.
	MaxExtensions int `json:"max_extensions"`
	// TaskTokenWarn / TaskTokenMax: how many tokens one background run may READ in all (every turn re-reads the whole context, so a long
	// run adds up fast: one runaway search task read 1.5 million). At the first the agent is told to wrap up; at the second the run is
	// stopped with what it has. Chats with the user are not limited. 0 turns a limit off.
	TaskTokenWarn int `json:"task_token_warn"`
	TaskTokenMax  int `json:"task_token_max"`
	// StallOff / StallMin: notify when a running task (and everything it delegated) shows no sign of life — no model
	// call, tool call or tokens — for StallMin minutes.
	StallOff bool `json:"stall_off"`
	StallMin int  `json:"stall_min"`
	// AutoRetryOff stops the engine from analysing a run that exhausted its budget and retrying it once with a
	// rewritten instruction (see agent/recover.go).
	AutoRetryOff bool `json:"auto_retry_off"`
	// CodeReviewOff stops finished coding tasks from being verified and reviewed automatically (see app.reviewWorkspaces).
	CodeReviewOff bool `json:"code_review_off"`
}

func DefaultGuardrails() Guardrails {
	return Guardrails{ToolRepeatWarn: 3, ToolRepeatAbort: 5, TextRepeatAbort: 2, AutonomousBoostPct: 50, AutonomousMaxIterations: 60, ToolFailWarn: 3, ToolFailBlock: 6, ToolStreakWarn: 4, MaxExtensions: 2, StallMin: 20, TaskTokenWarn: 700000, TaskTokenMax: 1200000}
}

func DefaultContext() Context { return Context{CompactAt: 0.8, Target: 0.2} }

const (
	KeyRetention = "retention"
	KeyNotify    = "notifications"
)

// Retention sets how long logs and finished tasks are kept (0 = forever).
type Retention struct {
	LogsDays  int `json:"logs_days"`
	TasksDays int `json:"tasks_days"`
	// TaskStatuses picks which finished tasks the cleanup removes (done, failed, cancelled, partial).
	// Partial is off by default: those runs are resumable and often still need a decision.
	TaskStatuses []string `json:"task_statuses"`
}

func DefaultRetention() Retention {
	return Retention{LogsDays: 14, TasksDays: 30, TaskStatuses: []string{"done", "failed", "cancelled"}}
}

// NotifyKind controls one class of notification.
type NotifyKind struct {
	Show     bool `json:"show"`     // record it and show it in the UI
	External bool `json:"external"` // also push it to macOS / Telegram
}

type Notify struct {
	Cron       NotifyKind `json:"cron"`
	Intent     NotifyKind `json:"intent"`
	Ask        NotifyKind `json:"ask"`
	Error      NotifyKind `json:"error"`
	Proposal   NotifyKind `json:"proposal"`   // an agent proposes a change to another agent (Metis)
	Connection NotifyKind `json:"connection"` // a non-loopback client connects, or a connection is denied
}

func DefaultNotify() Notify {
	return Notify{Cron: NotifyKind{Show: true}, Intent: NotifyKind{Show: true, External: true}, Ask: NotifyKind{Show: true}, Error: NotifyKind{Show: true, External: true},
		Proposal: NotifyKind{Show: true, External: true}, Connection: NotifyKind{Show: true}}
}

// Of returns the preferences of a kind.
func (n Notify) Of(kind string) NotifyKind {
	switch kind {
	case "cron":
		return n.Cron
	case "intent":
		return n.Intent
	case "ask":
		return n.Ask
	case "error":
		return n.Error
	case "proposal":
		return n.Proposal
	case "connection":
		return n.Connection
	}
	return NotifyKind{Show: true}
}

// ElevenLabs configures voice, sound effects and image generation (elevenlabs.io).
type ElevenLabs struct {
	APIKey  string `json:"api_key"`
	VoiceID string `json:"voice_id"` // default voice for tts_speak; empty → the account's first voice
	ModelID string `json:"model_id"` // eleven_flash_v2_5 (0.5 credit/char), eleven_multilingual_v2 (1 credit/char)…
	// MonthlyCap is the most credits atlas may spend per billing cycle (0 = the plan's own limit). The free
	// plan is small; keep some for yourself.
	MonthlyCap int `json:"monthly_cap"`
	// ConfirmOver asks before speaking a text longer than this many characters, even when the tool is armed.
	ConfirmOver int    `json:"confirm_over"`
	ImageModel  string `json:"image_model"` // image_generate default; needs a Pro plan on ElevenLabs' side
}

func DefaultElevenLabs() ElevenLabs {
	return ElevenLabs{ModelID: "eleven_flash_v2_5", MonthlyCap: 8000, ConfirmOver: 600, ImageModel: "gemini-2.5-flash-image"}
}

// Synology configures the NAS: DownloadStation for torrents, FileStation for files.
type Synology struct {
	URL            string `json:"url"`     // e.g. https://192.168.88.2:5001
	Account        string `json:"account"` // DSM user; a service account without 2FA works best
	Password       string `json:"password"`
	Volume         string `json:"volume"`          // default volume when resolving share paths
	WebdavURL      string `json:"webdav_url"`      // optional; one-request fs_tree via PROPFIND when set
	InsecureTLS    bool   `json:"insecure_tls"`    // accept self-signed DSM certificates
	AllowPrivate   bool   `json:"allow_private"`   // LAN access without the SSRF netguard
	TimeoutSeconds int    `json:"timeout_seconds"` // per-request cap
}

func DefaultSynology() Synology {
	return Synology{Volume: "volume1", InsecureTLS: true, AllowPrivate: true, TimeoutSeconds: 30}
}

// Jackett configures the torrent indexer gateway.
type Jackett struct {
	URL                   string `json:"url"` // e.g. http://192.168.88.2:9117
	APIKey                string `json:"api_key"`
	TimeoutSeconds        int    `json:"timeout_seconds"`         // whole-search cap; 0 → 120
	IndexerTimeoutSeconds int    `json:"indexer_timeout_seconds"` // per-indexer fan-out cap; 0 → 20
	AllowPrivate          bool   `json:"allow_private"`           // LAN access without the SSRF netguard
}

func DefaultJackett() Jackett {
	return Jackett{AllowPrivate: true}
}

// Rutracker configures the rutracker.org torrent tracker client: it logs into
// the forum with the user account, searches, and turns a chosen torrent into a
// magnet. BaseURL may point at a mirror; empty means the site itself.
type Rutracker struct {
	BaseURL        string `json:"base_url"` // mirror root; empty → https://rutracker.org
	Username       string `json:"username"` // forum account
	Password       string `json:"password"`
	TimeoutSeconds int    `json:"timeout_seconds"` // per-request cap; 0 → 30
	AllowPrivate   bool   `json:"allow_private"`   // LAN mirror without the SSRF netguard
}

func DefaultRutracker() Rutracker { return Rutracker{} }

// FlareSolverr configures a self-hosted FlareSolverr instance (usually on the
// LAN) that passes Cloudflare and DDoS-Guard challenges on behalf of clients
// like the rutracker one. An empty URL keeps the integration off: challenges
// then surface as honest errors instead of a silent workaround. The type name
// keeps its official capitalization; the lowercase package that speaks its
// protocol is internal/integrations/flaresolverr, so the two do not collide.
type FlareSolverr struct {
	URL            string `json:"url"`             // e.g. http://127.0.0.1:8191; empty = not used
	TimeoutSeconds int    `json:"timeout_seconds"` // 0 → 60; passed to FlareSolverr as maxTimeout ms
	AllowPrivate   bool   `json:"allow_private"`   // it is a LAN service; the SSRF netguard exempts it when true
}

func DefaultFlaresolverr() FlareSolverr { return FlareSolverr{AllowPrivate: true} }

// ACF configures the built-in acf solver (internal/integrations/acf): an
// in-process Cloudflare-style challenge solver — embedded goja JS first, a
// real Chrome over DevTools and an OpenAI-compatible LLM as backup — that the
// web fetch ladder reaches for when a page answers like a wall. Cookies,
// cf_clearance tokens and solve attempts are kept in the atlas database (the
// acf Store implemented over the main PostgreSQL pool), so a cleared host is
// reused by every web_* tool until its clearance expires. On by default:
// goja needs nothing external, and the ladder only reaches for the solver
// when a wall is actually there.
type ACF struct {
	Disabled     bool     `json:"disabled"`      // take the solver out of the fetch ladder entirely
	Engines      []string `json:"engines"`       // goja, cdp, llm in order; empty = auto (goja → cdp → llm)
	UserAgent    string   `json:"user_agent"`    // empty = the web panel's user agent, else acf's default; the clearance is UA-bound
	ClearanceTTL int      `json:"clearance_ttl"` // seconds; 0 → 3600 (the fallback TTL when Set-Cookie carries no expiry)
	SolveTimeout int      `json:"solve_timeout"` // seconds; 0 → 45 (the goja engine's budget)
	CDPTimeout   int      `json:"cdp_timeout"`   // seconds; 0 → 40 (the cdp engine's budget)
	CDPURL       string   `json:"cdp_url"`       // DevTools endpoint for the cdp engine; empty = the browser panel's remote URL, else 127.0.0.1:9222
	LLMBaseURL   string   `json:"llm_url"`       // OpenAI-compatible base (…/v1) for the llm engine; empty = that engine off
	LLMModel     string   `json:"llm_model"`     // model name the llm engine asks for
	LLMKey       string   `json:"llm_key"`       // bearer key for the llm endpoint
}

// DownloadWatch configures the download watcher (the synology package's Watcher): poll Download
// Station for tasks that finished downloading, notify, and with MovesEnabled move each finished
// download to the destination of the first rule whose pattern matches its title. Moving is
// copy-then-delete — the original is removed only after the copy is confirmed — and files already
// at the destination are never overwritten. Everything is off by default: notifying requires
// Enabled, moving additionally requires MovesEnabled and a matching rule.
type DownloadWatch struct {
	Enabled         bool                `json:"enabled"`
	IntervalSeconds int                 `json:"interval_seconds"` // poll cadence; 0 → 300
	MovesEnabled    bool                `json:"moves_enabled"`
	Rules           []DownloadWatchRule `json:"rules"`
}

// DownloadWatchRule maps task titles containing Pattern (case-insensitive, anywhere in the title)
// to Destination, a shared-folder path on the NAS, e.g. "/media/tv". The first matching enabled
// rule wins.
type DownloadWatchRule struct {
	Pattern     string `json:"pattern"`
	Destination string `json:"destination"`
	Enabled     bool   `json:"enabled"`
}

func DefaultDownloadWatch() DownloadWatch {
	return DownloadWatch{IntervalSeconds: 300}
}

// Charter is "how we work here": the team's house rules, written by the user (and lessons promoted from experience), given to every agent.
type Charter struct {
	Text string `json:"text"`
}

// Personality is the product's presentation: the name it introduces itself by, graded
// response-style knobs and bounded freeform notes. The engine's internal agent id stays
// "Atlas" regardless — this is prompt-level only.
type Personality struct {
	Name   string            `json:"name"`   // display name, empty → Atlas
	Traits PersonalityTraits `json:"traits"` // graded response-style knobs; defaults render nothing
	Extra  string            `json:"extra"`  // freeform response notes, ≤256 bytes, given to the model verbatim
	Voice  string            `json:"voice"`  // legacy pre-traits freeform field; folded into Extra when read
}

// PersonalityTraits are the graded response-style axes the user tunes in Settings.
// Deliberately tiny fixed vocabularies; every non-default value compiles into one
// prompt directive (see Engine.soul), "balanced"/"neutral" and empty render nothing.
type PersonalityTraits struct {
	Detail     string `json:"detail,omitempty"`     // brief | balanced | thorough
	Humor      string `json:"humor,omitempty"`      // never | balanced | often
	Formality  string `json:"formality,omitempty"`  // casual | neutral | formal
	Initiative string `json:"initiative,omitempty"` // asked | balanced | proactive
}

// Opds configures an OPDS 1.x e-book catalog (a LAN Calibre, Calibre-Web, COPS or any
// Atom-based catalog), so the opds_* tools can search and browse the user's library.
type Opds struct {
	URL            string `json:"url"` // root feed URL, e.g. http://192.168.88.2:8080/opds
	Username       string `json:"username"`
	Password       string `json:"password"`
	InsecureTLS    bool   `json:"insecure_tls"`    // accept self-signed server certificates
	AllowPrivate   bool   `json:"allow_private"`   // LAN access without the SSRF netguard
	TimeoutSeconds int    `json:"timeout_seconds"` // per-request cap
}

func DefaultOpds() Opds {
	return Opds{AllowPrivate: true, TimeoutSeconds: 20}
}

// LastFM configures the music recall tools through Last.fm's public API. The field name
// matches the MCP toolbox module's api_key param, so an existing toolbox config entry
// copies over as-is.
type LastFM struct {
	APIKey string `json:"api_key"` // free key from last.fm/api
}

// Subtasks bounds the core_subtask tool: the one agent forking short-lived sub-runs of
// itself. No new agent is involved — a child is the same agent on the same queue,
// marked Depth>0 under its parent, invisible to the user-facing belts and failure
// notices (a failed sub-task is its parent's business).
type Subtasks struct {
	Enabled   bool `json:"enabled"`
	MaxPerRun int  `json:"max_per_run"` // core_subtask calls one run may fork (0 → the default)
	MaxDepth  int  `json:"max_depth"`   // how deep sub-runs may fork sub-runs (0 → the default; 1 → children cannot fork)
}

func DefaultSubtasks() Subtasks { return Subtasks{Enabled: true, MaxPerRun: 3, MaxDepth: 1} }
