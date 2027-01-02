package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/agent"
	"atlas/internal/app"
	"atlas/internal/db"
	"atlas/internal/metrics"
	"atlas/internal/settings"
	"atlas/internal/tasks"
)

func (s *Server) registerCore() {
	a := s.App

	rpcOpen(s, "app.state", func(ctx context.Context, _ none) (app.Status, error) { return a.Status(ctx), nil })

	// ── setup (works without a database) ──
	rpcOpen(s, "setup.info", func(ctx context.Context, _ none) (map[string]any, error) {
		return map[string]any{"dsn": db.Redact(a.Cfg.DSN), "has_dsn": a.Cfg.DSN != "", "data_dir": a.Cfg.DataDir, "ready": a.Ready()}, nil
	})
	type dsnReq struct {
		DSN      string `json:"dsn"`
		Host     string `json:"host"`
		Port     int    `json:"port"`
		User     string `json:"user"`
		Password string `json:"password"`
		Database string `json:"database"`
		Create   bool   `json:"create"`
	}
	resolveDSN := func(r dsnReq) string {
		if r.DSN != "" {
			return r.DSN
		}
		if r.Port == 0 {
			r.Port = 5432
		}
		if r.Database == "" {
			r.Database = "atlas"
		}
		return db.BuildDSN(r.Host, r.Port, r.User, r.Password, r.Database)
	}
	rpcOpen(s, "setup.test", func(ctx context.Context, r dsnReq) (map[string]any, error) {
		dsn := resolveDSN(r)
		cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		info, err := db.Probe(cctx, dsn)
		if err != nil {
			return nil, err
		}
		return map[string]any{"dsn": db.Redact(dsn), "server": info.Version, "database_exists": info.Exists, "database": info.Database, "pgvector_available": info.Vector}, nil
	})
	rpcOpen(s, "setup.connect", func(ctx context.Context, r dsnReq) (map[string]any, error) {
		dsn := resolveDSN(r)
		if a.Ready() {
			return nil, errors.New("already connected")
		}
		created := false
		if r.Create {
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			c, err := db.EnsureDatabase(cctx, dsn)
			if err != nil {
				return nil, err
			}
			created = c
		}
		if err := a.Connect(context.WithoutCancel(ctx), dsn); err != nil {
			return nil, err
		}
		if err := a.Cfg.SetDSN(dsn); err != nil {
			return nil, err
		}
		a.Emit("status", a.Status(ctx))
		return map[string]any{"created": created, "pgvector": a.DB.Vector}, nil
	})
	// the wizard's "Enter Atlas" click — not setup.connect, which fires mid-wizard while the
	// fullscreen overlay still hides every ask surface (the interview's question must be born
	// where the user can see it). Idempotent, see onboard.go.
	rpc(s, "setup.finish", func(ctx context.Context, _ none) (bool, error) {
		a.MaybeQueuePostSetupInterview(ctx)
		return true, nil
	})

	// ── chat ──
	type chatReq struct {
		Channel string         `json:"channel"`
		Topic   string         `json:"topic"`
		Limit   int            `json:"limit"`
		Text    string         `json:"text"`
		Purge   bool           `json:"purge"`
		Images  []agent.Upload `json:"images"`
		Files   []agent.Upload `json:"files"`  // uploaded from the browser: saved in the workspace
		Paths   []string       `json:"paths"`  // picked on this Mac: read in place
		Hidden  bool           `json:"hidden"` // fs.browse: show dotfiles
		Path    string         `json:"path"`   // fs.browse
	}
	rpc(s, "chat.history", func(ctx context.Context, r chatReq) ([]agent.ChatMsg, error) {
		if r.Channel == "" {
			r.Channel = "web"
		}
		return a.Engine.ChatHistory(ctx, r.Channel, r.Topic, r.Limit)
	})
	// the standing context usage of a conversation — what the composer's indicator shows between turns
	rpc(s, "chat.ctx", func(ctx context.Context, r chatReq) (agent.CtxUse, error) {
		return a.Engine.ChatContext(ctx, r.Topic)
	})
	rpc(s, "chat.send", func(ctx context.Context, r chatReq) (bool, error) {
		notes, err := s.saveUploads(r.Files)
		if err != nil {
			return false, err
		}
		pn, err := s.pathNotes(ctx, r.Paths)
		if err != nil {
			return false, err
		}
		text := strings.TrimSpace(r.Text)
		notes = append(notes, pn...)
		if note := attachNote(notes); note != "" {
			if text == "" {
				text = "Please have a look at this."
			}
			text += "\n\n" + note
		}
		return true, a.Engine.UserMessage(ctx, agent.UserMsg{Text: text, Images: r.Images, Channel: "web", Topic: r.Topic})
	})
	rpc(s, "fs.browse", func(ctx context.Context, r chatReq) (*dirListing, error) { return s.browse(ctx, r.Path, r.Hidden) })
	rpc(s, "chat.commands", func(ctx context.Context, _ none) ([]agent.Command, error) { return agent.Commands, nil })
	// chat.command runs a slash command; the result is posted to the conversation as a system message.
	rpc(s, "chat.command", func(ctx context.Context, r chatReq) (bool, error) {
		out, handled := a.Engine.RunCommand(ctx, "web", r.Topic, r.Text)
		if !handled {
			return false, nil
		}
		if strings.TrimSpace(out) != "" {
			a.Engine.PostSystem(ctx, "web", r.Topic, out)
		}
		return true, nil
	})
	rpc(s, "chat.stop", func(ctx context.Context, r chatReq) (bool, error) {
		return a.Engine.StopChat(agent.ChatKey("web", r.Topic)), nil
	})
	rpc(s, "chat.clear", func(ctx context.Context, r chatReq) (bool, error) {
		return true, a.Engine.ClearChat(ctx, "web", r.Topic, r.Purge)
	})
	rpc(s, "chat.compact", func(ctx context.Context, r chatReq) (bool, error) {
		return true, a.Engine.CompactChat(ctx, "web", r.Topic)
	})
	// A small, self-contained request run outside the main conversation: a fresh one-off session, no
	// automatic memory recall — cheaper than a normal chat turn for something like "create an agent that
	// uses the web tools" that doesn't need the user's history pulled in. Blocks for the answer.
	rpc(s, "chat.quick", func(ctx context.Context, r chatReq) (string, error) {
		return a.Engine.QuickAsk(ctx, r.Text)
	})
	rpc(s, "ask.answer", func(ctx context.Context, r struct {
		ID     int64  `json:"id"`
		Answer string `json:"answer"`
	}) (bool, error) {
		if !a.Engine.AnswerAsk(r.ID, r.Answer) {
			return false, errors.New("that question is no longer pending")
		}
		return true, nil
	})
	rpc(s, "runs.snapshot", func(ctx context.Context, _ none) (map[string]any, error) {
		// "live" is the shared thinking buffer: the tail of every in-flight run (including ones outside the engine, like a
		// knowledge-page writer), so a window opened mid-run starts mid-thought
		return map[string]any{"runs": a.Engine.ActiveRuns(), "asks": a.Engine.PendingAsks(), "busy": a.Engine.ChatBusy("web"), "live": a.Live()}, nil
	})
	// Chat projects are memory banks; visibility only changes the chat organizer.
	rpc(s, "projects.list", func(ctx context.Context, _ none) ([]agent.ChatProjectInfo, error) { return a.Engine.ChatProjects(ctx) })
	rpc(s, "projects.create", func(ctx context.Context, r struct {
		Name string `json:"name"`
	}) (int64, error) {
		return a.Engine.CreateChatProject(ctx, r.Name)
	})
	rpc(s, "projects.rename", func(ctx context.Context, r struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}) (bool, error) {
		return true, a.Engine.RenameChatProject(ctx, r.ID, r.Name)
	})
	rpc(s, "projects.visibility", func(ctx context.Context, r struct {
		ID     int64 `json:"id"`
		Hidden bool  `json:"hidden"`
	}) (bool, error) {
		return true, a.Engine.SetChatProjectHidden(ctx, r.ID, r.Hidden)
	})
	rpc(s, "projects.hide_unused", func(ctx context.Context, _ none) (int64, error) { return a.Engine.HideUnusedChatProjects(ctx) })
	rpc(s, "projects.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.DeleteChatProject(ctx, r.ID)
	})
	// the user's web chats
	rpc(s, "chats.list", func(ctx context.Context, r struct {
		Archived bool `json:"archived"`
	}) ([]agent.Chat, error) {
		return a.Engine.Chats(ctx, r.Archived)
	})
	rpc(s, "chats.create", func(ctx context.Context, r struct {
		Title         string `json:"title"`
		ProjectBankID int64  `json:"project_bank_id"`
	}) (agent.Chat, error) {
		return a.Engine.CreateChat(ctx, r.Title, r.ProjectBankID)
	})
	rpc(s, "chats.update", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
		agent.ChatPatch
	}) (agent.Chat, error) {
		return a.Engine.UpdateChat(ctx, r.ID, r.ChatPatch)
	})
	rpc(s, "chats.merge", func(ctx context.Context, r struct {
		Sources       []int64 `json:"sources"`
		Target        int64   `json:"target"`
		ProjectBankID *int64  `json:"project_bank_id"`
	}) (*agent.MergeResult, error) {
		return a.Engine.MergeChats(ctx, r.Sources, r.Target, r.ProjectBankID)
	})
	rpc(s, "chats.unmerge", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.UnmergeChat(ctx, r.ID)
	})
	rpc(s, "chats.suggestions", func(ctx context.Context, _ none) ([]agent.ChatSuggestion, error) {
		return a.Engine.ChatSuggestions(ctx)
	})
	rpc(s, "chats.suggestion.accept", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.AcceptChatSuggestion(ctx, r.ID)
	})
	rpc(s, "chats.suggestion.dismiss", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.DismissChatSuggestion(ctx, r.ID)
	})
	rpc(s, "chats.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.DeleteChat(ctx, r.ID)
	})

	rpc(s, "ops.dashboard", func(ctx context.Context, r struct {
		Days int `json:"days"`
	}) (*metrics.Dashboard, error) {
		tz := settings.Load(ctx, a.Settings, settings.KeyGeneral, settings.General{}).Timezone
		return a.Metrics.Dashboard(ctx, r.Days, tz)
	})
	rpc(s, "today.get", func(ctx context.Context, _ none) (app.Today, error) { return a.GetToday(ctx), nil })

	// ── tasks ──
	rpc(s, "tasks.list", func(ctx context.Context, f tasks.Filter) ([]tasks.Task, error) { return a.Tasks.List(ctx, f) })
	rpc(s, "tasks.get", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (map[string]any, error) {
		t, err := a.Tasks.Get(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"task": t}
		if t.SessionID != nil {
			if ms, err := a.Sessions.Messages(ctx, *t.SessionID); err == nil {
				type m struct {
					Role, Content, Name, Provenance string
					Tainted                         bool
					ToolCalls                       any
				}
				var tr []m
				for _, x := range ms {
					c := x.Content
					if len(c) > 4000 {
						c = c[:4000] + "…"
					}
					var tc any
					if len(x.ToolCalls) > 0 {
						tc = x.ToolCalls
					}
					tr = append(tr, m{x.Role, c, x.Name, x.Provenance, x.Tainted, tc})
				}
				out["transcript"] = tr
			}
		}
		if sm, err := a.TaskSum.Get(ctx, r.ID); err == nil {
			out["summary"] = sm
		}
		// the task's meta row: the done-condition and its verdict, the rating, the handover note
		if tm, err := a.Tasks.Meta(ctx, r.ID); err == nil && tm != nil {
			out["meta"] = tm
		}
		// the task's own steps, open first then done — the checkpoints the run
		// wrote for itself, shown under the task it advances
		if a.Ext.Todo != nil {
			if ts, err := a.Ext.Todo.ListTask(ctx, r.ID, true); err == nil {
				out["todos"] = ts
			}
		}
		return out, nil
	})
	// partial/failed tasks: acknowledge (dismiss) or resolve with one
	rpc(s, "tasks.ack", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Tasks.Acknowledge(ctx, r.ID)
	})
	// the task's done-condition: the line that says when it counts as done — the runner checks the
	// final answer against it before accepting (task_meta.criteria; see the runner's done-condition
	// pass). The user's half of the setting: the agent records it with task_done_when.
	rpc(s, "tasks.done_when", func(ctx context.Context, r struct {
		ID   int64  `json:"id"`
		When string `json:"when"`
	}) (bool, error) {
		return true, a.Tasks.SetDoneCondition(ctx, r.ID, r.When)
	})
	// the user's thumbs on a finished result — the feedback the personality model reads back
	rpc(s, "tasks.rate", func(ctx context.Context, r struct {
		ID     int64  `json:"id"`
		Rating int    `json:"rating"`
		Note   string `json:"note"`
	}) (bool, error) {
		return true, a.Tasks.Rate(ctx, r.ID, r.Rating, r.Note)
	})
	// rebuild the working_with_user profile now, instead of waiting for the cycle's daily gate
	rpc(s, "person.refresh", func(ctx context.Context, _ struct{}) (string, error) {
		return a.Engine.RefreshPersonModel(ctx, true)
	})
	rpc(s, "tasks.answer", func(ctx context.Context, r struct {
		ID     int64  `json:"id"`
		Answer string `json:"answer"`
	}) (*tasks.Task, error) {
		return a.AnswerTask(ctx, r.ID, r.Answer)
	})
	// end a sleeping task's sleep early: it is due at once
	rpc(s, "tasks.wake", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		if err := a.Tasks.WakeNow(ctx, r.ID); err != nil {
			return false, err
		}
		a.Engine.Wake()
		return true, nil
	})
	rpc(s, "tasks.cancel", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		return true, a.Engine.CancelTask(ctx, r.ID)
	})
	// Re-run a cancelled request as a fresh top-level task. Restricted to the user's own direct requests to
	// Atlas — anything another flow started is not the user's to independently restart.
	rpc(s, "tasks.rerun", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (tasks.Task, error) {
		t, err := a.Tasks.Get(ctx, r.ID)
		if err != nil {
			return tasks.Task{}, err
		}
		if !t.Rerunnable() {
			if t.Status != tasks.Cancelled {
				return tasks.Task{}, fmt.Errorf("task #%d is %s, not cancelled", t.ID, t.Status)
			}
			return tasks.Task{}, errors.New("only a cancelled request you sent Atlas directly can be rerun")
		}
		return a.Engine.Enqueue(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: t.ToAgent, Input: t.Input, Title: t.Title})
	})
	// a new request for the single agent, run as a task instead of a chat turn
	rpc(s, "tasks.create", func(ctx context.Context, r struct {
		Agent string `json:"agent"`
		Input string `json:"input"`
		Title string `json:"title"`
	}) (tasks.Task, error) {
		if strings.TrimSpace(r.Input) == "" {
			return tasks.Task{}, errors.New("input is required")
		}
		ag := strings.TrimSpace(r.Agent)
		if ag == "" {
			ag = "Atlas"
		}
		return a.Engine.Enqueue(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: ag, Input: r.Input, Title: r.Title})
	})
	rpc(s, "tasks.prune", func(ctx context.Context, r struct {
		Days int `json:"days"`
	}) (int, error) {
		if r.Days <= 0 {
			r.Days = 7
		}
		return a.Tasks.Prune(ctx, time.Duration(r.Days)*24*time.Hour)
	})
	// finished tasks as fine-tuning trajectories: JSONL, one OpenAI chat-format conversation per
	// line (input → tool-calling turns → result). Returned as a string — the hub speaks typed JSON,
	// not raw HTTP bodies — which the browser saves as a .jsonl Blob.
	rpc(s, "tasks.trajectories", func(ctx context.Context, r app.TrajectoryFilter) (string, error) {
		return a.Trajectories(ctx, r)
	})
}
