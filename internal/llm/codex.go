package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"atlas/internal/codexapp"
)

// KindCodex is a provider that runs models on the user's ChatGPT subscription through the Codex CLI's app-server (see codexapp). It has
// no base URL and no key: Codex holds the sign-in.
const KindCodex = "codex"

// CodexBaseURL marks a provider as the Codex one in lists and in discovery.
const CodexBaseURL = "codex://app-server"

// The model sees none of Codex's own machinery: its system prompt is replaced by atlas's, and it is told it has no tools of its own.
const codexHistory = " Earlier tool calls and their results appear in the conversation as text ([called tool …] and TOOL RESULT); they really happened, so never repeat a call whose result is already there."

const codexNoTools = "\n\n[Runtime] You are the language model of an application. You have no tools of your own here — do not run commands, read or write files, or browse; work only from this conversation."

// toolContract is how tool calls travel: the app-server has no slot for the application's tool definitions, so a turn that may call tools
// answers in a fixed JSON shape and atlas turns that back into tool calls. (arguments is a JSON object written as a string because a strict
// output schema cannot describe every tool's parameters.)
const toolContract = `

[Tools] You may call the tools listed below. Answer with ONE JSON object and nothing else:
{"reply": "<what you say to the user — empty when you are calling tools>", "tool_calls": [{"name": "<tool name>", "arguments": "<a JSON object, written as a string>"}]}
Put tool calls in tool_calls to run them now (several are allowed when they are independent); leave tool_calls empty to give your final answer in reply. Never invent a tool that is not listed.

TOOLS:
`

func codexSchema(tools []ToolSpec) json.RawMessage {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	s := map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"reply", "tool_calls"},
		"properties": map[string]any{
			"reply": map[string]any{"type": "string"},
			"tool_calls": map[string]any{"type": "array", "items": map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"name", "arguments"},
				"properties": map[string]any{"name": map[string]any{"type": "string", "enum": names}, "arguments": map[string]any{"type": "string"}},
			}},
		},
	}
	b, _ := json.Marshal(s)
	return b
}

func toolList(tools []ToolSpec) string {
	var sb strings.Builder
	for _, t := range tools {
		params := string(t.Parameters)
		if params == "" {
			params = `{"type":"object","properties":{}}`
		}
		fmt.Fprintf(&sb, "- %s: %s\n  parameters: %s\n", t.Name, strings.Join(strings.Fields(t.Description), " "), params)
	}
	return sb.String()
}

// transcript renders the conversation (without the system prompt) as the text of one turn.
func transcript(ms []Message) string {
	names := map[string]string{} // tool call id → tool name, so a result says which call it answers
	var sb strings.Builder
	for _, m := range ms {
		switch m.Role {
		case "system":
		case "user":
			sb.WriteString("USER:\n" + m.Content + "\n\n")
			if n := len(m.Images); n > 0 {
				fmt.Fprintf(&sb, "(%d picture(s) attached to this message)\n\n", n)
			}
		case "assistant":
			sb.WriteString("ASSISTANT:\n")
			if strings.TrimSpace(m.Content) != "" {
				sb.WriteString(m.Content + "\n")
			}
			for _, tc := range m.ToolCalls {
				names[tc.ID] = tc.Name
				fmt.Fprintf(&sb, "[called tool %s with %s]\n", tc.Name, tc.Arguments)
			}
			sb.WriteString("\n")
		case "tool":
			name := firstNonEmpty(m.Name, names[m.ToolCallID], "tool")
			fmt.Fprintf(&sb, "TOOL RESULT (%s):\n%s\n\n", name, m.Content)
		}
	}
	if n := len(ms); n > 0 && ms[n-1].Role == "tool" {
		// each turn is a fresh thread, so the model meets its own earlier call as text; without this it tends to call the tool again
		sb.WriteString("Continue as the ASSISTANT. The TOOL RESULT above is the answer to your earlier call, which really happened: use it. Call a tool again only if you still lack information the results do not give.")
	} else {
		sb.WriteString("Continue as the ASSISTANT.")
	}
	return sb.String()
}

func firstNonEmpty(a ...string) string {
	for _, x := range a {
		if x != "" {
			return x
		}
	}
	return ""
}

func randID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "call_" + hex.EncodeToString(b[:])
}

// nativeToolsBroken is set once a Codex that cannot take client-supplied tools has been seen: tool turns then use the structured-output
// route (toolContract) without trying again.
var nativeToolsBroken atomic.Bool

// codexError maps a Codex failure onto the errors the Router already understands: a used-up plan is a rate limit (so it falls back to
// another model), a missing or expired sign-in is an auth error.
func codexError(err error) error {
	var ce *codexapp.Error
	if errors.As(err, &ce) {
		switch {
		case ce.Limit:
			return &APIError{Status: 429, Body: ce.Message, RetryAfter: 5 * time.Minute}
		case ce.Auth:
			return &APIError{Status: 401, Body: ce.Message + " — sign in again in Settings → Models, or run `codex login`"}
		}
	}
	return err
}

// codexChat answers a Chat request through the Codex app-server.
func (c *Client) codexChat(ctx context.Context, ep Endpoint, r Request, onDelta func(Delta)) (*Response, error) {
	var system []string
	for _, m := range r.Messages {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			system = append(system, m.Content)
		}
	}
	instr := strings.Join(system, "\n\n") + codexNoTools
	withTools := len(r.Tools) > 0 && ep.Tools
	native := withTools && !nativeToolsBroken.Load()
	if withTools {
		instr += codexHistory
	}
	if r.JSON && !withTools {
		instr += "\n\nAnswer with a single JSON object and nothing else — no commentary, no code fences."
	}

	// pictures go to Codex as files
	var files []string
	if dir, err := os.MkdirTemp("", "prism-codex-img-*"); err == nil {
		defer os.RemoveAll(dir)
		for _, m := range r.Messages {
			for i, im := range m.Images {
				ext := ".png"
				if strings.Contains(im.MIME, "jpeg") || strings.Contains(im.MIME, "jpg") {
					ext = ".jpg"
				} else if strings.Contains(im.MIME, "webp") {
					ext = ".webp"
				}
				f := filepath.Join(dir, fmt.Sprintf("img%d-%d%s", len(files), i, ext))
				if os.WriteFile(f, im.Data, 0o600) == nil {
					files = append(files, f)
				}
			}
		}
	}

	// reasoning effort: Codex otherwise uses whatever the user set for their own coding sessions (often "high"), which is slow and spends the
	// plan on thinking; a judging call needs little, a conversation or a tool turn a moderate amount. An explicit effort on the request
	// (e.g. "low" for interactive turns) wins.
	effort := r.ReasoningEffort
	if effort == "" {
		effort = "medium"
		if r.JSON && !withTools {
			effort = "low"
		}
	}
	rq := codexapp.Request{Model: ep.Model, Instructions: instr, Input: transcript(r.Messages), Images: files, Effort: effort}
	if onDelta != nil && !withTools {
		rq.OnDelta = func(s string) { onDelta(Delta{Content: s}) }
	}
	if native {
		for _, t := range r.Tools {
			rq.Tools = append(rq.Tools, codexapp.Tool{Name: t.Name, Description: t.Description, Schema: t.Parameters})
		}
	} else if withTools {
		rq.Instructions += toolContract + toolList(r.Tools)
		rq.Schema = codexSchema(r.Tools)
	}

	res, err := codexapp.Default.Complete(ctx, rq)
	if errors.Is(err, codexapp.ErrNoDynamicTools) { // an older Codex: carry the tool calls in the answer instead
		nativeToolsBroken.Store(true)
		native = false
		rq.Tools = nil
		rq.Instructions += toolContract + toolList(r.Tools)
		rq.Schema = codexSchema(r.Tools)
		res, err = codexapp.Default.Complete(ctx, rq)
	}
	if err != nil {
		return nil, codexError(err)
	}

	// Codex reports its own count, which includes built-in instructions and tool definitions that atlas neither sent nor controls; the
	// context accounting (compaction) must see what atlas actually put in the prompt, so that is what is reported.
	out := &Response{Model: ep.Model, Usage: Usage{Prompt: EstimateTokens(instr) + EstimateTokens(rq.Input) + len(files)*ImageTokens, Completion: res.Out}, FinishReason: "stop"}
	if withTools {
		out.Usage.Prompt += EstimateTools(r.Tools)
	}
	if res.Out == 0 {
		out.Usage.Completion = EstimateTokens(res.Text)
	}
	switch {
	case native:
		out.Content = res.Text
		for _, call := range res.Calls {
			id := call.ID
			if id == "" {
				id = randID()
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: id, Name: call.Name, Arguments: call.Args})
		}
	case !withTools:
		out.Content = res.Text
	default:
		var v struct {
			Reply     string `json:"reply"`
			ToolCalls []struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"tool_calls"`
		}
		if err := decodeJSON(ExtractJSON(res.Text), &v); err != nil {
			out.Content = res.Text // the model ignored the shape: its words are still an answer
			return out, nil
		}
		out.Content = v.Reply
		for _, tc := range v.ToolCalls {
			args := strings.TrimSpace(tc.Arguments)
			if args == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: randID(), Name: tc.Name, Arguments: args})
		}
	}
	if len(out.ToolCalls) > 0 {
		out.FinishReason = "tool_calls"
	}
	return out, nil
}

// codexModels lists what the signed-in plan offers, in the shape of model discovery.
func codexModels(ctx context.Context) ([]Discovered, error) {
	ms, err := codexapp.Default.Models(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Discovered, 0, len(ms))
	for _, m := range ms {
		// the real window is ~258k tokens; 200k leaves room for what Codex adds around atlas's prompt
		out = append(out, Discovered{ID: m.ID, Kind: "chat", Tools: true, Vision: m.Images, Loaded: true, Context: 200000, MaxContext: 200000})
	}
	return out, nil
}
