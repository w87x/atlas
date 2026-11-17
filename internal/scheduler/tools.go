package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"assistant/internal/cron"
	"assistant/internal/tools"
)

// RegisterTools installs the cron tools: the agent manages its own schedules with them (intents,
// watches, briefings and job proposals of PRISM are not part of the single-agent port).
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "cron_create", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Before creating, look at cron_list: if a similar job exists, change it with cron_update (or fold the new item into it) instead of adding another. For a list of things to watch (prices, listings, releases) prefer ONE job over one job per item. Each firing starts a fresh session with the standing prompt. Cron syntax 'min hour day month weekday' (e.g. '0 8 * * 1-5'), or @daily, @hourly, '@every 2h'. Times are in the user's timezone.",
			Params: tools.Obj("name,expr,prompt", tools.Str("name", "short label"), tools.Str("expr", "cron expression"),
				tools.Str("prompt", "self-contained standing request, including what to do and when the user wants a notification")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ Name, Expr, Prompt string }](raw)
				if err != nil {
					return "", err
				}
				if err := checkDayFields(a.Expr); err != nil {
					return "", err
				}
				if cs, cerr := s.Crons(ctx); cerr == nil {
					norm := func(x string) string { return strings.ToLower(strings.Join(strings.Fields(x), " ")) }
					for _, c := range cs {
						if strings.EqualFold(strings.TrimSpace(c.Name), strings.TrimSpace(a.Name)) {
							return "", fmt.Errorf("a job named %q already exists (#%d). Runs are told apart by name, so pick a different name — or change that job with cron_update", c.Name, c.ID)
						}
						if !c.System && norm(c.Prompt) == norm(a.Prompt) {
							return "", fmt.Errorf("cron #%d (%q) already does exactly this. Change it with cron_update instead of creating a second one", c.ID, c.Name)
						}
					}
				}
				id, err := s.SaveCron(ctx, Cron{Name: a.Name, Expr: a.Expr, Prompt: a.Prompt, Enabled: true})
				if err != nil {
					return "", err
				}
				sched, _ := cron.Parse(a.Expr)
				return fmt.Sprintf("Cron #%d created; next run %s.", id, sched.Next(time.Now().In(s.loc(ctx))).Format("Mon 2006-01-02 15:04 MST")), nil
			},
		},
		&tools.Tool{
			Name: "cron_list", Category: "autonomy", Risk: tools.RiskRead,
			Description: "List scheduled jobs with their prompts (look here before creating one: change a similar job instead of adding another).",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				cs, err := s.Crons(ctx)
				if err != nil {
					return "", err
				}
				var sb strings.Builder
				for _, c := range cs {
					nx := "-"
					if c.NextRun != nil {
						nx = c.NextRun.Format("2006-01-02 15:04")
					}
					state := fmt.Sprintf("enabled=%v next=%s", c.Enabled, nx)
					if c.FinishedAt != nil {
						state = "FINISHED " + c.FinishedAt.Format("2006-01-02") + ": " + c.FinishedNote
					}
					if c.System {
						state += " (built-in)"
					}
					pr := []rune(strings.Join(strings.Fields(c.Prompt), " "))
					if len(pr) > 220 {
						pr = append(pr[:220], '…')
					}
					fmt.Fprintf(&sb, "#%d %q [%s] %s\n    prompt: %s\n", c.ID, c.Name, c.Expr, state, string(pr))
				}
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "cron_update", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Change a scheduled job in place: any of name, expr (cron expression), prompt, enabled. Only what you pass changes. Use it instead of creating a near-duplicate — e.g. add a new item to the prompt of the job that already checks the others. Built-in jobs are not changeable by agents.",
			Params: tools.Obj("id", tools.Int("id", "cron id (cron_list)"), tools.Str("name", "new label"), tools.Str("expr", "new cron expression"),
				tools.Str("prompt", "the complete new standing prompt (it replaces the old one)"), tools.Bool("enabled", "switch it on or off")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					ID                 int64
					Name, Expr, Prompt *string
					Enabled            *bool
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Expr != nil {
					if err := checkDayFields(*a.Expr); err != nil {
						return "", err
					}
				}
				c, err := s.UpdateCron(ctx, a.ID, CronPatch{Name: a.Name, Expr: a.Expr, Prompt: a.Prompt, Enabled: a.Enabled})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Cron #%d %q updated (%s, enabled=%v).", c.ID, c.Name, c.Expr, c.Enabled), nil
			},
		},
		&tools.Tool{
			Name: "cron_finish", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Mark a scheduled job as finished because it did what it was for (the thing it waited for happened, the task is complete, it was folded into another job). It is switched off and stays in the list with your note, so the user can see why and switch it on again. Prefer this to cron_delete; use cron_delete only for a job that was a mistake.",
			Params:      tools.Obj("id,note", tools.Int("id", "cron id"), tools.Str("note", "why it is finished, in one sentence (e.g. 'merged into #12', 'film downloaded')")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					ID   int64
					Note string
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Note) == "" {
					return "", errors.New("say why it is finished")
				}
				return "Finished.", s.FinishCron(ctx, a.ID, a.Note)
			},
		},
		&tools.Tool{
			Name: "cron_delete", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Delete a scheduled job by id.",
			Params:      tools.Obj("id", tools.Int("id", "cron id")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ ID int64 }](raw)
				if err != nil {
					return "", err
				}
				return "deleted", s.DeleteCron(ctx, a.ID)
			},
		},
		&tools.Tool{
			Name: "cron_preview", Category: "autonomy", Risk: tools.RiskRead,
			Description: "Check a cron expression before using it: shows the next three runs in the user's timezone and warns about a mix-up that makes a job run on more days than intended.",
			Params:      tools.Obj("expr", tools.Str("expr", "cron expression to check")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct{ Expr string }](raw)
				if err != nil {
					return "", err
				}
				p, err := s.PreviewCron(ctx, a.Expr)
				if err != nil {
					return "", err
				}
				if len(p.Display) == 0 {
					return "The expression never fires.", nil
				}
				out := "Next runs: " + strings.Join(p.Display, " · ")
				if p.Warning != "" {
					out += "\nWARNING: " + p.Warning
				}
				return out, nil
			},
		},
	)
}
