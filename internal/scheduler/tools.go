package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/cron"
	"atlas/internal/tools"
)

// RegisterTools installs the cron tools: the agent manages its own schedules with them (intents,
// watches, briefings and job proposals of PRISM are not part of the single-agent port).
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "cron_create", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Before creating, look at cron_list: if a similar job exists, change it with cron_update (or fold the new item into it) instead of adding another. For a list of things to watch (prices, listings, releases) prefer ONE job over one job per item. Each firing starts a fresh session with the standing prompt. Cron syntax 'min hour day month weekday' (e.g. '0 8 * * 1-5'), or @daily, @hourly, '@every 2h'; times are in the user's timezone; expr is optional when trigger is set, and a job may carry both. at makes the job one-shot: it fires once at that time ('in 20m', '17:00', 'tomorrow 09:00', '2026-12-09 17:00') and then finishes itself — use it for every once-shaped ask (a reminder, a single check-back), never a recurring expression, which would re-fire daily or yearly until finished. For a time-only job omit trigger; a trigger must name an existing tracker. Prefer trigger to a schedule whenever what you wait for is a change a tracker already observes — a price crossing, an episode airing, a torrent appearing: the trigger {tracker, kinds, key, column, contains} wakes the job the moment a matching row event lands (added/changed/missing/back/removed/alert — the run opens with exactly what changed), so no polling has to guess at a cadence; a plain expression stays for time-shaped work ('every Monday noon'). Never promise the user to watch for a change without binding the promise to a mechanism — a trigger here, a schedule you also set — and name to the user the mechanism that now watches.",
			Params: tools.Obj("name,prompt", tools.Str("name", "short label"), tools.Str("expr", "cron expression (optional when trigger or at is set)"), tools.Str("at", "one-shot: fire once at this time, then the job finishes itself — 'in 20m', '17:00' (today, or tomorrow if past), 'tomorrow 09:00' or '2026-12-09 17:00'; do not combine with expr or trigger"),
				tools.Str("prompt", "self-contained standing request, including what to do and when the user wants a notification"),
				triggerParam()),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Name, Expr, At, Prompt string
					Trigger                *Trigger
				}](raw)
				if err != nil {
					return "", err
				}
				at := strings.TrimSpace(a.At)
				if at != "" && (strings.TrimSpace(a.Expr) != "" || a.Trigger != nil) {
					return "", errors.New("at is one-shot on its own: do not combine it with expr or trigger (a recurring or event-driven job does not need at)")
				}
				var fireAt *time.Time
				if at != "" {
					t, perr := ParseAt(at, time.Now().In(s.loc(ctx)), s.loc(ctx))
					if perr != nil {
						return "", perr
					}
					if !t.After(time.Now()) {
						return "", errors.New("the one-shot time is already in the past")
					}
					if t.After(time.Now().Add(365 * 24 * time.Hour)) {
						return "", errors.New("a one-shot time over a year out is too far; create it closer to when it matters")
					}
					fireAt = &t
				}
				// Some models emit the optional object with empty defaults even for a
				// time-only job. Ignore only a completely empty trigger on creation;
				// a partial event rule must still fail rather than silently changing intent.
				if strings.TrimSpace(a.Expr) != "" && at == "" && emptyTrigger(a.Trigger) {
					a.Trigger = nil
				}
				if a.Expr != "" {
					if err := checkDayFields(a.Expr); err != nil {
						return "", err
					}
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
				id, err := s.SaveCron(ctx, Cron{Name: a.Name, Expr: a.Expr, Prompt: a.Prompt, Enabled: true, Trigger: a.Trigger, Once: fireAt != nil, NextRun: fireAt})
				if err != nil {
					return "", err
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "Cron #%d created", id)
				if fireAt != nil {
					fmt.Fprintf(&sb, "; fires once at %s, then finishes itself", fireAt.In(s.loc(ctx)).Format("Mon 2006-01-02 15:04 MST"))
				}
				if a.Expr != "" {
					if sched, serr := cron.Parse(a.Expr); serr == nil {
						fmt.Fprintf(&sb, "; next run %s", sched.Next(time.Now().In(s.loc(ctx))).Format("Mon 2006-01-02 15:04 MST"))
					}
				}
				if a.Trigger != nil {
					fmt.Fprintf(&sb, "; fires on %s", a.Trigger.describe())
				}
				sb.WriteString(".")
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "cron_list", Category: "autonomy", Risk: tools.RiskRead,
			Description: "List scheduled jobs with short prompt previews. Before replacing a prompt, call cron_list with its id to read the complete prompt; long prompts are paged with offset. Shows enabled, finished and event-triggered jobs.",
			Params:      tools.Obj("", tools.Int("id", "optional job id to inspect its full prompt"), tools.Int("offset", "prompt character offset when id is set"), tools.Int("limit", "prompt page size, default 12000, maximum 30000")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					ID     int64 `json:"id"`
					Offset int   `json:"offset"`
					Limit  int   `json:"limit"`
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Offset < 0 {
					return "", errors.New("offset cannot be negative")
				}
				if a.ID == 0 && a.Offset > 0 {
					return "", errors.New("offset requires a job id")
				}
				cs, err := s.Crons(ctx)
				if err != nil {
					return "", err
				}
				var sb strings.Builder
				for _, c := range cs {
					if a.ID != 0 && c.ID != a.ID {
						continue
					}
					nx := "-"
					if c.Enabled && c.NextRun != nil {
						nx = c.NextRun.In(s.loc(ctx)).Format("2006-01-02 15:04 MST")
					}
					state := fmt.Sprintf("enabled=%v next=%s", c.Enabled, nx)
					if c.FinishedAt != nil {
						state = "FINISHED " + c.FinishedAt.In(s.loc(ctx)).Format("2006-01-02") + ": " + c.FinishedNote
					}
					if c.System {
						state += " (built-in)"
					}
					when := c.Expr
					if c.Once {
						nx := "its time"
						if c.NextRun != nil {
							nx = c.NextRun.In(s.loc(ctx)).Format("2006-01-02 15:04 MST")
						}
						when = "once at " + nx
					}
					if c.Trigger != nil && when == "" {
						when = "tracker events"
					}
					fmt.Fprintf(&sb, "#%d %q [%s] %s\n", c.ID, c.Name, when, state)
					if c.Trigger != nil {
						fmt.Fprintf(&sb, "    fires on: %s\n", c.Trigger.describe())
					}
					if a.ID == 0 {
						pr := []rune(strings.Join(strings.Fields(c.Prompt), " "))
						if len(pr) > 220 {
							fmt.Fprintf(&sb, "    prompt: %s… [preview; use cron_list id=%d for the full prompt]\n", string(pr[:220]), c.ID)
						} else {
							fmt.Fprintf(&sb, "    prompt: %s\n", string(pr))
						}
						continue
					}
					text := []rune(c.Prompt)
					if a.Offset > len(text) {
						return "", fmt.Errorf("offset exceeds prompt length (%d characters)", len(text))
					}
					limit := a.Limit
					if limit <= 0 {
						limit = 12000
					}
					if limit > 30000 {
						limit = 30000
					}
					end := min(len(text), a.Offset+limit)
					fmt.Fprintf(&sb, "    prompt:\n%s\n", string(text[a.Offset:end]))
					if end < len(text) {
						fmt.Fprintf(&sb, "[continue with cron_list id=%d offset=%d]\n", c.ID, end)
					}
				}
				if sb.Len() == 0 {
					if a.ID != 0 {
						return "", fmt.Errorf("cron #%d does not exist", a.ID)
					}
					return "No scheduled jobs.", nil
				}
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "cron_update", Category: "autonomy", Risk: tools.RiskWrite,
			Description: "Change a scheduled job in place: any of name, expr (cron expression), prompt, enabled, trigger (fire on tracker events — the same object cron_create takes). Only what you pass changes. Use it instead of creating a near-duplicate — e.g. add a new item to the prompt of the job that already checks the others. Built-in jobs are not changeable by agents.",
			Params: tools.Obj("id", tools.Int("id", "cron id (cron_list)"), tools.Str("name", "new label"), tools.Str("expr", "new cron expression"),
				tools.Str("prompt", "the complete new standing prompt (it replaces the old one; first read cron_list id)"), tools.Bool("enabled", "switch it on or off"), tools.Bool("clear_trigger", "remove the tracker trigger; requires a remaining schedule"),
				triggerParam()),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					ID                 int64
					Name, Expr, Prompt *string
					Enabled            *bool
					ClearTrigger       bool `json:"clear_trigger"`
					Trigger            *Trigger
				}](raw)
				if err != nil {
					return "", err
				}
				if a.Expr != nil {
					if err := checkDayFields(*a.Expr); err != nil {
						return "", err
					}
				}
				if a.ClearTrigger && a.Trigger != nil {
					return "", errors.New("provide either trigger or clear_trigger, not both")
				}
				c, err := s.UpdateCron(ctx, a.ID, CronPatch{Name: a.Name, Expr: a.Expr, Prompt: a.Prompt, Enabled: a.Enabled, Trigger: a.Trigger, ClearTrigger: a.ClearTrigger})
				if err != nil {
					return "", err
				}
				mode := c.Expr
				if c.Trigger != nil {
					if mode == "" {
						mode = "fires on " + c.Trigger.describe()
					} else {
						mode += "; also fires on " + c.Trigger.describe()
					}
				}
				return fmt.Sprintf("Cron #%d %q updated (%s, enabled=%v).", c.ID, c.Name, mode, c.Enabled), nil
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

// triggerParam is the `trigger` argument shared by cron_create and cron_update: the compact object
// that makes a job event-driven. The schema is the agent's only teacher for what a tracker event is.
func triggerParam() tools.Prop {
	var def map[string]any
	_ = json.Unmarshal(tools.Obj("tracker",
		tools.Str("tracker", "name of the tracker whose events fire the job, exactly as tracker_read without arguments shows it"),
		tools.StrList("kinds", "only these event kinds fire it: added, changed, missing, back, removed, alert — omit for any"),
		tools.Str("key", "only the row with this key"),
		tools.Str("column", "only when this column is among the event's changed columns; an alert's data keys are 'value' and 'target'"),
		tools.Str("contains", "the column's new value must contain this text (case-insensitive)")),
		&def)
	def["description"] = "fires the job on events the tracker observed, instead of (or besides) a schedule"
	return tools.Prop{Name: "trigger", Def: def}
}

// emptyTrigger distinguishes an unused optional object from a malformed event rule.
func emptyTrigger(t *Trigger) bool {
	if t == nil {
		return false
	}
	if strings.TrimSpace(t.Tracker) != "" || strings.TrimSpace(t.Key) != "" || strings.TrimSpace(t.Column) != "" || strings.TrimSpace(t.Contains) != "" {
		return false
	}
	for _, k := range t.Kinds {
		if strings.TrimSpace(k) != "" {
			return false
		}
	}
	return true
}
