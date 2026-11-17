package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"assistant/internal/testutil"
	"assistant/internal/tools"
)

// A paraphrase is retired in favour of the better-worded fact, facts that only share a template stay apart, a dry run changes nothing, the
// judged pairs are not asked again, and the merge can be undone.
func TestSweepMergesParaphrasesNotLookAlikes(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	a := store(t, s, StoreReq{Bank: "user", Text: "User prefers BDRip releases over WEB-DL for movies"})
	b := store(t, s, StoreReq{Bank: "user", Text: "User prefers BDRip releases over WEB-DL for movies, always"})
	c := store(t, s, StoreReq{Bank: "user", Text: "Power outage in Ivanovka village on Monday morning"})
	d := store(t, s, StoreReq{Bank: "user", Text: "Power outage in Petrovka village on Monday morning"})
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			cc, _ := m.(map[string]any)["content"].(string)
			if !strings.Contains(cc, "PAIR 1") {
				continue
			}
			var out []string
			for _, blk := range strings.Split(cc, "PAIR ")[1:] {
				n := blk[:strings.Index(blk, " ")]
				if strings.Contains(blk, "BDRip") {
					out = append(out, fmt.Sprintf(`{"n":%s,"verdict":"same","keep":%d,"note":"paraphrase"}`, n, a.ID))
				} else {
					out = append(out, fmt.Sprintf(`{"n":%s,"verdict":"distinct"}`, n))
				}
			}
			return testutil.Reply{Content: `{"pairs":[` + strings.Join(out, ",") + `]}`}
		}
		return testutil.Reply{Content: `{}`}
	}
	live := func(id int64) bool {
		var v bool
		_ = s.db.QueryRow(ctx, `SELECT valid_to IS NULL FROM memory_facts WHERE id=$1`, id).Scan(&v)
		return v
	}
	dry, err := s.Sweep(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Skipped != "" || len(dry.Items) != 1 || !live(b.ID) {
		t.Fatalf("a dry run reports the merge and changes nothing: %+v", dry)
	}
	r, err := s.Sweep(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Merged != 1 || live(b.ID) || !live(a.ID) || !live(c.ID) || !live(d.ID) {
		t.Fatalf("result %+v (a live %v, b live %v, c live %v, d live %v)", r, live(a.ID), live(b.ID), live(c.ID), live(d.ID))
	}
	if again, _ := s.Sweep(ctx, false); again.Skipped == "" {
		t.Fatalf("judged pairs must not be asked again: %+v", again)
	}
	ops, _ := s.Ops(ctx)
	if len(ops) == 0 || ops[0].Kind != "sweep" {
		t.Fatalf("the merge should be in the undo log: %+v", ops)
	}
	if _, err := s.Undo(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if !live(b.ID) {
		t.Fatal("undo should bring the fact back")
	}
	if again, _ := s.Sweep(ctx, false); again.Merged != 0 {
		t.Fatalf("an undone pair must not be merged again: %+v", again)
	}
}

func TestFadeExpiresSoonAndSpareThePinned(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	f := store(t, s, StoreReq{Bank: "user", Text: "User once glanced at a weather widget"})
	p := store(t, s, StoreReq{Bank: "user", Text: "User is allergic to penicillin"})
	_ = s.SetPinned(ctx, p.ID, true)
	if err := s.Fade(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	var soon bool
	var rank float64
	_ = s.db.QueryRow(ctx, `SELECT expires_at < now()+interval '8 days' AND expires_at > now()+interval '6 days', rank FROM memory_facts WHERE id=$1`, f.ID).Scan(&soon, &rank)
	if !soon || rank > 0.06 {
		t.Fatalf("fade should expire in a week and rank last: soon=%v rank=%v", soon, rank)
	}
	if s.Fade(ctx, p.ID) == nil {
		t.Fatal("a pinned fact must be refused")
	}
}

func TestHealConclusionsRepairsOrRetires(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "User keeps movies in per-title folders"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "User keeps series in per-season folders"})
	f3 := store(t, s, StoreReq{Bank: "user", Text: "User keeps music in per-album folders"})
	f4 := store(t, s, StoreReq{Bank: "user", Text: "User keeps photos in per-year folders"})
	bank, _ := s.BankBySpec(ctx, "user", "", false)
	mk := func(text string, ev ...int64) int64 {
		id, err := s.insertDerived(ctx, bank.ID, text, ev, 0.7, nil, "analysis", nil, maxConclusionConf)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	healthy := mk("User files everything by a natural unit", f1.ID, f2.ID, f3.ID) // one of three dies: dropped
	doomed := mk("User files things by title", f1.ID, f4.ID)                      // one of two dies: retired
	_ = s.MarkOutdated(ctx, f1.ID)
	r, err := s.HealConclusions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.Dropped != 1 || r.Retired != 1 {
		t.Fatalf("result %+v", r)
	}
	live := func(id int64) bool {
		var v bool
		_ = s.db.QueryRow(ctx, `SELECT valid_to IS NULL FROM memory_facts WHERE id=$1`, id).Scan(&v)
		return v
	}
	if !live(healthy) || live(doomed) {
		t.Fatalf("healthy live=%v doomed live=%v", live(healthy), live(doomed))
	}
	var stale bool
	_ = s.db.QueryRow(ctx, `SELECT `+staleConclusionExpr("f")+` FROM memory_facts f WHERE id=$1`, healthy).Scan(&stale)
	if stale {
		t.Fatal("the surviving conclusion should no longer be stale")
	}
}

// The charter is a core block with a longer limit and its own prompt section: it is not repeated in the core text.
func TestCharterLivesInCoreMemory(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	long := strings.Repeat("- never download without asking. ", 40) // > 800, < 1600
	if err := s.SetCoreBlock(ctx, "charter", long, "house rules", "user"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCoreBlock(ctx, "preferences", long, "", "user"); err == nil {
		t.Fatal("an ordinary block keeps its 800-character limit")
	}
	_ = s.SetCoreBlock(ctx, "preferences", "Answers in Russian", "", "user")
	if got := s.CharterText(ctx); !strings.Contains(got, "never download") {
		t.Fatalf("charter text: %q", got)
	}
	if core := s.CoreText(ctx); strings.Contains(core, "download") || !strings.Contains(core, "Russian") {
		t.Fatalf("core text must carry the other blocks only: %q", core)
	}
}

// memory_find called inside a task puts facts about another named thing behind the ones that fit the task's request, even though the model's
// search text never named the show.
func TestMemoryFindInATaskDemotesFactsAboutOtherNamedThings(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	store(t, s, StoreReq{Bank: "user", Text: "User Danil wants an alert when a repack torrent for Call of Duty: Modern Warfare 4 appears on Jackett RuTracker"})
	store(t, s, StoreReq{Bank: "user", Text: "User prefers torrents from Jackett RuTracker with high seeder counts for series"})
	var tid int64
	if err := s.db.QueryRow(ctx, `INSERT INTO tasks(from_kind,from_name,to_agent,title,input,status) VALUES('user','user','Atlas','x','get a torrent of Rick and Morty S01','running') RETURNING id`).Scan(&tid); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(s.db)
	RegisterTools(reg, s, func(context.Context, string) []string { return []string{"user"} })
	tool, _ := reg.Get("memory_find")
	out, err := tool.Run(ctx, &tools.Env{Agent: "Niko", TaskID: tid}, []byte(`{"query":"torrent Jackett RuTracker series"}`))
	if err != nil {
		t.Fatal(err)
	}
	if i, j := strings.Index(out, "seeder counts"), strings.Index(out, "Call of Duty"); i < 0 || j < 0 || i > j {
		t.Fatalf("the fitting fact should come first:\n%s", out)
	}
}

// A claim about the user's own network or disk cannot be checked on the public web.
func TestWebVerifiableSkipsClaimsAboutTheUsersOwnSetup(t *testing.T) {
	for text, want := range map[string]bool{
		"User runs a Jackett server at http://192.168.88.2:8080 for torrent indexing.": false,
		"The NAS shares live under /volume1/video/series":                              false,
		"Home Assistant runs on homeassistant.local":                                   false,
		"User has a Synology NAS with /video/series directory":                         false,
		"User has previously downloaded Scooby-Doo movies":                             false,
		"No deletion was made to their Autumn Sonata file":                             false,
		"Tailscale listens on 10.0.0.4":                                                false,
		"The iPhone 17 Pro was announced in September 2025":                            true,
		"Call of Duty: Modern Warfare 4 releases on 23 October 2026":                   true,
		"Jackett is a torrent indexer proxy":                                           true,
	} {
		if WebVerifiable(text) != want {
			t.Errorf("%q: verifiable=%v want %v", text, WebVerifiable(text), want)
		}
	}
}

// A model writes fact ids as numbers, strings, "#12" or "fact 12": all are ids, and none may turn an analysis answer into a failure.
func TestIDsAcceptsTheWaysAModelWritesThem(t *testing.T) {
	var v struct {
		Evidence IDs `json:"evidence"`
		One      IDs `json:"one"`
	}
	if err := json.Unmarshal([]byte(`{"evidence":[12,"34","#56","fact 78",null,{"x":1}],"one":"9"}`), &v); err != nil {
		t.Fatal(err)
	}
	want := []int64{12, 34, 56, 78}
	if len(v.Evidence) != 4 {
		t.Fatalf("evidence: %v", v.Evidence)
	}
	for i, w := range want {
		if v.Evidence[i] != w {
			t.Fatalf("evidence: %v", v.Evidence)
		}
	}
	if len(v.One) != 1 || v.One[0] != 9 {
		t.Fatalf("a single string is a list of one: %v", v.One)
	}
}

// A credential is never written into memory (it is replayed into prompts); the sentence about where it is kept is fine.
func TestMemoryRefusesCredentials(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	if _, err := s.Store(ctx, StoreReq{Bank: "user", Text: "The Tavily key is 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"}); err == nil || !strings.Contains(err.Error(), "credentials are never stored") {
		t.Fatalf("a key must be refused: %v", err)
	}
	if _, err := s.Store(ctx, StoreReq{Bank: "user", Text: "router password: hunter2hunter2"}); err == nil {
		t.Fatal("a password must be refused")
	}
	if err := s.SetCoreBlock(ctx, "preferences", "token: abcdefghijklmnopqrstuvwxyz", "", "user"); err == nil {
		t.Fatal("core memory must refuse a credential")
	}
	if _, err := s.Store(ctx, StoreReq{Bank: "user", Text: "The Jackett API key is kept in the NAS password manager"}); err != nil {
		t.Fatalf("a sentence about where a key lives is fine: %v", err)
	}
}
