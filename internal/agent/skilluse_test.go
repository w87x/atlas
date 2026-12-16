package agent

import (
	"context"
	"strings"
	"testing"
)

// fakeSkills is the smallest SkillSource a test needs: it hands back fixed matches. The real store
// (internal/skills) cannot be imported from this package's tests — it imports agent for
// SkillMatch — and skillNote only needs the interface anyway.
type fakeSkills struct {
	ms   []SkillMatch
	used []string
}

func (f *fakeSkills) Summaries(_ context.Context, _ []string) []SkillSummary { return nil }
func (f *fakeSkills) Match(_ context.Context, _ string, _ int, _ func(string) bool) []SkillMatch {
	return f.ms
}
func (f *fakeSkills) NoteUse(_ context.Context, skill, _ string, _ int64, _ string) {
	f.used = append(f.used, skill)
}
func (f *fakeSkills) Tidy(_ context.Context) (string, error) { return "", nil }

// A skill body longer than the prompt budget is injected shortened — and the model must be told
// that it was cut and how to read the whole thing. A bare ellipsis taught it nothing: it followed a
// procedure that stopped mid-step and never learned the rest existed.
func TestSkillNoteNamesTheCut(t *testing.T) {
	h := newHarness(t)
	fs := &fakeSkills{ms: []SkillMatch{{
		Name: "torrent-hunt", Description: "how to hunt a torrent",
		Body: "Do the hunt.\n" + strings.Repeat("step that goes on and on\n", 200), // well past skillBodyMax
	}}}
	h.e.Skills = fs
	note, ok := h.e.skillNote(context.Background(), "please hunt that torrent for me", 0)
	if !ok {
		t.Fatal("the saved skill must match the task")
	}
	if !strings.Contains(note, "shortened") || !strings.Contains(note, `skill_load with name "torrent-hunt"`) {
		t.Fatalf("a cut body must say it was shortened and point at skill_load; got:\n%s", note)
	}
	if !strings.Contains(note, "\u2026") {
		t.Fatalf("the injected body must still show the cut; got:\n%s", note)
	}

	// a body that fits whole carries no such note
	fs = &fakeSkills{ms: []SkillMatch{{Name: "note-keeping", Description: "how to keep notes", Body: "One short step."}}}
	h.e.Skills = fs
	note, ok = h.e.skillNote(context.Background(), "keep my notes tidy please", 0)
	if !ok {
		t.Fatal("the short skill must match too")
	}
	if strings.Contains(note, "shortened") {
		t.Fatalf("a body that fits whole must not claim it was cut; got:\n%s", note)
	}
	if !strings.Contains(note, "One short step.") {
		t.Fatalf("the whole body must be injected; got:\n%s", note)
	}
}
