package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"atlas/internal/agent"
	"atlas/internal/memory"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
	"atlas/internal/tools/builtin"
)

// a minimal PNG header: SaveArtifact does not validate content, the mime is what matters
var pngFixture = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}

// Bug: every section of Today was a nil Go slice when nothing had happened yet (no tasks, no scheduler
// configured, no plugins) — a nil slice marshals to JSON null, and the page reads d.<section>.length
// unconditionally once loaded, so a brand-new, empty PRISM crashed the Today page instead of showing empty
// sections. Caught by actually loading the page against a fresh scratch instance, not by this test alone —
// added here so it stays caught.
func TestGetTodayNeverReturnsNullSections(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	a := &App{
		DB:       d,
		Settings: st,
		LLM:      r,
		Memory:   mem,
		Sessions: agent.NewSessionStore(d.Pool),
		Tasks:    tasks.NewStore(d.Pool),
	}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: a.Tasks, Memory: mem, Settings: st})
	// a.Ext is left at its zero value: no scheduler, no plugins configured — exactly the state that broke.

	today := a.GetToday(context.Background())
	if today.NeedsAttention == nil || today.WorkingOn == nil || today.Produced == nil || today.Commitments == nil || today.Projects == nil {
		t.Fatalf("a section is a nil slice, not an empty one: %+v", today)
	}
	b, err := json.Marshal(today)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"needs_attention":null`, `"working_on":null`, `"produced":null`, `"commitments":null`, `"projects":null`} {
		if bytes.Contains(b, []byte(key)) {
			t.Fatalf("a section serialized as JSON null, which crashes the page's unconditional .length read: %s", b)
		}
	}
}

// The Produced section carries the last day of saved artifacts too: a report or a fetched
// picture shows up as a clickable row. Ref "artifact:<id>" routes to the full-screen viewer,
// and image items flag a thumbnail. Artifacts older than a day stay off the page.
func TestGetTodayIncludesRecentArtifacts(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	a := &App{
		DB:       d,
		Settings: st,
		LLM:      r,
		Memory:   mem,
		Sessions: agent.NewSessionStore(d.Pool),
		Tasks:    tasks.NewStore(d.Pool),
	}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: a.Tasks, Memory: mem, Settings: st})
	ctx := context.Background()
	bd := builtin.Deps{DB: d.Pool, Settings: st, DataDir: t.TempDir()}
	doc, err := builtin.SaveArtifact(ctx, bd, "report.md", "text/markdown", []byte("# Report\n\nA picture: [image:9]"), "Scout")
	if err != nil {
		t.Fatal(err)
	}
	pic, err := builtin.SaveArtifact(ctx, bd, "cat.png", "image/png", pngFixture, "Scout")
	if err != nil {
		t.Fatal(err)
	}
	old, err := builtin.SaveArtifact(ctx, bd, "stale.txt", "text/plain", []byte("yesterday"), "Scout")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE artifacts SET created_at = now() - interval '30 hours' WHERE id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	byRef := map[string]TodayItem{}
	for _, it := range a.GetToday(ctx).Produced {
		byRef[it.Ref] = it
	}
	docIt, ok := byRef[fmt.Sprintf("artifact:%d", doc.ID)]
	if !ok || docIt.Title != "report.md" || docIt.Image || docIt.Origin != "auto" {
		t.Fatalf("report row missing or wrong: %+v", docIt)
	}
	picIt, ok := byRef[fmt.Sprintf("artifact:%d", pic.ID)]
	if !ok || !picIt.Image || picIt.Title != "cat.png" {
		t.Fatalf("picture row missing or not flagged as image: %+v", picIt)
	}
	if _, ok := byRef[fmt.Sprintf("artifact:%d", old.ID)]; ok {
		t.Fatal("an artifact older than a day must not appear in Produced")
	}
}
