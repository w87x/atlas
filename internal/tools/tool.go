// Package tools defines the tool abstraction shared by built-ins, MCP servers and
// integrations, plus the registry that tracks on/off and safe/armed state.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Risk classifies side effects. Read-only tools may fan out concurrently;
// everything else is serialized and (unless armed) needs user confirmation.
type Risk int

const (
	RiskRead  Risk = iota // no side effects
	RiskWrite             // changes state we own (memory, files in data dir, notes)
	RiskExec              // runs code / reaches the outside world with side effects
)

func (r Risk) String() string { return [...]string{"read", "write", "exec"}[r] }

func (r Risk) MarshalJSON() ([]byte, error) { return json.Marshal(r.String()) }

type Tool struct {
	Name        string
	Description string
	Params      json.RawMessage
	Category    string
	Risk        Risk
	Base        bool   // part of every agent's base toolset
	Auto        bool   // low-risk write: armed by default
	Untrusted   bool   // output originates outside the trust boundary (web, mcp, mail…) → taints the turn
	Deferred    bool   // schema is only revealed by tool_search (typically MCP)
	Source      string // "builtin" or "mcp:<server>"
	// Only, when set, names the agents that may use the tool — a safety valve for tools that
	// should be callable by nobody but a specific operator. Empty (the norm) = any agent.
	Only []string
	// Concurrent overrides the default (Risk==RiskRead ⇒ concurrent-safe).
	Concurrent *bool
	// BigResult marks tools whose output IS the work product — whole-page fetches,
	// DOM snapshots, structured extractions. The runner caps every tool result as a
	// fraction of the remaining model window so one huge reply cannot crowd out the
	// rest of the conversation; for most tools that cap safely overrides whatever
	// budget the tool set for itself. For these tools it is the other way round: a
	// web_fetch that asked for 16000 chars must not come back truncated to a few
	// thousand because the runner-level cap is tighter than the tool's own. The
	// executor therefore gives BigResult tools a wider allowance (see toolResultCap)
	// instead of the ordinary one.
	BigResult bool
	// Timeout bounds one call (0 → the runner's default of 9 minutes).
	Timeout time.Duration
	Run     func(ctx context.Context, env *Env, args json.RawMessage) (string, error)
}

// AllowedFor reports whether the named agent may use the tool.
func (t *Tool) AllowedFor(agent string) bool {
	if len(t.Only) == 0 {
		return true
	}
	for _, n := range t.Only {
		if strings.EqualFold(n, agent) {
			return true
		}
	}
	return false
}

// ConcurrentSafe reports whether calls may be fanned out in parallel.
func (t *Tool) ConcurrentSafe() bool {
	if t.Concurrent != nil {
		return *t.Concurrent
	}
	return t.Risk == RiskRead
}

// Question is what a tool (or the runner) asks the user.
type Question struct {
	Kind    string   `json:"kind"` // clarify | confirm
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
	Tool    string   `json:"tool,omitempty"`
	Args    string   `json:"args,omitempty"`
	// Items is a structured form: several questions at once, each single-choice, multiple-choice or free text.
	// Text (and Options, when there is just one single-choice item) still carry a plain rendering for channels
	// that cannot show a form (Telegram).
	Items []QItem `json:"items,omitempty"`
}

// QItem is one question of a form. Kind is single | multi | text; choices may carry an explanation after " — ".
// For single and multi the UI always adds an "Other…" free-text answer.
type QItem struct {
	Header  string   `json:"header,omitempty"` // a one-or-two-word label
	Text    string   `json:"text"`
	Kind    string   `json:"kind"`
	Options []string `json:"options,omitempty"`
}

// Env carries per-call context. Tools treat it as read-only except via callbacks.
type Env struct {
	Agent     string
	Profile   any // *agent.Profile, opaque here
	SessionID int64
	TaskID    int64
	Depth     int
	Tainted   bool
	Channel   string
	Topic     string
	Emit      func(kind string, data any)
	// Ask blocks until the user answers (top-level agents) or returns ErrNeedsInput (sub-agents).
	Ask func(ctx context.Context, q Question) (string, error)
	// Taint marks this call's output as untrusted (e.g. a delegate result that
	// came from a tainted sub-agent).
	Taint func()
	// ParentRun links events of sub-runs to the calling run.
	RunID int64
	// CanSuspend: this run may go to sleep for a long time and be resumed later (a background task, not a chat turn or a colleague's one-off help).
	CanSuspend bool
	// Restricted runs (an agent on probation, and everyone it asks for help) get no exec tools.
	Restricted bool
	// LoadAssignedTool reveals an already-authorized deferred tool for this run, when enabled.
	LoadAssignedTool func(name string) error
	// ToolIsDeferred reports whether a registered tool is intentionally absent
	// from this run's initial schema set. tool_search uses it to show the precise
	// load instruction instead of making the model guess.
	ToolIsDeferred func(name string) bool
	// Script is the gated bridge into the engine's tool path that the script runtime
	// (agent/script.go) calls through — every call a script makes goes through the
	// same mounting, confirmation, taint and loop-guard gates as the model's own.
	// A pointer so the copy of Env a tool call receives shares the run's bridge;
	// nil where no engine is driving (helpers, some tests).
	Script *ScriptBridge
	// AttachImage queues an already-saved image artifact to be shown to the model
	// as a picture on a follow-up note, the same channel an upload arrives on
	// (image_zoom crops). OpenAI-style APIs reject image parts on tool-role
	// messages, so the crop cannot ride the tool result it came from; the runner
	// wires this per call and appends the picture after the tool batch. Nil for
	// script-internal calls — there is no model turn to show a crop to.
	AttachImage func(artifactID int64)
	// Sources are the web sites seen in this run's untrusted output (see memory_store's source_url).
	Sources *Sources
}

// ScriptBridge is what a script may do: call tools through the engine's gated path,
// and list what is callable. SawUntrusted latches when any inner call brought
// untrusted content into the turn, so the script's own result can be marked.
type ScriptBridge struct {
	Call         func(ctx context.Context, name string, args json.RawMessage) (string, error)
	List         func() []ToolBrief
	SawUntrusted atomic.Bool
}

// ToolBrief is one entry of a script's tool catalog: what it is, in one line,
// and whether tools.calls may run it in parallel with others.
type ToolBrief struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parallel    bool   `json:"parallel"`
}

// ErrNeedsInput is returned by Env.Ask in sub-agents: the run should end and the
// question bubbles up to the delegating agent.
type NeedsInput struct{ Question string }

// Sleep is returned by the time_wait tool for a long wait in a background task: the run ends, the task is queued again with a wake-up
// time and resumes with the same context.
type Sleep struct {
	Until  time.Time
	Reason string
}

func (e *Sleep) Error() string { return "sleeping until " + e.Until.Format("15:04") + ": " + e.Reason }

func (e *NeedsInput) Error() string { return "needs input: " + e.Question }

// ── argument helpers ────────────────────────────────────────────────────────

// Decode unmarshals tool arguments into T, tolerating empty input.
func Decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(strings.TrimSpace(string(raw))) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("invalid arguments: %w", err)
	}
	return v, nil
}

// ── schema builders ─────────────────────────────────────────────────────────

type Prop struct {
	Name string
	Def  map[string]any
}

func Str(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "string", "description": desc}}
}
func Int(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "integer", "description": desc}}
}
func Num(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "number", "description": desc}}
}
func Bool(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "boolean", "description": desc}}
}
func Enum(name, desc string, vals ...string) Prop {
	// An enum with no values must omit the key entirely, not marshal it as null: "enum":null is
	// invalid JSON Schema, and strict servers reject the WHOLE request over one malformed tool —
	// every chat turn broke this way once (v0.10, download_start called Enum without values).
	if len(vals) == 0 {
		return Prop{name, map[string]any{"type": "string", "description": desc}}
	}
	return Prop{name, map[string]any{"type": "string", "description": desc, "enum": vals}}
}
func StrList(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "array", "description": desc, "items": map[string]any{"type": "string"}}}
}
func IntList(name, desc string) Prop {
	return Prop{name, map[string]any{"type": "array", "description": desc, "items": map[string]any{"type": "integer"}}}
}
func Any(name, desc string) Prop { return Prop{name, map[string]any{"description": desc}} }

// ObjList is an array of objects with the given properties.
func ObjList(name, desc string, required string, props ...Prop) Prop {
	var inner map[string]any
	_ = json.Unmarshal(Obj(required, props...), &inner)
	return Prop{name, map[string]any{"type": "array", "description": desc, "items": inner}}
}

// Obj builds an object schema. required is a comma-separated list of property names.
func Obj(required string, props ...Prop) json.RawMessage {
	p := map[string]any{}
	for _, pr := range props {
		p[pr.Name] = pr.Def
	}
	s := map[string]any{"type": "object", "properties": p}
	if required != "" {
		var req []string
		for _, r := range strings.Split(required, ",") {
			if r = strings.TrimSpace(r); r != "" {
				req = append(req, r)
			}
		}
		s["required"] = req
	}
	b, _ := json.Marshal(s)
	return b
}

// ConfirmIfTainted asks the user before a read-only tool exposes private local data while untrusted
// content (web page, mail, MCP output) is in the turn's context: reads are otherwise auto-approved,
// which would let an injected instruction read a file and then send it out. what describes the access.
func ConfirmIfTainted(ctx context.Context, env *Env, tool, what string) error {
	if env == nil || !env.Tainted {
		return nil
	}
	return Confirm(ctx, env, tool, what,
		fmt.Sprintf("%s wants to read %s, and untrusted content (web/mail/mcp) is in this turn's context.", env.Agent, what))
}

// Confirm asks the user to approve one specific action (shown as text, with what as the detail) regardless of
// the tool's SAFE/ARMED state. It errors when the user declines or nobody can be asked.
func Confirm(ctx context.Context, env *Env, tool, what, text string) error {
	if env == nil || env.Ask == nil {
		return fmt.Errorf("%s: needs your approval (%s), but no one can be asked right now", tool, what)
	}
	ans, err := env.Ask(ctx, Question{Kind: "confirm", Tool: tool, Args: what, Options: []string{"allow", "deny"}, Text: text})
	if err != nil {
		return err
	}
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "allow" && a != "yes" && a != "y" && a != "ok" {
		return fmt.Errorf("the user did not approve: %s", what)
	}
	return nil
}

// QRaw is one question as an agent writes it in a tool call (core_ask, briefing_add).
type QRaw struct {
	Question string   `json:"question"`
	Header   string   `json:"header"`
	Type     string   `json:"type"`
	Options  []string `json:"options"`
}

// QuestionsProp is the schema of a "questions" argument: a form of up to 4 questions.
func QuestionsProp(desc string) Prop {
	return ObjList("questions", desc, "question",
		Str("question", "the question"), Str("header", "a one or two word label"),
		Enum("type", "single (default when options are given), multi, or text", "single", "multi", "text"),
		StrList("options", "short choices; an entry may carry a one-line explanation after \" — \""))
}

// QKind normalises a question type: single | multi | text. Without options a question can only be free text.
func QKind(t string, opts []string, multi bool) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "multi", "multiple":
		return "multi"
	case "text", "free", "freeform":
		return "text"
	case "single":
		if len(opts) > 0 {
			return "single"
		}
		return "text"
	}
	switch {
	case len(opts) == 0:
		return "text"
	case multi:
		return "multi"
	}
	return "single"
}

// QOptions trims a list of choices: blanks dropped, at most 8.
func QOptions(in []string) []string {
	var out []string
	for _, o := range in {
		if o = strings.TrimSpace(o); o != "" && len(out) < 8 {
			out = append(out, o)
		}
	}
	return out
}

// QItems turns what an agent wrote into form items (at most 5 — the interview's fixed form
// asks five; a free-form agent form stays shorter by convention — blank questions skipped).
func QItems(in []QRaw) []QItem {
	var items []QItem
	for _, q := range in {
		if strings.TrimSpace(q.Question) == "" || len(items) >= 5 {
			continue
		}
		o := QOptions(q.Options)
		items = append(items, QItem{Header: strings.TrimSpace(q.Header), Text: strings.TrimSpace(q.Question), Kind: QKind(q.Type, o, false), Options: o})
	}
	return items
}
