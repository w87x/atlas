package todo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"atlas/internal/tools"
)

// tools.go is the agent surface of the todos feature: the four todo_* tools
// over the durable step list. The service is typed and deterministic; these
// tools are its doctrine made operable — the descriptions teach when a step
// belongs on the list at all, and the receipts stay dense enough that a
// tool_scan of the transcript shows where the work stands.
//
// Scope rides in on the Env: a tool call made inside a task run reads and
// writes that task's own steps, and the same call from a chat turn (no task)
// reads and writes the global ones. Done and Remove stay id-scoped — the ids
// a run holds are the ids it read or wrote itself, whichever list they came
// from.

// RegisterTools installs the todo_* tools. Without a database there is
// nothing to serve, so like tracker's RegisterTools it registers nothing
// and reports success; the tools appear once the service is wired.
func RegisterTools(reg *tools.Registry, s *Service) error {
	if s == nil || s.DB == nil {
		return nil
	}
	reg.Register(
		toolAdd(s),
		toolList(s),
		toolDone(s),
		toolRemove(s),
	)
	return nil
}

// ── argument shapes ──────────────────────────────────────────────────────────

// The arg structs are the flat decode of tool arguments; each mirrors the
// schema the tool registers.
type (
	addArgs struct {
		Text string `json:"text"`
		Note string `json:"note"`
	}
	listArgs struct {
		All bool `json:"all"`
	}
	idArgs struct {
		ID int64 `json:"id"`
	}
)

// clip renders the first ~80 runes of a note for list lines, "…" where it
// cut — the full note rides along in Add's receipt; on the line it only has
// to be recognizable, not whole.
func clip(s string) string {
	rs := []rune(s)
	if len(rs) <= 80 {
		return s
	}
	return string(rs[:79]) + "…"
}

// relAge renders the age of a list item at a glance: "just now" through
// "23h ago" and "29d ago", an absolute date once it is older than a month.
func relAge(ts time.Time) string {
	d := time.Since(ts)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return ts.UTC().Format("2006-01-02")
}

// ── todo_add ─────────────────────────────────────────────────────────────────

func toolAdd(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "todo_add", Category: "todo", Risk: tools.RiskWrite, Auto: true,
		Description: "Add one step to the todo list: a piece of work that must survive THIS run. Multi-step work is written down as it goes " +
			"— each step todo_add'ed the moment it becomes pending, not batched at the end — because the list is what an interrupted run's next " +
			"incarnation reads (todo_list) to continue the work instead of re-planning it: an unwritten step is lost to the next run. " +
			"Inside a task run the step lands on that task's list; with no task (chat), the global one. " +
			"text is the step itself, short (kept within 512 bytes); note is what a stranger would need to continue it — paths, commands, " +
			"URLs, where things stand (kept within 2048 bytes). Receipt: the new #id and how many items are open.",
		Params: tools.Obj("text",
			tools.Str("text", "The step itself, one line; kept within 512 bytes."),
			tools.Str("note", "Optional: the context needed to continue — paths, commands, where things stand; kept within 2048 bytes."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[addArgs](raw)
			if err != nil {
				return "", err
			}
			t, err := s.Add(ctx, env.TaskID, strings.TrimSpace(a.Text), strings.TrimSpace(a.Note))
			if err != nil {
				return "", err
			}
			line := fmt.Sprintf("todo #%d added: %s", t.ID, t.Text)
			if t.Note != "" {
				line += " — " + t.Note
			}
			// the count is the run's own list — the one todo_list would show it
			if open, err := s.ListTask(ctx, env.TaskID, false); err == nil {
				// one cheap read for the count; a failed one leaves the receipt standing alone
				line += fmt.Sprintf(" · %d open", len(open))
			}
			return line, nil
		},
	}
}

// ── todo_list ────────────────────────────────────────────────────────────────

func toolList(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "todo_list", Category: "todo", Risk: tools.RiskRead, Untrusted: true,
		Description: "Read the todo list, one dense line per item: #id, the text, the note it was added with, its age — and a trailing " +
			"count line. Inside a task run this is THAT task's own steps; with no task (chat), the global list. Without all: open items only, " +
			"the default — this is the call that picks work back up: a run resuming (after an interruption, or fresh at the start of a task) " +
			"reads it first and continues the open steps, rather than re-planning. With all=true: the finished tail included after the open " +
			"ones, each marked [done] — the whole list for review with the user.",
		Params: tools.Obj("",
			tools.Bool("all", "false (default): open items only — the work that remains. true: include finished items, marked [done]."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[listArgs](raw)
			if err != nil {
				return "", err
			}
			ts, err := s.ListTask(ctx, env.TaskID, a.All)
			if err != nil {
				return "", err
			}
			if len(ts) == 0 {
				if a.All {
					return "No todos yet — todo_add writes the first step.", nil
				}
				return "No open todos — nothing to continue.", nil
			}
			var open int
			var sb strings.Builder
			for _, t := range ts {
				if !t.Done {
					open++
				}
				fmt.Fprintf(&sb, "#%d %s", t.ID, t.Text)
				if t.Note != "" {
					fmt.Fprintf(&sb, " · %s", clip(t.Note))
				}
				fmt.Fprintf(&sb, " · %s", relAge(t.CreatedAt))
				if a.All && t.Done {
					sb.WriteString(" [done]")
				}
				sb.WriteString("\n")
			}
			if a.All {
				done := len(ts) - open
				fmt.Fprintf(&sb, "%d open, %d done.", open, done)
			} else {
				fmt.Fprintf(&sb, "%d open.", open)
			}
			return strings.TrimRight(sb.String(), "\n"), nil
		},
	}
}

// ── todo_complete ────────────────────────────────────────────────────────────────

func toolDone(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "todo_complete", Category: "todo", Risk: tools.RiskWrite, Auto: true,
		Description: "Mark step #id done by its todo_list id — the normal completion path, called the moment a step finishes while the rest " +
			"continue; finished work is NOT removed (that would be todo_remove, which is only for wrong items): done steps stay on the list, " +
			"visible with all=true. The id is a row id: it finishes the step whichever list it sits on (this task's or the global one). " +
			"Idempotent: marking an already-done step again is a quiet success, the same receipt — a run that reconnected " +
			"mid-work can re-do its bookkeeping without fear. An unknown id errors with the plain \"todo <id> not found\".",
		Params: tools.Obj("id",
			tools.Int("id", "The numeric id of the step being finished, as shown by todo_list."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[idArgs](raw)
			if err != nil {
				return "", err
			}
			t, err := s.Done(ctx, a.ID)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("todo #%d done: %s", t.ID, t.Text), nil
		},
	}
}

// ── todo_remove ──────────────────────────────────────────────────────────────

func toolRemove(s *Service) *tools.Tool {
	return &tools.Tool{
		Name: "todo_remove", Category: "todo", Risk: tools.RiskWrite, Auto: true,
		Description: "Remove step #id from the todo list for good — for a WRONG item only: a step added by mistake, a duplicate, junk. " +
			"Not for finished work: finishing is todo_complete (idempotent, keeps the step, it stays visible with all=true), and removal is not a " +
			"louder way to finish. The id is a row id: it removes the step whichever list it sits on (this task's or the global one). " +
			"No undo here — the row is gone. Replies \"todo #id removed\", or \"no todo #id\" when nothing by that id " +
			"exists, which is information about the list, not an error.",
		Params: tools.Obj("id",
			tools.Int("id", "The numeric id of the item to delete, as shown by todo_list."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[idArgs](raw)
			if err != nil {
				return "", err
			}
			ok, err := s.Remove(ctx, a.ID)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("no todo #%d", a.ID), nil
			}
			return fmt.Sprintf("todo #%d removed", a.ID), nil
		},
	}
}
