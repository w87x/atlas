package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/tasks"
)

// fakeSkillStore is a SkillSource whose Revise is scripted: it records what the engine asked it to
// rewrite — the skill, the task and the report — and answers with a fixed new body.
type fakeSkillStore struct {
	reports map[int64]string // task → the report the engine composed
	changed bool
}

func (f *fakeSkillStore) Summaries(ctx context.Context, names []string) []SkillSummary { return nil }
func (f *fakeSkillStore) Match(ctx context.Context, query string, limit int, allow func(string) bool) []SkillMatch {
	return nil
}
func (f *fakeSkillStore) NoteUse(ctx context.Context, skill, agent string, taskID int64, how string) {
}
func (f *fakeSkillStore) Tidy(ctx context.Context) (string, error) { return "", nil }

func (f *fakeSkillStore) Revise(ctx context.Context, skill, agentName string, taskID int64, report string) (string, bool, error) {
	if f.reports == nil {
		f.reports = map[int64]string{}
	}
	f.reports[taskID] = "skill: " + skill + "\n" + report
	f.changed = true
	return "revised body of " + skill, true, nil
}

func TestMaybeReviseSkill(t *testing.T) {
	h := newHarness(t)
	fs := &fakeSkillStore{}
	h.e.Skills = fs
	ctx := context.Background()
	task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName,
		Title: "Download a film", Input: "Find the film on RuTracker and queue it on the Download Station"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.DB.Exec(ctx, `INSERT INTO skill_uses(skill,agent,task_id,how) VALUES('rutracker-download',$1,$2,'injected')`, AtlasName, task.ID); err != nil {
		t.Fatal(err)
	}

	// a run that finished fine, with no word about the skill, revises nothing
	h.e.maybeReviseSkill(ctx, task, &RunResult{Text: "Queued on the NAS."}, true)
	if len(fs.reports) != 0 {
		t.Fatal("a good run must not revise the skill")
	}
	// and neither does a task that never had one injected
	h.e.maybeReviseSkill(ctx, task, &RunResult{Aborted: "iteration budget exhausted"}, false)
	if len(fs.reports) != 0 {
		t.Fatal("a run without an injected skill has nothing to revise")
	}

	// a partial run does: the engine hands the store the skill, the task and what went wrong
	h.e.maybeReviseSkill(ctx, task, &RunResult{Aborted: "stopped by the loop guard", Text: "[partial] kept searching"}, true)
	r := fs.reports[task.ID]
	if r == "" || !strings.Contains(r, "rutracker-download") || !strings.Contains(r, "loop guard") || !strings.Contains(r, "Find the film on RuTracker") {
		t.Fatalf("the report should carry the skill, the failure and the task: %q", r)
	}

	// an answer that says the skill did not work also triggers one — but not the same skill twice a day
	h.e.maybeReviseSkill(ctx, task, &RunResult{Text: "The saved skill did not work: the tracker needs a token now."}, true)
	if len(fs.reports) != 1 {
		t.Fatalf("the per-skill daily cap must hold, got %d revisions", len(fs.reports))
	}
}

// The overall daily cap holds even across different skills and tasks.
func TestMaybeReviseSkillDailyCap(t *testing.T) {
	h := newHarness(t)
	fs := &fakeSkillStore{}
	h.e.Skills = fs
	ctx := context.Background()
	for i := 0; i < skillRevisePerDay+1; i++ {
		task, err := h.e.Tasks.Create(ctx, tasks.Task{FromKind: "user", FromName: "user", ToAgent: AtlasName,
			Title: fmt.Sprintf("Job %d", i), Input: fmt.Sprintf("do job number %d", i)}, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.e.DB.Exec(ctx, `INSERT INTO skill_uses(skill,agent,task_id,how) VALUES($1,$2,$3,'injected')`,
			fmt.Sprintf("job-skill-%d", i), AtlasName, task.ID); err != nil {
			t.Fatal(err)
		}
		h.e.maybeReviseSkill(ctx, task, &RunResult{Aborted: "iteration budget exhausted"}, true)
	}
	if len(fs.reports) != skillRevisePerDay {
		t.Fatalf("at most %d revisions a day, got %d", skillRevisePerDay, len(fs.reports))
	}
}

// skillDisowned is where the injected note's "say so in your answer if it did not work" surfaces.
func TestSkillDisowned(t *testing.T) {
	for _, s := range []string{
		"The saved skill did not work: the API moved to v2.",
		"Done, but the skill didn't help — I searched by hand instead.",
		"the injected skill was outdated",
		"The skill did not apply here, so I improvised.",
	} {
		if !skillDisowned(s) {
			t.Fatalf("a disowned skill should be heard: %q", s)
		}
	}
	for _, s := range []string{
		"Queued the torrent on the NAS.",
		"The skill worked well.",
		"Search did not find the film, so I asked which quality to take.",
	} {
		if skillDisowned(s) {
			t.Fatalf("must not fire on: %q", s)
		}
	}
}
