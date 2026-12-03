package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"atlas/internal/tasks"
	"atlas/internal/textutil"
)

// This is the failure half of the skill loop (skilluse.go has the success half): a task that HAD a skill
// injected and still went badly — it ended partial, or its answer says the skill did not work, the way
// the injected note asks the model to say so — gets that skill revised in place with what the run
// taught, instead of atlas only ever distilling new skills. Runs that fail for engine reasons (model
// down, session errors) never reach this: they end the task without a run, and say nothing about the skill.

const (
	// skillRevisePerDay mirrors skillLearnPerDay: a bad day must not thrash the library
	skillRevisePerDay = 2
	skillReviseKey    = "skill_revisions"
)

// skillReviser is the revision half of the skill store, kept off SkillSource (runner.go) so this file is
// the only new surface on the engine's side. The concrete *skills.Store implements it; the agent package
// cannot declare it there because skills imports agent.
type skillReviser interface {
	// Revise rewrites one skill in place and returns its new body and whether it changed.
	Revise(ctx context.Context, skill, agentName string, taskID int64, report string) (string, bool, error)
}

// skillReviseState is the rate cap's memory: which skill was revised when (one bad run a day per skill
// is enough — a revision needs a day of use to prove itself).
type skillReviseState struct {
	Last map[string]time.Time `json:"last"`
}

// maybeReviseSkill is the failure-side sibling of maybeLearnSkill: where that one asks whether a long
// successful task no skill covered is worth writing down, this one takes a task that was given a saved
// skill and still went badly, and has the main model rewrite that skill (frontmatter and working
// substance kept, what failed fixed) straight from the old SKILL.md, what went wrong and the outcome.
// At most once a day per skill, and at most skillRevisePerDay a day overall.
func (e *Engine) maybeReviseSkill(ctx context.Context, t tasks.Task, res *RunResult, covered bool) {
	if e.Skills == nil || !covered || res == nil || e.llmDown() {
		return
	}
	// a run that read untrusted content must not rewrite a skill: the "what went wrong" report is
	// composed from its own tainted output, and the rewritten body is injected with "Follow it"
	// into every future matching task — the same persistence vector skill_write refuses outright
	if res.Tainted {
		return
	}
	rev, ok := e.Skills.(skillReviser)
	if !ok {
		return
	}
	var why string
	switch {
	case res.Aborted != "": // ended partial: budget exhausted or stopped by the loop guard, no real answer
		why = "The run ended before it had a real answer (partial): " + res.Aborted
	case res.NeedsInput == "" && skillDisowned(res.Text):
		why = "The task finished, but the answer says the injected skill did not work."
	default:
		return
	}
	var skill string
	_ = e.DB.QueryRow(ctx, `SELECT skill FROM skill_uses WHERE task_id=$1 AND how='injected' ORDER BY id DESC LIMIT 1`, t.ID).Scan(&skill)
	if skill == "" {
		return
	}
	var st skillReviseState
	_, _ = e.Settings.Get(ctx, skillReviseKey, &st)
	if st.Last == nil {
		st.Last = map[string]time.Time{}
	}
	if last := st.Last[skill]; !last.IsZero() && time.Since(last) < 24*time.Hour {
		return
	}
	today := 0
	for n, at := range st.Last {
		if time.Since(at) > 30*24*time.Hour {
			delete(st.Last, n) // the log stays bounded
			continue
		}
		if time.Since(at) < 24*time.Hour {
			today++
		}
	}
	if today >= skillRevisePerDay {
		return
	}
	report := fmt.Sprintf("Task #%d %q asked: %s\n\nWhat went wrong: %s\n\nHow the run ended (the agent's own words): %s\n",
		t.ID, textutil.Brief(t.Title, 80), textutil.Cut(t.Input, 1500), why, textutil.Cut(res.Text, 2000))
	if _, changed, err := rev.Revise(ctx, skill, AtlasName, t.ID, report); err != nil {
		return // a failed revision is not retried in a hurry; the next bad run asks again
	} else {
		st.Last[skill] = time.Now() // recorded either way: a faultless skill is not asked about again today
		_ = e.Settings.Set(ctx, skillReviseKey, st)
		if changed {
			e.NotifyHousekeeping(ctx, "info", "Skill revised", Notice{Agent: AtlasName, Level: "info",
				Text: fmt.Sprintf("Skill %q was revised after task #%d went badly; the next task like it gets the fixed procedure.", skill, t.ID)}, false)
		}
	}
}

// skillDisowned is whether a finished run's answer says the injected skill did not work — the note a
// skill is injected with (skillNote) asks the model to say so in its answer, and this is where that
// surfaces. Both orders are heard: "the skill did not work" and "the skill was outdated".
var skillDisownedRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bskill\b[^\n.]{0,80}\b(?:did ?not|didn'?t|does ?not|doesn'?t|was ?not|wasn'?t|is ?not|isn'?t|never)\b[^\n.]{0,40}\b(?:work|help|apply|fit|match)\b`),
	regexp.MustCompile(`(?i)\b(?:saved |injected )?skill\b[^\n.]{0,40}\b(?:was|is|seems|turned out|proved)\b[^\n.]{0,20}\b(?:wrong|outdated|out-of-date|out of date|incomplete|missing|misleading|stale|incorrect)\b`),
}

func skillDisowned(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, re := range skillDisownedRes {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
