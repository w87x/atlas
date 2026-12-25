package scheduler

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"atlas/internal/cron"
	"atlas/internal/settings"
	"atlas/internal/textmatch"
)

// Job hygiene. Jobs get created one at a time, and nobody reads them together afterwards: "check Avito
// price for X", "…for Y" and "…for Z" run as three jobs; a job whose approach keeps failing keeps being
// run as written. This reviews them:
//
//	merge    near-duplicate jobs that are the same check over different items become one
//	rewrite  a job that keeps failing is rewritten from the evidence of its runs
//
// Each review ends as a proposal. What happens to it follows the autonomy dial (Settings.Autonomy.JobsMode):
// safe — it waits in Autonomy → Schedules; guarded — a small rewrite is applied at once, merges wait; armed —
// applied at once. Every change keeps the old version (cron_history), so it can be undone.

type JobProposal struct {
	ID        int64      `json:"id"`
	Kind      string     `json:"kind"`
	CronIDs   []int64    `json:"cron_ids"`
	Names     []string   `json:"names"`
	Title     string     `json:"title"`
	NewPrompt string     `json:"new_prompt"`
	NewExpr   string     `json:"new_expr"`
	OldPrompt string     `json:"old_prompt"`
	Rationale string     `json:"rationale"`
	Evidence  string     `json:"evidence"`
	Status    string     `json:"status"`
	Auto      bool       `json:"auto"`
	UndoIDs   []int64    `json:"undo_ids"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

func (s *Service) JobProposals(ctx context.Context, status string) ([]JobProposal, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, kind, cron_ids, title, new_prompt, new_expr, rationale, evidence, status, auto, undo_ids, created_at, decided_at FROM job_proposals
		WHERE ($1='' OR status=$1) ORDER BY id DESC LIMIT 100`, status)
	if err != nil {
		return nil, err
	}
	var out []JobProposal
	for rows.Next() {
		var p JobProposal
		if rows.Scan(&p.ID, &p.Kind, &p.CronIDs, &p.Title, &p.NewPrompt, &p.NewExpr, &p.Rationale, &p.Evidence, &p.Status, &p.Auto, &p.UndoIDs, &p.CreatedAt, &p.DecidedAt) == nil {
			out = append(out, p)
		}
	}
	rows.Close()
	for i := range out {
		for j, id := range out[i].CronIDs {
			var name, prompt string
			if s.DB.QueryRow(ctx, `SELECT name, prompt FROM crons WHERE id=$1`, id).Scan(&name, &prompt) == nil {
				out[i].Names = append(out[i].Names, fmt.Sprintf("#%d %s", id, name))
				if j == 0 || out[i].Kind == "rewrite" {
					out[i].OldPrompt = prompt
				}
			}
		}
	}
	return out, nil
}

// jobsDistance is how different two prompts are, 0 (same words) to 1 (nothing in common).
func jobsDistance(a, b string) float64 {
	set := func(x string) map[string]bool {
		m := map[string]bool{}
		for _, t := range textmatch.Tokens(x) {
			if len(t) > 2 {
				m[t] = true
			}
		}
		return m
	}
	sa, sb := set(a), set(b)
	if len(sa) == 0 || len(sb) == 0 {
		return 1
	}
	inter := 0
	for t := range sa {
		if sb[t] {
			inter++
		}
	}
	return 1 - float64(inter)/float64(len(sa)+len(sb)-inter)
}

// llmCallTimeout bounds one model call of the job review: generous, because a slow local model needs
// minutes for a big prompt.
const llmCallTimeout = 15 * time.Minute

const mergePrompt = `You manage a user's scheduled jobs. Below are several jobs that look alike. Decide whether they are really ONE kind of check run over different items (or plain duplicates), which should be a single job.
If yes: write the single merged prompt. It must cover every item, keep every threshold, condition and instruction of each job, keep telling the agent to reply exactly NO_REPLY when there is nothing to report, and name each item explicitly. Choose the schedule (cron expression) that serves the most demanding of them.
If any job needs different logic or a different schedule for a real reason, answer same=false.
Answer JSON only: {"same":true|false,"prompt":"...","expr":"...","why":"one or two sentences"}`

var numberRe = regexp.MustCompile(`\d[\d\s.,]*\d|\d`)

// keepsNumbers reports whether every figure in the original prompts (thresholds, limits, counts) still
// appears in the new text. A rewrite or merge that drops or changes a number has changed what the job
// means, whatever the model says it did.
func keepsNumbers(originals []string, newText string) bool {
	norm := func(x string) string { return strings.NewReplacer(" ", "", ",", "", ".", "", "\u00a0", "").Replace(x) }
	have := norm(newText)
	for _, o := range originals {
		for _, n := range numberRe.FindAllString(o, -1) {
			if d := norm(n); len(d) >= 3 && !strings.Contains(have, d) {
				return false
			}
		}
	}
	return true
}

const rewritePrompt = `You review one scheduled job of a user's AI assistant. You get its prompt and how its recent runs went.
Decide whether the prompt should change so the job stops failing — for example an approach known to fail replaced by one that worked before, a missing detail added, a wrong assumption fixed. Change only what the evidence supports. Keep the job's purpose, its conditions and thresholds, and the instruction to reply exactly NO_REPLY when there is nothing to report.
If the evidence does not point to a prompt problem (the site was down, the model failed, nothing is learned yet), answer revise=false.
Answer JSON only: {"revise":true|false,"prompt":"the complete new prompt","why":"one or two sentences citing the evidence"}`

type jobRow struct {
	ID      int64
	Name    string
	Agent   string
	Expr    string
	Prompt  string
	Enabled bool
	Trigger *Trigger
}

func (s *Service) activeJobs(ctx context.Context) []jobRow {
	// one-shot jobs are left alone: a reminder that fires once must not be merged
	// into a recurring job (or rewritten) by the review pass — it dies on its own
	rows, err := s.DB.Query(ctx, `SELECT id, name, agent, expr, prompt, enabled, trigger FROM crons WHERE NOT system AND enabled AND finished_at IS NULL AND NOT once ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []jobRow
	for rows.Next() {
		var j jobRow
		if rows.Scan(&j.ID, &j.Name, &j.Agent, &j.Expr, &j.Prompt, &j.Enabled, &j.Trigger) == nil {
			out = append(out, j)
		}
	}
	return out
}

func (s *Service) hasOpenProposal(ctx context.Context, id int64) bool {
	var n int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM job_proposals WHERE $1=ANY(cron_ids) AND (status='pending' OR (status='dismissed' AND decided_at > now()-interval '14 days'))`, id).Scan(&n)
	return n > 0
}

// clusterJobs groups the active jobs into near-duplicate clusters by prompt similarity (union-find over
// pairs closer than the threshold), smallest id first. The model is never asked what "alike" means.
func clusterJobs(jobs []jobRow, threshold float64) [][]jobRow {
	parent := map[int64]int64{}
	var find func(int64) int64
	find = func(x int64) int64 {
		if parent[x] == 0 || parent[x] == x {
			parent[x] = x
			return x
		}
		parent[x] = find(parent[x])
		return parent[x]
	}
	for i := range jobs {
		for k := i + 1; k < len(jobs); k++ {
			if jobsDistance(jobs[i].Prompt, jobs[k].Prompt) <= threshold {
				parent[find(jobs[k].ID)] = find(jobs[i].ID)
			}
		}
	}
	clusters := map[int64][]jobRow{}
	for _, j := range jobs {
		r := find(j.ID)
		clusters[r] = append(clusters[r], j)
	}
	var roots []int64
	for r, c := range clusters {
		if len(c) >= 2 {
			roots = append(roots, r)
		}
	}
	sort.Slice(roots, func(a, b int) bool { return roots[a] < roots[b] })
	out := make([][]jobRow, 0, len(roots))
	for _, r := range roots {
		out = append(out, clusters[r])
	}
	return out
}

// ReviewJobs looks for jobs to merge or rewrite and files proposals (applying them per the dial). It
// returns how many it made.
func (s *Service) ReviewJobs(ctx context.Context) (int, error) {
	if s.LLM == nil || s.LLM.RoleRef(ctx, "chat") == "" {
		return 0, errors.New("no model configured")
	}
	made := 0
	jobs := s.activeJobs(ctx)

	// merge: clusters of jobs that read like the same check — never the event-driven ones, though: a
	// merged prompt is standing words on a schedule, and what fires a trigger cannot survive the merge
	var scheduled []jobRow
	for _, j := range jobs {
		if j.Trigger == nil {
			scheduled = append(scheduled, j)
		}
	}
	for _, c := range clusterJobs(scheduled, 0.5) {
		if len(c) > 6 {
			c = c[:6]
		}
		skip := false
		for _, j := range c {
			skip = skip || s.hasOpenProposal(ctx, j.ID)
		}
		if skip {
			continue
		}
		var sb strings.Builder
		var ids []int64
		var names []string
		for _, j := range c {
			fmt.Fprintf(&sb, "JOB #%d %q — schedule %s\nPROMPT: %s\n\n", j.ID, j.Name, j.Expr, j.Prompt)
			ids = append(ids, j.ID)
			names = append(names, j.Name)
		}
		var v struct {
			Same   *bool  `json:"same"`
			Prompt string `json:"prompt"`
			Expr   string `json:"expr"`
			Why    string `json:"why"`
		}
		cctx, cancel := context.WithTimeout(ctx, llmCallTimeout)
		err := s.LLM.CompleteJSON(cctx, s.LLM.ActionRef(cctx, "jobs_review", "chat"), mergePrompt, sb.String(), &v)
		cancel()
		if err != nil || v.Same == nil || !*v.Same || strings.TrimSpace(v.Prompt) == "" {
			continue
		}
		if e := strings.TrimSpace(v.Expr); e != "" {
			if _, perr := cron.Parse(e); perr != nil {
				v.Expr = ""
			}
		}
		var originals []string
		for _, j := range c {
			originals = append(originals, j.Prompt)
		}
		if !keepsNumbers(originals, v.Prompt) {
			continue // the merged prompt lost a threshold or limit: leave the jobs as they are
		}
		id, err := s.addJobProposal(ctx, "merge", ids, "Merge "+strings.Join(names, ", "), v.Prompt, v.Expr, v.Why, "")
		if err == nil {
			made++
			s.settle(ctx, id)
		}
	}

	// rewrite: jobs whose runs keep going wrong
	for _, j := range s.activeJobs(ctx) {
		if s.hasOpenProposal(ctx, j.ID) {
			continue
		}
		evidence, troubled := s.jobEvidence(ctx, j)
		if !troubled {
			continue
		}
		var v struct {
			Revise *bool  `json:"revise"`
			Prompt string `json:"prompt"`
			Why    string `json:"why"`
		}
		cctx, cancel := context.WithTimeout(ctx, llmCallTimeout)
		err := s.LLM.CompleteJSON(cctx, s.LLM.ActionRef(cctx, "jobs_review", "chat"), rewritePrompt, "THE JOB #"+fmt.Sprint(j.ID)+" "+j.Name+" (schedule "+j.Expr+")\nPROMPT: "+j.Prompt+"\n\n"+evidence, &v)
		cancel()
		if err != nil || v.Revise == nil || !*v.Revise || strings.TrimSpace(v.Prompt) == "" || strings.TrimSpace(v.Prompt) == strings.TrimSpace(j.Prompt) || !keepsNumbers([]string{j.Prompt}, v.Prompt) {
			continue
		}
		id, err := s.addJobProposal(ctx, "rewrite", []int64{j.ID}, "Rewrite "+j.Name, v.Prompt, "", v.Why, evidence)
		if err == nil {
			made++
			s.settle(ctx, id)
		}
	}
	return made, nil
}

// jobEvidence gathers what bears on a job's prompt and whether there is reason to look at it at all. The
// single-agent port carries the runs themselves; PRISM also folded in runbooks, learned lessons and
// memory facts, none of which exist here.
func (s *Service) jobEvidence(ctx context.Context, j jobRow) (string, bool) {
	// only runs since the job was last changed count: failures of a prompt that has since been rewritten are not evidence against the new one
	var same int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM crons WHERE lower(name)=lower($1)`, j.Name).Scan(&same)
	if same > 1 {
		return "", false // runs are told apart by job name; with two jobs of one name they cannot be attributed
	}
	var since time.Time
	_ = s.DB.QueryRow(ctx, `SELECT COALESCE(max(at), 'epoch') FROM cron_history WHERE cron_id=$1`, j.ID).Scan(&since)
	rows, err := s.DB.Query(ctx, `SELECT status, left(COALESCE(NULLIF(error,''), result), 140), created_at FROM tasks WHERE from_kind='cron' AND from_name=$1 AND created_at > $2 ORDER BY id DESC LIMIT 8`, j.Name, since)
	if err != nil {
		return "", false
	}
	var sb strings.Builder
	bad, total := 0, 0
	sb.WriteString("RECENT RUNS (newest first):\n")
	for rows.Next() {
		var st, note string
		var at time.Time
		if rows.Scan(&st, &note, &at) == nil {
			total++
			if st == "failed" || st == "partial" {
				bad++
			}
			fmt.Fprintf(&sb, "- %s %s: %s\n", at.Format("2 Jan"), st, strings.Join(strings.Fields(note), " "))
		}
	}
	rows.Close()
	if bad < 2 {
		return "", false
	}
	return sb.String(), total > 0
}

func (s *Service) addJobProposal(ctx context.Context, kind string, ids []int64, title, prompt, expr, why, evidence string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `INSERT INTO job_proposals (kind, cron_ids, title, new_prompt, new_expr, rationale, evidence) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		kind, ids, title, strings.TrimSpace(prompt), strings.TrimSpace(expr), strings.TrimSpace(why), evidence).Scan(&id)
	if err == nil {
		s.emit("jobs.proposal", map[string]any{"id": id, "title": title})
	}
	return id, err
}

// settle applies a fresh proposal if the dial says so.
func (s *Service) settle(ctx context.Context, id int64) {
	level := settings.Load(ctx, s.Settings, settings.KeyAutonomy, settings.DefaultAutonomy()).JobsLevel()
	ps, err := s.JobProposals(ctx, "pending")
	if err != nil {
		return
	}
	for _, p := range ps {
		if p.ID != id {
			continue
		}
		apply := level == "armed" || (level == "guarded" && p.Kind == "rewrite" && jobsDistance(p.OldPrompt, p.NewPrompt) <= 0.35)
		if apply {
			if err := s.ApplyJobProposal(ctx, id, true); err == nil && s.Notify != nil {
				s.Notify("autonomy", "info", "Scheduled job changed by itself", p.Title+" — "+p.Rationale+" (undo it in Autonomy → Schedules)")
			}
		} else if s.Notify != nil {
			s.Notify("autonomy", "info", "A scheduled job could be improved", p.Title+" — "+p.Rationale)
		}
	}
}

// ApplyJobProposal carries a proposal out: a merge keeps the first job (with the merged prompt) and
// finishes the others; a rewrite changes the one job's prompt. What it changed is recorded so it can be
// undone.
func (s *Service) ApplyJobProposal(ctx context.Context, id int64, auto bool) error {
	var kind, prompt, expr string
	var ids []int64
	var status string
	if err := s.DB.QueryRow(ctx, `SELECT kind, cron_ids, new_prompt, new_expr, status FROM job_proposals WHERE id=$1`, id).Scan(&kind, &ids, &prompt, &expr, &status); err != nil {
		return errors.New("no such proposal")
	}
	if status != "pending" {
		return fmt.Errorf("proposal already %s", status)
	}
	if len(ids) == 0 {
		return errors.New("the proposal has no jobs")
	}
	keeper := ids[0]
	why := fmt.Sprintf("job proposal #%d (%s)", id, kind)
	patch := CronPatch{Prompt: &prompt}
	if expr != "" {
		patch.Expr = &expr
	}
	hist := []int64{}
	if h, err := s.recordHistory(ctx, keeper, why); err == nil {
		hist = append(hist, h)
	}
	if _, err := s.UpdateCron(ctx, keeper, patch); err != nil {
		return err
	}
	if kind == "merge" {
		for _, other := range ids[1:] {
			if h, err := s.recordHistory(ctx, other, why); err == nil {
				hist = append(hist, h)
			}
			_ = s.FinishCron(ctx, other, fmt.Sprintf("merged into #%d", keeper))
		}
	}
	_, err := s.DB.Exec(ctx, `UPDATE job_proposals SET status='applied', auto=$2, decided_at=now(), undo_ids=$3 WHERE id=$1`, id, auto, hist)
	return err
}

func (s *Service) DismissJobProposal(ctx context.Context, id int64) error {
	_, err := s.DB.Exec(ctx, `UPDATE job_proposals SET status='dismissed', decided_at=now() WHERE id=$1 AND status='pending'`, id)
	return err
}

// UndoJobProposal puts every job a proposal changed back as it was.
func (s *Service) UndoJobProposal(ctx context.Context, id int64) error {
	var undo []int64
	var status string
	if err := s.DB.QueryRow(ctx, `SELECT undo_ids, status FROM job_proposals WHERE id=$1`, id).Scan(&undo, &status); err != nil || status != "applied" {
		return errors.New("nothing to undo")
	}
	for i := len(undo) - 1; i >= 0; i-- {
		var cid int64
		var c Cron
		if s.DB.QueryRow(ctx, `SELECT cron_id, name, agent, expr, prompt, enabled FROM cron_history WHERE id=$1`, undo[i]).Scan(&cid, &c.Name, &c.Agent, &c.Expr, &c.Prompt, &c.Enabled) != nil {
			continue
		}
		c.ID = cid
		c.Enabled = true // a job that was merged away comes back switched on
		// cron_history predates triggers: undo restores what it recorded and keeps the trigger the row
		// carries, so undoing a change cannot strip a job of what fires it
		_ = s.DB.QueryRow(ctx, `SELECT trigger FROM crons WHERE id=$1`, cid).Scan(&c.Trigger)
		if _, err := s.SaveCronWhy(ctx, c, fmt.Sprintf("undo of job proposal #%d", id)); err != nil {
			return err
		}
	}
	_, err := s.DB.Exec(ctx, `UPDATE job_proposals SET status='undone', decided_at=now() WHERE id=$1`, id)
	return err
}

// maybeReviewJobs runs the review about once a week (the sweep interval PRISM used), whenever the
// scheduler tick reaches it and a model is reachable. The autonomy dial governs what happens to a
// proposal; the sweep only reads.
func (s *Service) maybeReviewJobs(ctx context.Context) {
	if s.LLM == nil {
		return
	}
	if down, _, _ := s.LLM.Down(); down {
		return
	}
	var lastRun time.Time
	if ok, _ := s.Settings.Get(ctx, "jobs_review_at", &lastRun); ok && time.Since(lastRun) < 7*24*time.Hour {
		return
	}
	_ = s.Settings.Set(ctx, "jobs_review_at", time.Now())
	_, _ = s.ReviewJobs(ctx)
}

// MaybeReviewJobs is maybeReviewJobs for a caller outside the tick (the crons.review RPC): the same
// once-a-week knob, so a review request when a pass ran recently is a quiet no-op.
func (s *Service) MaybeReviewJobs(ctx context.Context) { s.maybeReviewJobs(ctx) }

// ── reply-to-act briefings ───────────────────────────────────────────────────

// A briefing can carry the schedule whose run produced it (briefings.parent_cron_id): the user's reply is
// then an instruction — "go" runs a fresh pass built from the schedule's standing prompt plus the reply
// (internal/app/briefings.go). This sweep turns finished runs of briefing schedules into those linked
// briefings, so a reply has something to act on. A schedule opts in by asking for it: its prompt or name
// says "briefing" (the seeded "Morning briefing" example does). Silent runs (NO_REPLY) and failed ones
// post nothing — they are not a briefing, there is nothing to act on.

const cronBriefingSweptKey = "cron_briefing_swept"

func (s *Service) sweepCronBriefings(ctx context.Context) {
	if s.Tasks == nil || s.Settings == nil {
		return
	}
	var swept int64
	if ok, _ := s.Settings.Get(ctx, cronBriefingSweptKey, &swept); !ok {
		// the first sweep only sets the baseline: runs that finished before the feature existed were
		// already reported through the notification flow and must not flood the Briefings tab
		_ = s.DB.QueryRow(ctx, `SELECT COALESCE(max(id),0) FROM tasks WHERE from_kind='cron'`).Scan(&swept)
		_ = s.Settings.Set(ctx, cronBriefingSweptKey, swept)
		return
	}
	runners := map[string]Cron{}
	rows, err := s.DB.Query(ctx, `SELECT `+cronCols+` FROM crons
		WHERE NOT system AND enabled AND finished_at IS NULL AND (name ILIKE '%briefing%' OR prompt ILIKE '%briefing%')`)
	if err != nil {
		return
	}
	for rows.Next() {
		var c Cron
		if err := scanCron(rows, &c); err != nil {
			// a schema mismatch here used to drop the row without a word; refuse to sweep blind
			s.logf("warn", "briefings sweep: unreadable cron row: %v", err)
			rows.Close()
			return
		}
		runners[c.Name] = c
	}
	rows.Close()
	tr, err := s.DB.Query(ctx, `SELECT id, from_name, result FROM tasks WHERE from_kind='cron' AND status='done' AND id > $1 ORDER BY id LIMIT 20`, swept)
	if err != nil {
		return
	}
	type finishedRun struct {
		id     int64
		from   string
		result string
	}
	var runs []finishedRun
	for tr.Next() {
		var r finishedRun
		if tr.Scan(&r.id, &r.from, &r.result) == nil {
			runs = append(runs, r)
		}
	}
	tr.Close()
	for _, r := range runs {
		if c, ok := runners[r.from]; ok {
			if txt := strings.TrimSpace(r.result); txt != "" && !strings.Contains(strings.ToUpper(txt), "NO_REPLY") {
				var id int64
				if err := s.DB.QueryRow(ctx, `INSERT INTO briefings(agent, title, body, importance, kind, parent_cron_id) VALUES($1,$2,$3,2,'briefing',$4) RETURNING id`,
					c.Agent, c.Name, txt, c.ID).Scan(&id); err == nil {
					// A briefing schedule is a digest of a moving state, and the schedule id is its
					// stable subject: today's report replaces what yesterday's still-unread one had to
					// say (AddBriefing does the same for subject-keyed briefings like tracker alerts).
					// Without this, an unread "E01 released" keeps nagging beside today's "E01+E02
					// released" — the user reads the newest, and the older one is retired unread.
					// Already-delivered ones keep their place in history: only what still nags goes.
					if tag, err := s.DB.Exec(ctx, `UPDATE briefings SET status='superseded', superseded_by=$1 WHERE parent_cron_id=$2 AND status='new' AND id<>$1`,
						id, c.ID); err == nil && tag.RowsAffected() > 0 {
						s.emit("briefings.changed", nil)
					}
					s.emit("briefing.new", nil)
				}
			}
		}
		_ = s.Settings.Set(ctx, cronBriefingSweptKey, r.id) // matching or not, the run has been looked at
	}
}
