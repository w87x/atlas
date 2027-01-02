// Package scheduler runs atlas's autonomy: cron jobs (each firing starts a fresh session of
// the single agent with a standing prompt) and the Heartbeat checklist. Everything is table-driven
// and survives restarts.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/cron"
	"atlas/internal/llm"
	"atlas/internal/settings"
	"atlas/internal/tasks"
)

// Trigger is the event half of a cron: what makes the job fire on what a tracker observed instead of
// on the clock. Empty filters do not filter (kinds omitted = any event). A cron may carry both an Expr
// and a Trigger; matching lives in triggers.go.
type Trigger struct {
	Tracker  string   `json:"tracker"`
	Kinds    []string `json:"kinds,omitempty"`
	Key      string   `json:"key,omitempty"`
	Column   string   `json:"column,omitempty"`
	Contains string   `json:"contains,omitempty"`
}

type Cron struct {
	ID      int64      `json:"id"`
	Name    string     `json:"name"`
	Agent   string     `json:"agent"`
	Expr    string     `json:"expr"`
	Trigger *Trigger   `json:"trigger,omitempty"`
	Prompt  string     `json:"prompt"`
	Enabled bool       `json:"enabled"`
	System  bool       `json:"system"`
	LastRun *time.Time `json:"last_run,omitempty"`
	NextRun *time.Time `json:"next_run,omitempty"`
	// Once: the job fires a single time at NextRun and then finishes itself (see once.go) — the
	// once-shaped half of scheduling, which a recurring expression cannot say honestly.
	Once bool `json:"once,omitempty"`
	// FinishedAt/FinishedNote: the job did what it was for (cron_finish); it is switched off but kept.
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	FinishedNote string     `json:"finished_note,omitempty"`
	Issues       []string   `json:"issues,omitempty"`
}

// CronPreview shows when an expression will fire in the configured time zone.
type CronPreview struct {
	Next    []time.Time `json:"next"`
	Display []string    `json:"display"`
	Warning string      `json:"warning,omitempty"`
}

type Service struct {
	DB       *pgxpool.Pool
	Settings *settings.Store
	Tasks    *tasks.Store
	// LLM, when set, is consulted before an automatic firing: with no model reachable the run is
	// skipped and made up on the next tick rather than queued into a growing pile of failures.
	LLM  *llm.Router
	Emit func(typ string, data any)
	Logf func(level, source, format string, args ...any)
	// Notify reports scheduler events to the notification centre (may be nil).
	Notify func(kind, level, title, text string)

	mu      sync.Mutex
	running bool
	// lastFire: the per-cron event cooldown stamp of FireEvents (triggers.go).
	lastFire map[int64]time.Time
	// quietNotified: the once-per-window-open flag of the tick loop (quiet.go); only tickCrons
	// touches it, and only the tick's own goroutine runs there.
	quietNotified bool
}

func (s *Service) emit(t string, d any) {
	if s.Emit != nil {
		s.Emit(t, d)
	}
}

func (s *Service) logf(level, format string, args ...any) {
	if s.Logf != nil {
		s.Logf(level, "scheduler", format, args...)
	} else {
		log.Printf("[%s] scheduler: "+format, append([]any{level}, args...)...)
	}
}

// loc is the user's time zone.
func (s *Service) loc(ctx context.Context) *time.Location {
	g := settings.Load(ctx, s.Settings, settings.KeyGeneral, settings.General{})
	if g.Timezone != "" {
		if l, err := time.LoadLocation(g.Timezone); err == nil {
			return l
		}
	}
	return time.Local
}

func (s *Service) autonomy(ctx context.Context) settings.Autonomy {
	return settings.Load(ctx, s.Settings, settings.KeyAutonomy, settings.Autonomy{Enabled: true})
}

// Start seeds the built-in schedules on an empty table and runs the tick loop until ctx ends.
// There is no Stop: cancelling ctx ends the loop, and the missed-run semantics of tickCrons make a
// restart catch up with at most one firing per schedule.
func (s *Service) Start(ctx context.Context) {
	go func() {
		if err := s.SeedDefaults(ctx); err != nil {
			s.logf("warn", "seeding built-in schedules: %v", err)
		}
		s.warnDayFields(ctx)
		s.tick(ctx)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.tick(ctx)
			}
		}
	}()
}

func (s *Service) tick(ctx context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.running = false; s.mu.Unlock() }()
	if !s.autonomy(ctx).Enabled {
		return
	}
	s.tickCrons(ctx)
	s.sweepCronBriefings(ctx)
	go s.maybeReviewJobs(context.WithoutCancel(ctx))
}

// ── crons ───────────────────────────────────────────────────────────────────

const cronCols = `id,name,agent,expr,prompt,enabled,system,last_run,next_run,finished_at,finished_note,trigger,once`

// scanCron is the one place a cron row is decoded. The Scan order must match cronCols exactly, and
// every caller goes through here so a column added to one can never drift from the other. The Scan
// lists used to be inline at three call sites, two of which ignored the error — a drifted column
// would have silently dropped every row and the briefings sweep and trigger firing would just
// quietly do nothing. Now the callers must face the error.
func scanCron(rows pgx.Rows, c *Cron) error {
	return rows.Scan(&c.ID, &c.Name, &c.Agent, &c.Expr, &c.Prompt, &c.Enabled, &c.System, &c.LastRun, &c.NextRun,
		&c.FinishedAt, &c.FinishedNote, &c.Trigger, &c.Once)
}

func (s *Service) Crons(ctx context.Context) ([]Cron, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+cronCols+` FROM crons ORDER BY system DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cron
	for rows.Next() {
		var c Cron
		if err := scanCron(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	for i := range out {
		c := &out[i]
		if c.Enabled && !c.System {
			if issue := checkDayFields(c.Expr); issue != nil {
				c.Issues = append(c.Issues, issue.Error())
			}
		}
	}
	return out, nil
}

func (s *Service) PreviewCron(ctx context.Context, expr string) (CronPreview, error) {
	sched, err := cron.Parse(expr)
	if err != nil {
		return CronPreview{}, err
	}
	p := CronPreview{}
	if err := checkDayFields(expr); err != nil {
		p.Warning = err.Error()
	}
	next := time.Now().In(s.loc(ctx))
	for range 3 {
		next = sched.Next(next)
		if next.IsZero() {
			break
		}
		p.Next = append(p.Next, next)
		p.Display = append(p.Display, next.Format("2 Jan 2006 15:04 MST"))
	}
	return p, nil
}

// CronPatch is a partial edit of a job: only the fields that are set change.
type CronPatch struct {
	Name, Expr, Prompt *string
	Enabled            *bool
	Trigger            *Trigger
	ClearTrigger       bool
}

// UpdateCron edits a job in place (an agent that finds a similar job should change it, not create
// another). Built-in jobs are edited from Autonomy → Schedules or the Heartbeat tab only.
func (s *Service) UpdateCron(ctx context.Context, id int64, p CronPatch) (Cron, error) {
	cs, err := s.Crons(ctx)
	if err != nil {
		return Cron{}, err
	}
	var c *Cron
	for i := range cs {
		if cs[i].ID == id {
			c = &cs[i]
		}
	}
	if c == nil {
		return Cron{}, fmt.Errorf("cron #%d does not exist", id)
	}
	if c.System {
		return *c, errors.New("built-in schedules are changed from Autonomy, not by agents")
	}
	if c.Once && (p.Expr != nil || p.Trigger != nil || p.ClearTrigger) {
		return *c, errors.New("a one-shot job fires once at its time; finish it with cron_finish and create the recurring or event-driven job you meant instead")
	}
	if p.Name != nil {
		c.Name = strings.TrimSpace(*p.Name)
	}
	if p.Expr != nil {
		c.Expr = strings.TrimSpace(*p.Expr)
	}
	if p.Prompt != nil {
		c.Prompt = strings.TrimSpace(*p.Prompt)
	}
	if p.Enabled != nil {
		c.Enabled = *p.Enabled
	}
	if p.ClearTrigger {
		c.Trigger = nil
	} else if p.Trigger != nil {
		c.Trigger = p.Trigger
	}
	if _, err := s.SaveCronWhy(ctx, *c, "changed by an agent"); err != nil {
		return *c, err
	}
	return *c, nil
}

// FinishCron marks a job as having done what it was for: switched off, kept in the list with the reason.
func (s *Service) FinishCron(ctx context.Context, id int64, note string) error {
	var sys bool
	if err := s.DB.QueryRow(ctx, `SELECT system FROM crons WHERE id=$1`, id).Scan(&sys); err != nil {
		return fmt.Errorf("cron #%d does not exist", id)
	}
	if sys {
		return errors.New("built-in schedules cannot be finished (switch them off in Autonomy)")
	}
	_, err := s.DB.Exec(ctx, `UPDATE crons SET enabled=false, finished_at=now(), finished_note=$2 WHERE id=$1`, id, strings.TrimSpace(note))
	return err
}

func (s *Service) SaveCron(ctx context.Context, c Cron) (int64, error) {
	return s.SaveCronWhy(ctx, c, "edited")
}

// SaveCronWhy is SaveCron that records, when it changes an existing job, what the job was before and
// why it changed.
func (s *Service) SaveCronWhy(ctx context.Context, c Cron, why string) (int64, error) {
	if strings.TrimSpace(c.Agent) == "" { // the single agent; an empty column would break firing
		c.Agent = "Atlas"
	}
	if err := normalizeTrigger(c.Trigger); err != nil {
		return 0, err
	}
	if strings.TrimSpace(c.Expr) == "" && c.Trigger == nil && !c.Once {
		return 0, errors.New("a job needs a cron expression, a tracker trigger, or an at time")
	}
	if c.Once && c.Trigger != nil {
		return 0, errors.New("a one-shot job fires at its time; a tracker trigger is a different mechanism (pick one)")
	}
	if strings.TrimSpace(c.Prompt) == "" || strings.TrimSpace(c.Agent) == "" || strings.TrimSpace(c.Name) == "" {
		return 0, errors.New("name and prompt are required")
	}
	var next any
	if e := strings.TrimSpace(c.Expr); e != "" {
		sched, err := cron.Parse(e)
		if err != nil {
			return 0, err
		}
		next = sched.Next(time.Now().In(s.loc(ctx)))
	}
	if c.Once {
		if c.NextRun == nil {
			return 0, errors.New("a one-shot job needs its firing time")
		}
		if !c.NextRun.After(time.Now().In(s.loc(ctx))) {
			return 0, errors.New("the one-shot time is already in the past")
		}
		next = c.NextRun
	}
	var trig any
	if c.Trigger != nil {
		trig = c.Trigger
	}
	var id int64
	var err error
	if c.ID == 0 {
		err = s.DB.QueryRow(ctx, `INSERT INTO crons(name,agent,expr,prompt,enabled,system,next_run,trigger,once) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
			c.Name, c.Agent, c.Expr, c.Prompt, c.Enabled, c.System, next, trig, c.Once).Scan(&id)
	} else {
		id = c.ID
		if _, herr := s.recordHistory(ctx, c.ID, why); herr != nil && !strings.Contains(herr.Error(), "no rows") {
			s.logf("warn", "cron history: %v", herr)
		}
		var tag pgconn.CommandTag
		tag, err = s.DB.Exec(ctx, `UPDATE crons SET name=$2,agent=$3,expr=$4,prompt=$5,enabled=$6,next_run=$7, finished_at=CASE WHEN $6 THEN NULL ELSE finished_at END, trigger=$8, once=$9 WHERE id=$1`,
			c.ID, c.Name, c.Agent, c.Expr, c.Prompt, c.Enabled, next, trig, c.Once)
		if err == nil && tag.RowsAffected() == 0 {
			return 0, fmt.Errorf("cron #%d does not exist", c.ID)
		}
	}
	return id, err
}

func (s *Service) DeleteCron(ctx context.Context, id int64) error {
	tag, err := s.DB.Exec(ctx, `DELETE FROM crons WHERE id=$1 AND NOT system`, id)
	if err == nil && tag.RowsAffected() == 0 {
		var exists bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM crons WHERE id=$1)`, id).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("cron #%d does not exist", id)
		}
		return errors.New("built-in schedules cannot be deleted (disable them instead)")
	}
	return err
}

func (s *Service) recordHistory(ctx context.Context, cronID int64, reason string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `INSERT INTO cron_history (cron_id, name, agent, expr, prompt, enabled, reason) SELECT id, name, agent, expr, prompt, enabled, $2 FROM crons WHERE id=$1 RETURNING id`, cronID, reason).Scan(&id)
	return id, err
}

// systemCronPriority: built-in maintenance (the Heartbeat) shouldn't sit behind a backlog of ad-hoc
// chat delegation — the queue is priority-ordered (tasks.ClaimNext), so this only changes turn order
// when there's a backlog, never preempts something already running.
const systemCronPriority = 5

// fireCron enqueues one run as a task for the single agent; the orchestrator runs it on the routine
// model and applies the NO_REPLY / worth-telling filter to whatever it answers.
func (s *Service) fireCron(ctx context.Context, c Cron) error {
	input := c.Prompt
	if c.System && c.Name == HeartbeatName {
		input += s.heartbeatRecent(ctx)
	}
	priority := 0
	if c.System {
		priority = systemCronPriority
	}
	_, err := s.Tasks.Create(ctx, tasks.Task{FromKind: "cron", FromName: c.Name, ToAgent: "Atlas", Title: c.Name, Input: input, Priority: priority}, false)
	return err
}

func (s *Service) RunCronNow(ctx context.Context, id int64) error {
	cs, err := s.Crons(ctx)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.ID == id {
			return s.fireCron(ctx, c)
		}
	}
	return errors.New("cron not found")
}

func (s *Service) tickCrons(ctx context.Context) {
	cs, err := s.Crons(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	loc := s.loc(ctx)
	// quiet hours: one pass over the window per tick, not per cron — and the once-per-window-open
	// word to the user (FireEvents skips silently, as its own no-model skip does)
	au := s.autonomy(ctx)
	quiet := quietWindow(au, now, loc)
	if quiet && !s.quietNotified {
		s.quietNotified = true
		s.logf("info", "quiet hours open (%s–%s): scheduled crons held", au.QuietStart, au.QuietEnd)
		if s.Notify != nil {
			s.Notify("cron", "info", "Quiet hours", fmt.Sprintf("scheduled jobs are held until %s — a job due during the window fires once when it closes", au.QuietEnd))
		}
	} else if !quiet {
		s.quietNotified = false
	}
	for _, c := range cs {
		if !c.Enabled {
			continue
		}
		if c.Once {
			s.fireOnce(ctx, c, now)
			continue
		}
		if c.Expr == "" {
			continue // event-driven only: no schedule of its own, it fires through FireEvents
		}
		sched, err := cron.Parse(c.Expr)
		if err != nil {
			continue
		}
		if c.NextRun == nil {
			n := sched.Next(now.In(loc))
			_, _ = s.DB.Exec(ctx, `UPDATE crons SET next_run=$2 WHERE id=$1`, c.ID, n)
			continue
		}
		if c.NextRun.After(now) {
			continue
		}
		if quiet {
			continue // held for the window: next_run stays in the past, the first tick after it fires the job once
		}
		next := sched.Next(now.In(loc))
		_, _ = s.DB.Exec(ctx, `UPDATE crons SET last_run=now(), next_run=$2 WHERE id=$1`, c.ID, next)
		if s.LLM != nil {
			if down, _, _ := s.LLM.Down(); down { // no model is reachable: skip this run rather than queue one more failure
				s.logf("info", "cron %q skipped: no model reachable", c.Name)
				continue
			}
		}
		// a schedule missed by more than its own period (machine asleep) fires once, not repeatedly: next_run was just advanced past now
		if err := s.fireCron(ctx, c); err != nil {
			s.logf("warn", "cron %q failed to enqueue: %v", c.Name, err)
		}
		s.emit("cron.fired", map[string]any{"id": c.ID, "name": c.Name})
		if s.Notify != nil {
			s.Notify("cron", "info", "Schedule fired", fmt.Sprintf("“%s” started", c.Name))
		}
	}
}

// ── defaults ────────────────────────────────────────────────────────────────

// morningBriefingPrompt is written here, not by the model, so the example always tells the agent what
// a briefing should contain (the same discipline as prism's refreshPrompt): one fixed wording, and the
// caller of a job may not quietly change what the job means.
const morningBriefingPrompt = "Compile the morning briefing for the user: unread notifications, new RSS/feed items if the tools exist, download statuses from the NAS, upcoming tracked TV episodes if the tools exist, today's tasks and memory digest highlights. Write it as a briefing."

// SeedDefaults installs the built-in schedules on an empty table (never overwriting user edits): the
// Heartbeat system cron, plus one disabled example job so the list explains itself.
func (s *Service) SeedDefaults(ctx context.Context) error {
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM crons`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	hb := settings.Load(ctx, s.Settings, settings.KeyHeartbeat, settings.Heartbeat{EveryMin: 30, Agent: "Atlas"})
	if hb.Agent == "" {
		hb.Agent = "Atlas"
	}
	if _, err := s.SaveCron(ctx, Cron{Name: HeartbeatName, Agent: hb.Agent, Expr: heartbeatExpr(hb.EveryMin), Prompt: heartbeatPrompt + hb.Checklist, Enabled: hb.Enabled && strings.TrimSpace(hb.Checklist) != "", System: true}); err != nil {
		return err
	}
	_, err := s.SaveCron(ctx, Cron{Name: "Morning briefing", Agent: "Atlas", Expr: "0 9 * * *", Enabled: false, Prompt: morningBriefingPrompt})
	return err
}
