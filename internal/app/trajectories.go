// Trajectories: the queue's research-readiness, exported. A finished task's transcript is
// exactly what a tool-calling model is trained on — the request, the assistant's tool calls,
// each call's result, and the final answer — so this file renders finished tasks as JSONL
// training samples in the OpenAI chat format ({"messages":[…]}, one conversation per line),
// the shape fine-tuning pipelines expect.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"atlas/internal/agent"
	"atlas/internal/redact"
	"atlas/internal/tasks"
)

// TrajectoryFilter selects which finished tasks are exported as trajectories.
type TrajectoryFilter struct {
	Status string    `json:"status"` // done (default), failed, or all (done + failed)
	Since  time.Time `json:"since"`  // only tasks finished after this moment (zero = no bound)
	Limit  int       `json:"limit"`  // how many trajectories at most (0 = 100, capped at 2000)
}

// The OpenAI chat-format wire shapes, kept exact: an assistant turn carries its calls as
// tool_calls[{id,type:"function",function:{name,arguments}}] with arguments as raw JSON text,
// and a result comes back as a tool message bound by tool_call_id.
type trajFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type trajToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // always "function"
	Function trajFunction `json:"function"`
}

type trajMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []trajToolCall `json:"tool_calls,omitempty"`
}

type trajectory struct {
	Messages []trajMessage `json:"messages"`
}

// Trajectories renders finished tasks as a JSONL string (one trajectory per line). The RPC hub
// speaks typed JSON rather than raw HTTP responses, so the export arrives as a string the
// browser turns into a Blob; WriteTrajectories is the streaming form.
func (a *App) Trajectories(ctx context.Context, f TrajectoryFilter) (string, error) {
	var sb strings.Builder
	if _, err := a.WriteTrajectories(ctx, &sb, f); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// WriteTrajectories writes one JSON object per exported task to w and returns how many it
// wrote. Tasks with no recorded session, an empty or entirely tainted transcript (nothing
// trusted anchors what the run did), or no input are skipped rather than emitted.
func (a *App) WriteTrajectories(ctx context.Context, w io.Writer, f TrajectoryFilter) (int, error) {
	var statuses []string
	switch f.Status {
	case "", tasks.Done:
		statuses = []string{tasks.Done}
	case tasks.Failed:
		statuses = []string{tasks.Failed}
	case "all":
		statuses = []string{tasks.Done, tasks.Failed}
	default:
		return 0, fmt.Errorf("unknown status %q (done, failed or all)", f.Status)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 2000 {
		limit = 2000
	}
	var list []tasks.Task
	for _, st := range statuses {
		ts, err := a.Tasks.List(ctx, tasks.Filter{Status: st, Limit: limit})
		if err != nil {
			return 0, err
		}
		list = append(list, ts...)
	}
	// oldest first: the file reads as a timeline of the assistant's work
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	n := 0
	for _, t := range list {
		if n >= limit {
			break
		}
		if t.SessionID == nil || strings.TrimSpace(t.Input) == "" {
			continue
		}
		if !f.Since.IsZero() && (t.FinishedAt == nil || t.FinishedAt.Before(f.Since)) {
			continue
		}
		ms, err := a.Sessions.Messages(ctx, *t.SessionID) // the same read tasks.get serves its transcript from
		if err != nil {
			return n, err
		}
		if !usableTranscript(ms) {
			continue
		}
		if err := enc.Encode(trajectory{Messages: trajectoryMessages(t, ms)}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// usableTranscript reports whether a session holds anything worth training on: at least one
// message with real content or tool calls, and at least one untainted message — a transcript
// shaped entirely by untrusted content (its opening request included) demonstrates nothing the
// user actually asked for.
func usableTranscript(ms []agent.Msg) bool {
	any, trusted := false, false
	for _, m := range ms {
		if strings.TrimSpace(m.Content) != "" || len(m.ToolCalls) > 0 {
			any = true
		}
		if !m.Tainted {
			trusted = true
		}
	}
	return any && trusted
}

// trajectoryMessages renders one task's transcript as chat-format messages: the task's input
// as the first user message, the session's turns, and the task's result as the final assistant
// message (skipped when it already is the session's last answer). Credentials are stripped the
// way redact does everywhere else text leaves the store.
func trajectoryMessages(t tasks.Task, ms []agent.Msg) []trajMessage {
	// clean is redact.Secrets with the findings discarded: the export only needs the scrubbed text.
	clean := func(s string) string { c, _ := redact.Secrets(s); return c }

	out := []trajMessage{{Role: "user", Content: clean(t.Input)}}
	for i, m := range ms {
		// the run opened by writing the task's input as its first user message; the trajectory
		// already carries it
		if i == 0 && m.Role == "user" && m.Content == t.Input {
			continue
		}
		var tm trajMessage
		switch m.Role {
		case "assistant":
			tm.Role, tm.Content = m.Role, clean(m.Content)
			for _, tc := range m.ToolCalls {
				tm.ToolCalls = append(tm.ToolCalls, trajToolCall{ID: tc.ID, Type: "function",
					Function: trajFunction{Name: tc.Name, Arguments: clean(tc.Arguments)}})
			}
			if tm.Content == "" && len(tm.ToolCalls) == 0 {
				continue // nothing to demonstrate
			}
		case "tool":
			if m.ToolCallID == "" {
				continue // a result with no call to answer cannot round-trip
			}
			tm.Role, tm.Content, tm.ToolCallID = m.Role, clean(m.Content), m.ToolCallID
		default: // user (continuations, system nudges the run answered)
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			tm.Role, tm.Content = "user", clean(m.Content)
		}
		out = append(out, tm)
	}
	if r := clean(strings.TrimSpace(t.Result)); r != "" {
		if last := out[len(out)-1]; last.Role != "assistant" || strings.TrimSpace(last.Content) != r {
			out = append(out, trajMessage{Role: "assistant", Content: r})
		}
	}
	return out
}
