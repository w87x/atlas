package skills

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/testutil"
)

// Revise must rewrite the skill in place — the same row, the same name — with what the bad run hit,
// and note the revision in skill_uses. A reply that renames the skill costs one repair pass
// (adapt.go's discipline: a revision replaces the skill, it must not fork it).
func TestReviseRewritesSkillInPlace(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, _ := testutil.Setup(t, d, fake)
	s := NewStore(d.Pool, t.TempDir())
	s.LLM = r
	ctx := context.Background()
	id, err := s.Save(ctx, Skill{Name: "jackett-search", Description: "search Jackett for a show",
		Body: "---\nname: jackett-search\ndescription: search Jackett for a show\n---\n1. query Jackett", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		calls++
		if call == 0 { // renames the skill → one repair pass
			return testutil.Reply{Content: "---\nname: jackett-query\ndescription: x\n---\n1. query Jackett"}
		}
		return testutil.Reply{Content: "---\nname: jackett-search\ndescription: search Jackett for a show, with a fallback\n---\n1. query Jackett\n2. when nothing comes back, retry once with the original title"}
	}
	body, changed, err := s.Revise(ctx, "jackett-search", "Daedalus", 7, "task #7 ended partial: the loop guard stopped it after repeated searches")
	if err != nil || !changed {
		t.Fatalf("revise: changed=%v err=%v", changed, err)
	}
	if calls != 2 {
		t.Fatalf("expected the rename to cost one repair pass, calls=%d", calls)
	}
	if !strings.Contains(body, "retry once with the original title") {
		t.Fatalf("the new body should come back: %q", body)
	}
	k, err := s.Get(ctx, "jackett-search")
	if err != nil {
		t.Fatal(err)
	}
	if k.ID != id { // the same row: a revision must not fork the skill
		t.Fatalf("the revision created a new row %d (was %d)", k.ID, id)
	}
	if !strings.Contains(k.Body, "retry once with the original title") || !strings.Contains(k.Description, "fallback") {
		t.Fatalf("revised skill: %q / %q", k.Description, k.Body)
	}
	var how string
	if err := d.Pool.QueryRow(ctx, `SELECT how FROM skill_uses WHERE skill='jackett-search' AND task_id=7`).Scan(&how); err != nil || how != "revised" {
		t.Fatalf("the revision must be recorded in skill_uses, got %q err=%v", how, err)
	}
}

// A revision that keeps the skill as it was — the failure was not the skill's fault — is neither saved
// again nor recorded as a use.
func TestReviseLeavesAnUnchangedSkillAlone(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, _ := testutil.Setup(t, d, fake)
	s := NewStore(d.Pool, t.TempDir())
	s.LLM = r
	ctx := context.Background()
	orig := "---\nname: price-check\ndescription: compare prices\n---\n1. fetch both\n2. compare"
	if _, err := s.Save(ctx, Skill{Name: "price-check", Description: "compare prices", Body: orig, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	fake.Handler = func(map[string]any, int) testutil.Reply { return testutil.Reply{Content: orig} }
	body, changed, err := s.Revise(ctx, "price-check", "Daedalus", 3, "task #3 was stopped from outside")
	if err != nil || changed || body != orig {
		t.Fatalf("an unchanged revision must be reported as such: changed=%v err=%v", changed, err)
	}
	var n int
	_ = d.Pool.QueryRow(ctx, `SELECT count(*) FROM skill_uses WHERE skill='price-check'`).Scan(&n)
	if n != 0 {
		t.Fatal("an unchanged revision must not be recorded as a use")
	}
}

// A reply that is not a SKILL.md, and a rename that survives its repair pass, are refused — never saved.
func TestReviseRefusesBadReplies(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, _ := testutil.Setup(t, d, fake)
	s := NewStore(d.Pool, t.TempDir())
	s.LLM = r
	ctx := context.Background()
	body := "---\nname: rail-booking\ndescription: book rail tickets\n---\n1. pick a train"
	if _, err := s.Save(ctx, Skill{Name: "rail-booking", Description: "book rail tickets", Body: body, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := s.Revise(ctx, "rail-booking", "Daedalus", 9, "task #9 failed"); err == nil || changed {
		t.Fatalf("a reply without frontmatter must be refused, got changed=%v err=%v", changed, err)
	}
	fake.Handler = func(map[string]any, int) testutil.Reply {
		return testutil.Reply{Content: "---\nname: train-booking\ndescription: x\n---\n1. pick a train"}
	}
	if _, changed, err := s.Revise(ctx, "rail-booking", "Daedalus", 9, "task #9 failed"); err == nil || changed {
		t.Fatalf("a rename that survives its repair pass must be refused, got changed=%v err=%v", changed, err)
	}
	k, err := s.Get(ctx, "rail-booking")
	if err != nil {
		t.Fatal(err)
	}
	if k.Body != body {
		t.Fatalf("the skill must be untouched: %q", k.Body)
	}
}
