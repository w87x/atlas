package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tasks"
	"atlas/internal/textutil"
	"atlas/internal/tools"
)

// RegisterTools installs the agent toolset.
func (e *Engine) RegisterTools(reg *tools.Registry) {
	reg.Register(
		e.toolAskUser(),
		e.toolSleep(),
		e.toolEscalate(),
		e.toolTaskStatus(),
		e.toolTaskTranscript(),
		e.toolNotify(),
		e.toolToolSearch(),
		e.toolResearch(),
		e.toolScratchRead(),
		e.toolScratchWrite(),
		e.toolScript(),
		e.toolchainCreate(),
	)
	// tool_pick is an opt-in experiment (General.tool_pick, default off): it only exists for
	// users who asked for it, so it must not grow the base schema — or the catalog it sends to
	// the fast model — for anyone else. Registration happens once at startup, where no request
	// context exists; the settings read is a single keyed lookup, so a background context is
	// the honest choice here, not a smell borrowed from request handling.
	if settings.Load(context.Background(), e.Settings, settings.KeyGeneral, settings.General{}).ToolPick {
		reg.Register(e.toolToolPick())
	}
	e.registerToolchains() // saved toolchains become real tools (see toolchain.go)
}

func (e *Engine) toolAskUser() *tools.Tool {
	return &tools.Tool{
		Name: "ask_user", Category: "agents", Base: true, Risk: tools.RiskRead,
		Description: "Ask the user when you really do not know what to do, or a real choice is theirs (never for things you can decide, look up or settle with a sensible default; check memory first). " +
			"Ask only when a wrong guess would waste real work or do harm — never to confirm the obvious or to hand a decision back that is yours. " +
			"The question appears in the user's main chat. Put all your open questions into one call. " +
			"Either one question (question + optional options), or a form of up to 4 questions in one go (questions): each is type single (pick one), multi (pick several) or text (free answer). " +
			"Offer 2–6 short options where the answers are predictable — put the recommended one first and add \" (Recommended)\"; an options entry may carry a one-line explanation after \" — \". " +
			"The user can always type something else instead. Blocks until answered; the reply lists each answer.",
		Params: tools.Obj("", tools.Str("question", "a single question (when not using questions)"), tools.StrList("options", "short choices for a single question"),
			tools.Bool("multiple", "for a single question: the user may pick several options"),
			tools.QuestionsProp("a form: 1–4 questions asked together")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Question  string       `json:"question"`
				Options   []string     `json:"options"`
				Multiple  bool         `json:"multiple"`
				Questions []tools.QRaw `json:"questions"`
			}](raw)
			if err != nil {
				return "", err
			}
			items := tools.QItems(a.Questions)
			if len(items) == 0 {
				o := tools.QOptions(a.Options)
				if strings.TrimSpace(a.Question) == "" {
					return "", errors.New(`ask_user needs a question: call it as {"question":"…","options":["…","…"]} (or "questions" for a short form)`)
				}
				items = []tools.QItem{{Text: strings.TrimSpace(a.Question), Kind: tools.QKind("", o, a.Multiple), Options: o}}
			}
			q := tools.Question{Kind: "clarify", Items: items}
			if len(items) == 1 {
				q.Text = items[0].Text
				if items[0].Kind == "single" { // plain channels (Telegram) show these as buttons
					for _, o := range items[0].Options {
						q.Options = append(q.Options, strings.TrimSpace(strings.SplitN(o, " — ", 2)[0]))
					}
				}
			} else {
				var sb strings.Builder
				for i, it := range items {
					fmt.Fprintf(&sb, "%d. %s", i+1, it.Text)
					if len(it.Options) > 0 {
						fmt.Fprintf(&sb, " (%s)", strings.Join(it.Options, " / "))
					}
					sb.WriteString("\n")
				}
				q.Text = strings.TrimSpace(sb.String()) + "\n(answer each, one per line)"
			}
			ans, err := env.Ask(ctx, q)
			if err != nil {
				return "", err
			}
			return "User answered: " + ans, nil
		},
	}
}

// Sleep limits: a wait up to inlineSleepMax simply blocks the run; a longer one in a background task ends the run and the task
// is resumed later, so no goroutine, model context or connection is held for hours.
const (
	inlineSleepMax      = 10 * time.Minute
	interactiveSleepMax = 2 * time.Minute
	suspendSleepMax     = 24 * time.Hour
)

func (e *Engine) toolSleep() *tools.Tool {
	return &tools.Tool{
		Name: "sleep", Category: "agents", Base: true, Risk: tools.RiskRead, Timeout: inlineSleepMax + time.Minute,
		Description: "Wait for a while, then continue the same task — use it when something needs time (a download or a build to finish, a page to update, a rate limit to pass) instead of polling in a loop or giving up. " +
			"Say why you are waiting. Never claim you \"will do it later\": nothing happens later unless you do it, sleep for it here, or set up a watch or a cron that will. " +
			"Pick the interval from what you saw — soon when a change is imminent, slack when it is far — and never chain such hops past a week; " +
			"if a tracker alert, watch or event-triggered cron already covers the thing, use it and do not poll. " +
			"Up to 10 minutes it just pauses; in a background task (cron, watch, standing task) you may sleep much longer (up to 24 hours): the task is put aside and resumed with everything you know. " +
			"In a chat turn the wait is capped (2 minutes) — then finish with what you have, or schedule the follow-up (a watch or a cron) instead.",
		Params: tools.Obj("seconds", tools.Int("seconds", "how long to sleep, in seconds"), tools.Str("reason", "what you are waiting for")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Seconds int    `json:"seconds"`
				Reason  string `json:"reason"`
			}](raw)
			if err != nil {
				return "", err
			}
			d := time.Duration(a.Seconds) * time.Second
			if d < time.Second {
				d = time.Second
			}
			reason := strings.TrimSpace(a.Reason)
			if reason == "" {
				reason = "waiting"
			}
			limit := inlineSleepMax
			if env != nil && env.Channel != "" && env.TaskID == 0 { // a chat turn
				limit = interactiveSleepMax
			}
			if d > limit && env != nil && env.CanSuspend {
				d = min(d, suspendSleepMax)
				return "", &tools.Sleep{Until: time.Now().Add(d), Reason: reason}
			}
			note := ""
			if d > limit {
				d = limit
				note = fmt.Sprintf(" (capped at %s here: a wait this long is only possible in a background task)", limit)
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			return fmt.Sprintf("Slept %s (%s)%s. Continue.", d.Round(time.Second), reason, note), nil
		},
	}
}

var (
	escalateMu  sync.Mutex
	escalateUse = map[int64]int{}
)

const maxEscalationsPerTask = 4

// toolEscalate lets a routine job running on the small model ask the main model one self-contained question.
func (e *Engine) toolEscalate() *tools.Tool {
	return &tools.Tool{
		Name: "escalate", Category: "agents", Base: true, Risk: tools.RiskRead, Timeout: 5 * time.Minute,
		Description: "Ask the stronger main model one question when you — a small model doing routine work — are genuinely unsure: how to read a page, whether something matches, what to conclude. " +
			"Put everything it needs in 'details' (it sees nothing else: paste the relevant page text or listing). It answers once; use its answer, do not argue with it. A few times per task at most, only when needed.",
		Params: tools.Obj("question", tools.Str("question", "the one thing you need decided"), tools.Str("details", "all the material it needs: excerpts, listings, your reasoning so far")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ Question, Details string }](raw)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(a.Question) == "" {
				return "", errors.New("say what you need decided")
			}
			if env != nil && env.TaskID != 0 {
				if t, terr := e.Tasks.Get(ctx, env.TaskID); terr == nil && e.routineModelRef(ctx, t) == "" {
					return "You are already running on the main model: decide this yourself.", nil
				}
			}
			escalateMu.Lock()
			key := int64(0)
			if env != nil {
				key = env.TaskID
			}
			if key != 0 && escalateUse[key] >= maxEscalationsPerTask {
				escalateMu.Unlock()
				return "", fmt.Errorf("you have already escalated %d times in this task: decide with what you have", maxEscalationsPerTask)
			}
			escalateUse[key]++
			escalateMu.Unlock()
			out, err := e.LLM.Complete(ctx, e.LLM.ActionRef(ctx, "escalate", "chat"), "You are the senior model helping a smaller assistant that does routine background work. Answer the question directly and concisely, using only the material given; say plainly if it is not enough to decide.", "QUESTION:\n"+a.Question+"\n\nDETAILS:\n"+textutil.Brief(a.Details, 12000), false)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(out), nil
		},
	}
}

func (e *Engine) toolTaskStatus() *tools.Tool {
	return &tools.Tool{
		Name: "task_status", Category: "agents", Risk: tools.RiskRead,
		Description: "Look up a task by id: status, result or error.",
		Params:      tools.Obj("id", tools.Int("id", "task id")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ ID int64 }](raw)
			if err != nil {
				return "", err
			}
			t, err := e.Tasks.Get(ctx, a.ID)
			if err != nil {
				return "", err
			}
			return formatTaskResult(t), nil
		},
	}
}

// toolTaskTranscript reads back the full step-by-step record of a finished task — every tool call, its
// result, and the reasoning in between — not just the final answer task_status gives; it is what a saved
// skill is distilled from.
func (e *Engine) toolTaskTranscript() *tools.Tool {
	return &tools.Tool{
		Name: "task_transcript", Category: "agents", Risk: tools.RiskRead,
		Description: "Full step-by-step transcript of a task: every message, tool call and result, not just the final answer. Use this to see exactly how a finished task was actually done.",
		Params:      tools.Obj("id", tools.Int("id", "task id")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ ID int64 }](raw)
			if err != nil {
				return "", err
			}
			_, text, _, tainted, err := e.transcript(ctx, a.ID)
			if err != nil {
				return "", err
			}
			if tainted && env.Taint != nil { // untrusted content shaped how this task went; a skill built from it inherits that
				env.Taint()
			}
			return text, nil
		},
	}
}

func formatTaskResult(t tasks.Task) string {
	switch t.Status {
	case tasks.Done:
		return fmt.Sprintf("## Task #%d [%s]\n%s", t.ID, t.ToAgent, strings.TrimSpace(t.Result))
	case tasks.WaitingInput:
		return fmt.Sprintf("## Task #%d [%s — needs input]\nQuestion: %s\n(Answer it if you can, else use ask_user; the task can then be resumed.)", t.ID, t.ToAgent, t.Question)
	case tasks.Partial:
		return fmt.Sprintf("## Task #%d [%s — partial: %s]\n%s\n(This ran out of budget before finishing.)", t.ID, t.ToAgent, t.Error, strings.TrimSpace(t.Result))
	default:
		out := fmt.Sprintf("## Task #%d [%s: %s]\n%s", t.ID, t.ToAgent, t.Status, t.Error)
		if t.Status == tasks.Failed && strings.TrimSpace(t.Result) != "" {
			out += "\nLast report:\n" + textutil.Brief(strings.TrimSpace(t.Result), 1200)
		}
		return out
	}
}

var notifyMu sync.Mutex
var notifyLog = map[string][]time.Time{}

func (e *Engine) toolNotify() *tools.Tool {
	return &tools.Tool{
		Name: "notify_user", Category: "agents", Risk: tools.RiskWrite, Auto: true,
		Description: "Proactively send the user a message outside the normal reply flow (result of a background job, something they asked to be told about). " +
			"Optionally route it to a named Telegram topic so the main chat stays clean; if the user replies there, that topic's context is used. Rate-limited. The result states where the message really went; if it says it was not delivered or went elsewhere, tell the user so instead of claiming success.",
		Params: tools.Obj("text",
			tools.Str("text", "the message"),
			tools.Str("topic", "optional Telegram topic name to route to (created on demand)"),
			tools.Enum("level", "importance", "info", "attention", "warning", "error")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ Text, Topic, Level string }](raw)
			if err != nil {
				return "", err
			}
			notifyMu.Lock()
			now := time.Now()
			var keep []time.Time
			for _, t := range notifyLog[env.Agent] {
				if now.Sub(t) < time.Hour {
					keep = append(keep, t)
				}
			}
			if len(keep) >= 12 {
				notifyMu.Unlock()
				return "", errors.New("notification rate limit reached (12/hour); batch your messages")
			}
			notifyLog[env.Agent] = append(keep, now)
			notifyMu.Unlock()
			if a.Level == "" {
				a.Level = "info"
			}
			// inside a cron / standing-intent job a progress message must not bloat the messenger either: only news gets through
			if env != nil && env.TaskID != 0 {
				if root, ok := e.autonomousRoot(ctx, env.TaskID); ok && settings.Load(ctx, e.Settings, settings.KeyAutonomy, settings.DefaultAutonomy()).QuietNotices() {
					if silentReply(a.Text) {
						return "Not sent: you chose silence (NO_REPLY). Stay silent when there is nothing to tell.", nil
					}
					if a.Level == "info" && !e.worthTelling(ctx, root, a.Text) {
						return "Not sent: it only says that nothing was found or nothing changed. Tell the user only about news; progress and status stay in your final reply (or NO_REPLY).", nil
					}
				}
			}
			return e.NotifyReport(ctx, Notice{Agent: env.Agent, Text: a.Text, Level: a.Level, Topic: a.Topic, SkipWebChat: a.Topic != ""}), nil
		},
	}
}

func (e *Engine) toolToolSearch() *tools.Tool {
	serial := false
	return &tools.Tool{
		Name: "tool_search", Category: "agents", Base: true, Risk: tools.RiskRead, Concurrent: &serial,
		Description: "Look up which tool does something (e.g. 'download file', 'obsidian note', 'telegram'): its name, what it does and its parameters. When a result is marked deferred, its schema is not sent to you until you mount it: call tool_search again with load set to its exact name.",
		Params:      tools.Obj("query", tools.Str("query", "capability keywords"), tools.Int("limit", "max tools to show (default 5)"), tools.Str("load", "optional exact name of a deferred tool to mount for this run")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Query string
				Load  string
				Limit int
			}](raw)
			if err != nil {
				return "", err
			}
			if name := strings.TrimSpace(a.Load); name != "" {
				t, err := e.mountDeferredTool(env, name)
				if err != nil {
					return "", err
				}
				if t != nil {
					return tools.Describe(t) + "\nMounted for this run: call it by its exact name.", nil
				}
				return "Mounted for this run: call " + name + " by its exact name.", nil
			}
			if a.Limit <= 0 || a.Limit > 10 {
				a.Limit = 5
			}
			var found []*tools.Tool
			for _, t := range e.Tools.Search(a.Query, a.Limit*3) {
				if len(found) < a.Limit && e.Tools.State(t.Name).Enabled && t.AllowedFor(env.Agent) {
					found = append(found, t)
				}
			}
			if len(found) == 0 {
				return "No matching tools.", nil
			}
			var sb strings.Builder
			for _, t := range found {
				sb.WriteString(tools.Describe(t))
				if env.ToolIsDeferred != nil && env.ToolIsDeferred(t.Name) {
					sb.WriteString("\n  deferred: not mounted yet — call tool_search again with load:" + t.Name)
				}
				sb.WriteString("\n")
			}
			return sb.String(), nil
		},
	}
}

// mountDeferredTool is the one shared path behind tool_search's `load` and tool_pick's pick: it
// reveals an already-authorized deferred tool for this run. One loader, one verdict — unknown
// names and non-deferred tools are refused by LoadAssignedTool with a message that names the
// problem. It returns the registry entry when there is one, so the caller can render the schema;
// a nil tool means the mount itself succeeded (callers say so plainly instead of failing).
func (e *Engine) mountDeferredTool(env *tools.Env, name string) (*tools.Tool, error) {
	if env.LoadAssignedTool == nil || env.ToolIsDeferred == nil {
		return nil, errors.New("deferred tool loading is not enabled for this run")
	}
	if err := env.LoadAssignedTool(name); err != nil {
		return nil, err
	}
	t, _ := e.Tools.Get(name)
	return t, nil
}

// pickCatalog renders the constant tool catalog that is tool_pick's system prompt: every
// registered tool as name, risk class, one-line description and parameter schema, sorted by name
// (Registry.All sorts) and formatted by the same Describe tool_search uses.
//
// The bytes must be identical on every call — the catalog is the prompt-cacheable prefix of every
// tool_pick model call, so the provider serves it from cache after the first one. Two properties
// follow from that, deliberately:
//   - it ignores on/off and armed state, which the user can flip at any time: a pick of a tool
//     that is disabled or reserved is caught afterwards, when the answer is validated against
//     the live registry (see pickFallback);
//   - it carries no per-run "deferred" annotations (those depend on the run's interactive flag).
//
// The registry is static while runs are being served (everything registers at startup), so the
// catalog is computed once per tool and reused — see the sync.Once in toolToolPick.
func pickCatalog(reg *tools.Registry) string {
	var sb strings.Builder
	sb.WriteString(`You are the tool router of a personal assistant. Below is the full catalog of tools the assistant can call: name, risk class, one-line description, and the parameter schema (JSON).

Given a task, pick the ONE tool that best does the job and fill in its arguments. Reply with JSON only:
{"tool":"<exact tool name from the catalog>","args":{<the arguments as a JSON object>}}
If no tool fits the task, reply {"tool":"","args":{}}. Use exact parameter names from the schema; omit anything the task does not settle.` + "\n\n")
	for _, t := range reg.All() {
		sb.WriteString(tools.Describe(t))
		sb.WriteString("\n")
	}
	return sb.String()
}

// toolToolPick is the opt-in "smart tool connector" experiment (General.tool_pick, default off).
// A cheap fast model is handed a task description plus the constant tool catalog (see
// pickCatalog) and picks one tool with suggested arguments; tool_pick then mounts that tool the
// way tool_search's load does and hands back the schema and the suggestion. It never runs the
// picked tool itself — the agent validates the arguments and calls it — so a wrong pick costs one
// round trip, not a surprise execution. With no fast model configured it steps aside gracefully
// and points at tool_search rather than erroring.
func (e *Engine) toolToolPick() *tools.Tool {
	serial := false // mounting mutates the run's active toolset, exactly like tool_search's load
	var once sync.Once
	var catalog string // built on first use, when every startup registration has settled
	return &tools.Tool{
		Name: "tool_pick", Category: "agents", Base: true, Risk: tools.RiskRead, Concurrent: &serial, Timeout: 2 * time.Minute,
		Description: "Go straight from 'what I want' to the right tool: a fast model reads the task, picks the one tool that fits from a constant catalog and suggests its arguments; the tool is then mounted (like tool_search's load) with its schema and the suggestion returned. " +
			"It does not run the picked tool — validate the suggested arguments against the schema and call the tool yourself. " +
			"When it cannot pick, it falls back to a keyword listing like tool_search's. Prefer it over tool_search when you already know the job and want the one tool for it.",
		Params: tools.Obj("task", tools.Str("task", "what you want to accomplish, in plain words")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ Task string }](raw)
			if err != nil {
				return "", err
			}
			task := strings.TrimSpace(a.Task)
			if task == "" {
				return "", errors.New(`say what you want to accomplish, e.g. {"task":"download this file: …"}`)
			}
			// no fast model → no pre-router: say so and point at the deterministic path instead of failing
			if e.LLM == nil || e.LLM.RoleRef(ctx, "fast") == "" {
				return "tool_pick has no fast model configured to ask. Find the tool yourself with tool_search.", nil
			}
			once.Do(func() { catalog = pickCatalog(e.Tools) })
			var pick struct {
				Tool string          `json:"tool"`
				Args json.RawMessage `json:"args"`
			}
			// the system prompt is the constant catalog (cached by the provider); only the task varies
			if err := e.LLM.CompleteJSON(ctx, e.LLM.ActionRef(ctx, "tool_pick", "fast"), catalog, "TASK:\n"+task, &pick); err != nil {
				return "", err
			}
			name := strings.TrimSpace(pick.Tool)
			if name == "" {
				return e.pickFallback(env, task, "the model found no tool for the task"), nil
			}
			t, ok := e.Tools.Get(name)
			if !ok || !e.Tools.State(name).Enabled || !t.AllowedFor(env.Agent) {
				return e.pickFallback(env, task, fmt.Sprintf("%q is not an available tool here", name)), nil
			}
			mounted := false
			if env.ToolIsDeferred != nil && env.ToolIsDeferred(name) {
				if _, err := e.mountDeferredTool(env, name); err != nil {
					return "", err
				}
				mounted = true
			}
			args := strings.TrimSpace(string(pick.Args))
			if args == "" {
				args = "{}"
			}
			if !json.Valid([]byte(args)) { // never hand the agent malformed JSON to copy blindly
				args = "(the model's suggestion was not valid JSON — take the argument names from the schema)"
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "Picked tool: %s\n%s\n", name, tools.Describe(t))
			if mounted {
				sb.WriteString("Mounted for this run: call it by its exact name.\n")
			}
			fmt.Fprintf(&sb, "Suggested arguments: %s\n", args)
			sb.WriteString("The suggestion comes from a fast model: validate the arguments against the schema above and adjust them before calling " + name + ".")
			return sb.String(), nil
		},
	}
}

// pickFallback answers a tool_pick the registry could not honour — an invented name, a disabled
// or reserved tool, or no pick at all — with the same listing tool_search would have produced for
// the task, so the agent keeps moving instead of dead-ending on a bad pick.
func (e *Engine) pickFallback(env *tools.Env, task, why string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "tool_pick could not use its pick (%s). Closest tools for the task:\n", why)
	n := 0
	for _, t := range e.Tools.Search(task, 15) {
		if !e.Tools.State(t.Name).Enabled || !t.AllowedFor(env.Agent) || n >= 5 {
			continue
		}
		sb.WriteString(tools.Describe(t))
		if env.ToolIsDeferred != nil && env.ToolIsDeferred(t.Name) {
			sb.WriteString("\n  deferred: not mounted yet — call tool_search again with load:" + t.Name)
		}
		sb.WriteString("\n")
		n++
	}
	if n == 0 {
		sb.WriteString("No matching tools; try tool_search with different keywords.")
	}
	return sb.String()
}

const scratchCap = 4000

func (e *Engine) toolScratchRead() *tools.Tool {
	return &tools.Tool{
		Name: "scratchpad_read", Category: "core", Base: true, Risk: tools.RiskRead, Untrusted: true,
		Description: "Read your private scratchpad (persists across turns of this session).",
		Params:      tools.Obj(""),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			t := e.Sessions.Scratch(ctx, env.SessionID)
			if t == "" {
				return "(empty)", nil
			}
			return t, nil
		},
	}
}

func (e *Engine) toolScratchWrite() *tools.Tool {
	return &tools.Tool{
		Name: "scratchpad_write", Category: "core", Base: true, Risk: tools.RiskWrite, Auto: true,
		Description: "Write notes to your private scratchpad (plans, intermediate results). It is shown to you on every turn, so keep it short (≤4000 chars).",
		Params: tools.Obj("text", tools.Str("text", "note text"),
			tools.Enum("mode", "replace (default) or append", "replace", "append")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct{ Text, Mode string }](raw)
			if err != nil {
				return "", err
			}
			text := a.Text
			if a.Mode == "append" {
				text = strings.TrimSpace(e.Sessions.Scratch(ctx, env.SessionID) + "\n" + a.Text)
			}
			if r := []rune(text); len(r) > scratchCap {
				text = string(r[len(r)-scratchCap:])
			}
			return "saved", e.Sessions.SetScratch(ctx, env.SessionID, text)
		},
	}
}
