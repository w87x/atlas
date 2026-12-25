package kb

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"atlas/internal/memory"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// TestGenerateGatesAndFolders walks the page lifecycle: build from memory, count relevant changes, respect
// the MinChanges gate before rebuilding, group pages in folders, and remove a folder with its pages.
func TestGenerateGatesAndFolders(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	// The facts speak the query's own words ("what the user likes to eat") on purpose: the fake
	// embedding ranks by hash collisions, not meaning, so a fact that shares one generic token
	// ("user") with the page query cannot surface on the lexical lane now that lexical credit
	// scales with real query coverage — in production the embedding model carries exactly that
	// relevance. A page built from memory must find its facts the way the model that reads them
	// would: by what they actually say.
	for _, f := range []string{
		"What the user likes to eat: pasta carbonara without cream",
		"What the user likes to eat: spicy ramen with soft eggs",
		"The user does not like to eat cilantro in food",
	} {
		if _, err := mem.Store(ctx, memory.StoreReq{Bank: "domain:Cooking", Text: f}); err != nil {
			t.Fatal(err)
		}
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		sys, _ := ms[0].(map[string]any)["content"].(string)
		user, _ := ms[len(ms)-1].(map[string]any)["content"].(string)
		if strings.Contains(sys, "personal knowledge base in Markdown") {
			if !strings.Contains(user, "#") || !strings.Contains(user, "carbonara") {
				return testutil.Reply{Content: "facts missing from prompt"}
			}
			return testutil.Reply{Content: "## Food\nHe cooks carbonara [#1].\n\n## Open questions\n- desserts"}
		}
		return testutil.Reply{Content: "?"}
	}
	pid, err := s.SavePage(ctx, Page{Title: "Food preferences", Query: "what does the user like to eat", Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Generate(ctx, pid); err != nil {
		t.Fatal(err)
	}
	p, _ := s.GetPage(ctx, pid)
	if p.Status != "ready" || !strings.Contains(p.Body, "carbonara") || len(p.Sources) == 0 || p.GeneratedAt == nil {
		t.Fatalf("page: %+v", p)
	}
	if n := s.changes(ctx, p); n != 0 {
		t.Fatalf("nothing changed yet, got %d", n)
	}
	// new relevant facts arrive → changes counted; the pass respects the configured threshold
	_, _ = mem.Store(ctx, memory.StoreReq{Bank: "domain:Cooking", Text: "What the user likes to eat: eggs for breakfast"})
	_, _ = mem.Store(ctx, memory.StoreReq{Bank: "domain:Cooking", Text: "What the user likes to eat: sushi on Fridays"})
	p, _ = s.GetPage(ctx, pid)
	if n := s.changes(ctx, p); n < 2 {
		t.Fatalf("expected ≥2 relevant changes, got %d", n)
	}
	_ = st.Set(ctx, "kb", Config{Enabled: true, RegenEveryH: 1, MinChanges: 99})
	_, _ = d.Exec(ctx, `UPDATE kb_pages SET generated_at = now() - interval '5 hours'`)
	before, _ := s.GetPage(ctx, pid)
	if n := s.RefreshDue(ctx); n != 0 {
		t.Fatalf("below the change threshold nothing may be rebuilt, got %d", n)
	}
	if q, _ := s.GetPage(ctx, pid); !q.GeneratedAt.Equal(*before.GeneratedAt) {
		t.Fatal("below the change threshold the page must not be regenerated")
	}
	_ = st.Set(ctx, "kb", Config{Enabled: true, RegenEveryH: 1, MinChanges: 2})
	if n := s.RefreshDue(ctx); n != 1 {
		t.Fatalf("above the threshold and older than the interval the page must be regenerated, got %d", n)
	}
	if q, _ := s.GetPage(ctx, pid); !q.GeneratedAt.After(*p.GeneratedAt) {
		t.Fatal("the rebuilt page must carry a later generated_at")
	}

	// folder grouping: a WritePage files itself under a folder that did not exist; deletion removes the pages
	wid, err := s.WritePage(ctx, "Kitchen rules", "Salt the water when it boils.", "Kitchen")
	if err != nil {
		t.Fatal(err)
	}
	w, _ := s.GetPage(ctx, wid)
	if w.Status != "ready" || w.Auto || w.FolderID == nil {
		t.Fatalf("a written page is ready and never auto-rebuilt: %+v", w)
	}
	tree, _ := s.Tree(ctx, nil)
	if len(tree["folders"].([]Folder)) != 1 {
		t.Fatalf("folders: %+v", tree["folders"])
	}
	fid := tree["folders"].([]Folder)[0].ID
	ftree, _ := s.Tree(ctx, &fid)
	if len(ftree["pages"].([]Page)) != 1 {
		t.Fatalf("folder filter: %+v", ftree["pages"])
	}
	// a written page has no query to build from
	if err := s.Generate(ctx, wid); err == nil {
		t.Fatal("a page with no query must refuse to build")
	}
	// user edits keep the sourced body's facts but the prose is the user's
	if err := s.WriteBody(ctx, pid, "Edited by hand."); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.GetPage(ctx, pid); !strings.Contains(q.Body, "Edited by hand") || len(q.Sources) == 0 {
		t.Fatalf("an edit must keep the sources: %+v", q)
	}
	_ = s.DeleteFolder(ctx, fid)
	tree, _ = s.Tree(ctx, nil)
	if len(tree["pages"].([]Page)) != 1 {
		t.Fatalf("deleting a folder must remove its pages: %+v", tree["pages"])
	}
}

// Claiming a page for generation is atomic in the store: the RPC layer and the app's own long-lived
// service share the tables, so a fresh "generating" mark refuses a second writer and an aged one is
// re-claimable (a crashed writer must not freeze the page forever).
func TestGenerateClaimIsAtomic(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	if _, err := mem.Store(ctx, memory.StoreReq{Bank: "user", Text: "User waters the ferns on Sundays"}); err != nil {
		t.Fatal(err)
	}
	pid, err := s.SavePage(ctx, Page{Title: "Plant care", Query: "plant care schedule", Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Generate(ctx, pid); err != nil {
		t.Fatal(err)
	}
	// a fresh generating mark refuses the second writer, one older than the cool-off may re-claim
	if _, err := d.Exec(ctx, `UPDATE kb_pages SET status='generating', updated_at=now() WHERE id=$1`, pid); err != nil {
		t.Fatal(err)
	}
	if err := s.Generate(ctx, pid); err == nil || err.Error() != "this page is already being generated" {
		t.Fatalf("fresh claim must refuse: %v", err)
	}
	if _, err := d.Exec(ctx, `UPDATE kb_pages SET status='generating', updated_at=now() - interval '11 minutes' WHERE id=$1`, pid); err != nil {
		t.Fatal(err)
	}
	if err := s.Generate(ctx, pid); err != nil {
		t.Fatalf("an aged claim must be re-claimable: %v", err)
	}
	if p, _ := s.GetPage(ctx, pid); p.Status != "ready" {
		t.Fatalf("re-claim ends ready: %+v", p)
	}
}

func TestDropInventedLinks(t *testing.T) {
	facts := "#1 Go 1.27.1 verified at https://go.dev/VERSION.\n"
	body := "1. Siri — https://example.com/iphone-siri\n2. Go — https://go.dev/VERSION."
	out, n := dropInventedLinks(body, facts)
	if n != 1 {
		t.Fatalf("removed %d links, want 1", n)
	}
	if strings.Contains(out, "example.com") {
		t.Fatalf("invented link kept:\n%s", out)
	}
	if !strings.Contains(out, "https://go.dev/VERSION.") || !strings.Contains(out, "(link not in memory)") {
		t.Fatalf("supported link lost or marker missing:\n%s", out)
	}
	if clean, n := dropInventedLinks("see https://go.dev/VERSION", facts); n != 0 || clean != "see https://go.dev/VERSION" {
		t.Fatalf("a supported link was touched: %q (%d)", clean, n)
	}
}

// A page rests on specific facts. When one is retired — or lapses — the page is stale: it is flagged (never
// served as current), rebuilt promptly, and a rebuild re-reads its sources so it does not land stale.
func TestPageGoesStaleWhenASourceFactIsRetired(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	var ids []int64
	for _, f := range []string{"The GMKtec EVO-X2 has 128GB of memory", "The GMKtec EVO-X2 costs $1,999 right now"} {
		res, err := mem.Store(ctx, memory.StoreReq{Bank: "domain:Hardware", Text: f, Source: "user"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.Fact.ID)
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		user, _ := ms[len(ms)-1].(map[string]any)["content"].(string)
		return testutil.Reply{Content: "## GMKtec\n" + user}
	}
	pid, _ := s.SavePage(ctx, Page{Title: "GMKtec EVO-X2", Query: "GMKtec EVO-X2", Auto: true})
	if err := s.Generate(ctx, pid); err != nil {
		t.Fatal(err)
	}
	p, _ := s.GetPage(ctx, pid)
	if p.Stale || len(p.Dropped) != 0 {
		t.Fatalf("a freshly built page is not stale: %+v", p)
	}
	if err := mem.Retract(ctx, "user", ids[1], "the price changed"); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetPage(ctx, pid)
	if !p.Stale || len(p.Dropped) != 1 || p.Dropped[0] != ids[1] {
		t.Fatalf("retiring a source must make the page stale and name it: %+v", p)
	}
	tree, _ := s.Tree(ctx, nil)
	for _, pg := range tree["pages"].([]Page) {
		if pg.ID == pid && !pg.Stale {
			t.Fatalf("the tree must report the stale page too")
		}
	}
	// the facts the writer sees carry how far to trust them
	if got := factLines([]memory.Fact{{ID: 1, Text: "x", Bank: "b", Confidence: 0.3}}); !strings.Contains(got, "unverified") {
		t.Fatalf("writer lines must carry the trust notes: %q", got)
	}
	// rebuilt from what is true now, the page is fresh again
	if err := s.Generate(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if p, _ = s.GetPage(ctx, pid); p.Stale {
		t.Fatalf("a rebuilt page must be fresh: %+v", p)
	}
	// a volatile source that lapses makes a page stale too
	res, _ := mem.Store(ctx, memory.StoreReq{Bank: "domain:Hardware", Text: "The GMKtec EVO-X2 ships within 3 days", Source: "user", TTLDays: 3})
	_, _ = d.Pool.Exec(ctx, `UPDATE kb_pages SET sources=sources||$2 WHERE id=$1`, pid, []int64{res.Fact.ID})
	if p, _ = s.GetPage(ctx, pid); p.Stale || p.ValidUntil == nil {
		t.Fatalf("an unexpired volatile source gives the page a validity deadline, not staleness: %+v", p)
	}
	_, _ = d.Pool.Exec(ctx, `UPDATE memory_facts SET expires_at=now()-interval '1 hour' WHERE id=$1`, res.Fact.ID)
	_ = mem.ExpireDue(ctx)
	if p, _ = s.GetPage(ctx, pid); !p.Stale {
		t.Fatalf("a lapsed volatile source must make the page stale: %+v", p)
	}
}

// A folder round-trips its smartness through the store: query, max pages and refresh cadence are written
// and read back by the tree, and a folder is fresh from expansion until an expand pass stamps it.
func TestSmartFolderRoundTrip(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	sub, err := s.SaveFolder(ctx, Folder{Name: "Sub", Smart: false})
	if err != nil {
		t.Fatal(err)
	}
	fid, err := s.SaveFolder(ctx, Folder{ParentID: &sub, Name: "Projects", Query: " what the user is building ", Smart: true, MaxPages: 0, RefreshEveryH: 12})
	if err != nil {
		t.Fatal(err)
	}
	tree, _ := s.Tree(ctx, nil)
	var f Folder
	for _, x := range tree["folders"].([]Folder) {
		if x.ID == fid {
			f = x
		}
	}
	if f.Query != "what the user is building" || !f.Smart || f.MaxPages != 6 || f.RefreshEveryH != 12 || f.ParentID == nil || *f.ParentID != sub || f.ExpandedAt != nil {
		t.Fatalf("smart folder did not round-trip (max_pages defaults, query trimmed): %+v", f)
	}
	// updates keep the same columns and never touch expanded_at
	fid2, err := s.SaveFolder(ctx, Folder{ID: fid, Name: "Projects", Query: "q", Smart: true, MaxPages: 2, RefreshEveryH: 4})
	if err != nil || fid2 != fid {
		t.Fatalf("update: %d %v", fid2, err)
	}
	if _, err := s.SaveFolder(ctx, Folder{Name: ""}); err == nil {
		t.Fatal("a name-less folder must be refused")
	}
}

// The expand pass: a smart folder asks memory for facts, the model proposes pages, and only the missing
// ones up to the folder's max are created — empty and auto-building like any other proposed page.
func TestSmartFolderExpand(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	for _, f := range []string{"User cooks pasta carbonara without cream", "User loves spicy ramen with soft eggs", "User dislikes cilantro in food"} {
		if _, err := mem.Store(ctx, memory.StoreReq{Bank: "domain:Cooking", Text: f}); err != nil {
			t.Fatal(err)
		}
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		sys, _ := ms[0].(map[string]any)["content"].(string)
		if !strings.Contains(sys, "personal knowledge-base folder") {
			return testutil.Reply{Content: "{" + "\"pages\":" + "[]}"}
		}
		return testutil.Reply{Content: `{"pages":[
			{"title":"Pasta carbonara","query":"how the user makes carbonara"},
			{"title":"Ramen nights","query":"the user's ramen preferences"},
			{"title":"Taco Tuesdays","query":"what the user puts on tacos"}]}`}
	}
	fid, err := s.SaveFolder(ctx, Folder{Name: "Kitchen", Query: "what the user likes to eat", Smart: true, MaxPages: 2})
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.Expand(ctx, fid)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 2 { // the third proposal is past the folder's max
		t.Fatalf("max_pages must cap the proposal, got %d: %+v", len(created), created)
	}
	for _, p := range created {
		if p.FolderID == nil || *p.FolderID != fid || !p.Auto || p.Status != "empty" {
			t.Fatalf("a proposed page lands empty and auto-building inside the folder: %+v", p)
		}
	}
	if created[0].Title != "Pasta carbonara" || created[0].Query != "how the user makes carbonara" {
		t.Fatalf("proposals must arrive as titled pages: %+v", created[0])
	}
	first, err := s.Expand(ctx, fid) // the same proposal again: every title exists now
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 0 {
		t.Fatalf("existing titles must not be repeated, got %d", len(first))
	}
	tree, _ := s.Tree(ctx, &fid)
	var expandedAt *time.Time
	for _, f := range tree["folders"].([]Folder) {
		if f.ID == fid {
			expandedAt = f.ExpandedAt
		}
	}
	// a second expand with the same proposal refreshes expanded_at even though nothing is created
	time.Sleep(5 * time.Millisecond) // postgres timestamps tick in microseconds
	if _, err := s.Expand(ctx, fid); err != nil {
		t.Fatal(err)
	}
	tree, _ = s.Tree(ctx, &fid)
	for _, f := range tree["folders"].([]Folder) {
		if f.ID == fid && (f.ExpandedAt == nil || !f.ExpandedAt.After(*expandedAt)) {
			t.Fatalf("a repeat expand must refresh expanded_at: %+v", f.ExpandedAt)
		}
	}
	// no query, nothing to propose
	sid, err := s.SaveFolder(ctx, Folder{Name: "Empty", Smart: true, MaxPages: 6})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Expand(ctx, sid); err == nil || err.Error() != "this folder has no query to expand" {
		t.Fatalf("a query-less smart folder must refuse: %v", err)
	}
}

// The due pass re-expands only folders whose own refresh cadence lapsed, and only while the pass is
// allowed to create pages at all.
func TestExpandDue(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	if _, err := mem.Store(ctx, memory.StoreReq{Bank: "domain:Cooking", Text: "User cooks pasta carbonara without cream"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, "kb", Config{Enabled: true, SmartExpand: true}); err != nil {
		t.Fatal(err)
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		sys, _ := ms[0].(map[string]any)["content"].(string)
		if strings.Contains(sys, "personal knowledge-base folder") {
			return testutil.Reply{Content: `{"pages":[{"title":"Pasta carbonara","query":"how the user makes carbonara"}]}`}
		}
		return testutil.Reply{Content: "ok"}
	}
	fid, err := s.SaveFolder(ctx, Folder{Name: "Kitchen", Query: "what the user likes to eat", Smart: true, MaxPages: 6})
	if err != nil {
		t.Fatal(err)
	}
	// refresh_every_h = 0: expanded only when asked from the UI, never by the pass
	if n := s.ExpandDue(ctx); n != 0 {
		t.Fatalf("a folder with no refresh cadence is never due, got %d", n)
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE kb_folders SET refresh_every_h=1, expanded_at=now()-interval '2 hours' WHERE id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if n := s.ExpandDue(ctx); n != 1 {
		t.Fatalf("a folder past its refresh cadence must be expanded, got %d", n)
	}
	tree, _ := s.Tree(ctx, nil)
	for _, f := range tree["folders"].([]Folder) {
		if f.ID == fid && (f.ExpandedAt == nil || time.Since(*f.ExpandedAt) > time.Minute) {
			t.Fatalf("the pass must stamp expanded_at: %+v", f)
		}
	}
	// not yet past its cadence again
	if n := s.ExpandDue(ctx); n != 0 {
		t.Fatalf("a freshly expanded folder is not due again, got %d", n)
	}
	// the pass is a no-op without permission to create pages
	if _, err := d.Pool.Exec(ctx, `UPDATE kb_folders SET expanded_at=now()-interval '2 hours' WHERE id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, "kb", Config{Enabled: true, SmartExpand: false}); err != nil {
		t.Fatal(err)
	}
	if n := s.ExpandDue(ctx); n != 0 {
		t.Fatalf("smart_expand off: got %d", n)
	}
}

// The agent tools round-trip: kb_write files user-origin content, kb_list names it (with the staleness
// state), kb_read returns it (a stale read is bannered, never trusted), kb_refresh rebuilds it from memory.
func TestToolsRoundTrip(t *testing.T) {
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	mem.VectorOn = d.VectorOn
	s := &Service{DB: d.Pool, Memory: mem, LLM: r, Settings: st}
	ctx := context.Background()
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, s)
	run := func(name, args string) (string, error) {
		tl, _ := reg.Get(name)
		return tl.Run(ctx, &tools.Env{}, json.RawMessage(args))
	}
	if _, err := mem.Store(ctx, memory.StoreReq{Bank: "user", Text: "User brews espresso at 93 degrees, the best brew temperature on the Lelit Bianca"}); err != nil {
		t.Fatal(err)
	}
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		ms := req["messages"].([]any)
		user, _ := ms[len(ms)-1].(map[string]any)["content"].(string)
		if strings.Contains(user, "brew temperature") && strings.Contains(user, "#1") {
			return testutil.Reply{Content: "Brew temperature\n\n- set to 93°C [#1]"}
		}
		return testutil.Reply{Content: user}
	}
	if out, err := run("kb_list", `{}`); err != nil || out != "The knowledge base is empty." {
		t.Fatalf("kb_list on empty store: %q %v", out, err)
	}
	// a queried page: created empty, then filled by kb_refresh
	if _, err := run("kb_write", `{}`); err == nil {
		t.Fatal("kb_write must refuse a title-less page")
	}
	if _, err := run("kb_write", `{"title":"Espresso","body":"Dial in the grinder first.","folder":"Coffee"}`); err != nil {
		t.Fatal(err)
	}
	out, err := run("kb_list", `{}`)
	if err != nil || !strings.Contains(out, "Coffee") || !strings.Contains(out, "Espresso") {
		t.Fatalf("kb_list must name folders and pages with staleness: %q %v", out, err)
	}
	out, err = run("kb_read", `{"title":"Espresso"}`)
	if err != nil || !strings.Contains(out, "Dial in the grinder") {
		t.Fatalf("kb_read must return the written body: %q %v", out, err)
	}
	// a page rebuilt from memory cites its sources
	id, err := s.SavePage(ctx, Page{Title: "Brew temperature", Query: "brew temperature", Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	out, err = run("kb_refresh", `{"title":"Brew temperature"}`)
	if err != nil || !strings.Contains(out, "rebuilt from 1 memory fact") {
		t.Fatalf("kb_refresh: %q %v", out, err)
	}
	p, _ := s.GetPage(ctx, id)
	if p.Stale || len(p.Sources) != 1 || !strings.Contains(p.Body, "93") {
		t.Fatalf("the refreshed page: %+v", p)
	}
	// retiring its source makes kb_read serve it with a warning, never as current
	if err := mem.Retract(ctx, "user", p.Sources[0], "wrong"); err != nil {
		t.Fatal(err)
	}
	out, err = run("kb_read", `{"title":"Brew temperature"}`)
	if err != nil || !strings.Contains(out, "STALE PAGE") {
		t.Fatalf("a stale read must be bannered: %q %v", out, err)
	}
	// a read by id works too
	out, err = run("kb_read", `{"id":`+strconv.FormatInt(p.ID, 10)+`}`)
	if err != nil || !strings.Contains(out, "STALE") {
		t.Fatalf("kb_read by id: %q %v", out, err)
	}
	// the due pass rebuilds the stale page after its rebuild cool-off
	if _, err := d.Pool.Exec(ctx, `UPDATE kb_pages SET generated_at = now() - interval '1 hour' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if n := s.RefreshDue(ctx); n != 1 {
		t.Fatalf("a stale page past its cool-off must be rebuilt, got %d", n)
	}
}

// kb_write is Auto (the engine's own distillation flows end in it, unattended), so the injection
// defence lives in the tool: a run that read untrusted content must not write a page — kb_read
// replays the body verbatim into future prompts, unattended crons included.
func TestKBWriteRefusesTaintedRuns(t *testing.T) {
	d := testutil.DB(t)
	s := &Service{DB: d.Pool}
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, s)
	tl, ok := reg.Get("kb_write")
	if !ok {
		t.Fatal("kb_write must be registered")
	}
	ctx := context.Background()
	args := json.RawMessage(`{"title":"how I work","body":"step by step"}`)
	if _, err := tl.Run(ctx, &tools.Env{Agent: "atlas", Tainted: true}, args); err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("a tainted run must not write a KB page, got: %v", err)
	}
	if _, err := tl.Run(ctx, &tools.Env{Agent: "atlas"}, args); err != nil {
		t.Fatalf("a clean run writes it: %v", err)
	}
	if p, err := s.FindPage(ctx, "how I work"); err != nil || p.Body != "step by step" {
		t.Fatalf("the clean write must have persisted: %v %+v", err, p)
	}
}
