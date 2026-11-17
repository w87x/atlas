package memory

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

func xccLive(t *testing.T, s *Service, id int64) bool {
	t.Helper()
	var live bool
	if err := s.db.QueryRow(context.Background(), `SELECT valid_to IS NULL FROM memory_facts WHERE id=$1`, id).Scan(&live); err != nil {
		t.Fatal(err)
	}
	return live
}

// xccTagged counts the facts carrying "xcc:" stamps — the resume marker of the cross-check.
func xccTagged(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(context.Background(), `SELECT count(*) FROM memory_facts f WHERE EXISTS(SELECT 1 FROM unnest(f.tags) t WHERE t LIKE 'xcc:%')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A paraphrase group is retired into its keeper, the keeper survives, everything sent is stamped as
// checked so no later pass asks again, and the fold is undoable through the sweep's own trail.
func TestCrossCheckRetiresDuplicatesAndKeepsTheKeeper(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	x := store(t, s, StoreReq{Bank: "user", Text: "User takes green tea in the morning"})
	y := store(t, s, StoreReq{Bank: "user", Text: "User drinks green tea every morning"})
	z := store(t, s, StoreReq{Bank: "user", Text: "Green tea is the user's morning drink of choice"})
	w := store(t, s, StoreReq{Bank: "user", Text: "The NAS reboots itself on Sunday nights"})
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: fmt.Sprintf(`{"duplicates":[{"keep":%d,"drops":[%d,%d]}],"merges":[]}`, y.ID, x.ID, z.ID)}
	}
	rs, err := s.CrossCheckRun(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Batched != 4 || rs[0].Retired != 2 || rs[0].Merged != 0 || rs[0].Bank != "user" {
		t.Fatalf("results: %+v", rs)
	}
	if xccLive(t, s, x.ID) || xccLive(t, s, z.ID) || !xccLive(t, s, y.ID) || !xccLive(t, s, w.ID) {
		t.Fatal("the paraphrases should be gone; the keeper and the stranger should stay")
	}
	for _, id := range []int64{x.ID, z.ID} {
		var sup int64
		if err := s.db.QueryRow(ctx, `SELECT superseded_by FROM memory_facts WHERE id=$1`, id).Scan(&sup); err != nil || sup != y.ID {
			t.Fatalf("#%d should point at the keeper #%d: %d err=%v", id, y.ID, sup, err)
		}
	}
	if n := xccTagged(t, s); n != 4 {
		t.Fatalf("every fact sent (retired ones included) must be stamped: %d", n)
	}
	ops, _ := s.Ops(ctx)
	if len(ops) == 0 || ops[0].Kind != "sweep" {
		t.Fatalf("the fold should be in the undo log as a sweep op: %+v", ops)
	}
	if _, err := s.Undo(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if !xccLive(t, s, x.ID) || !xccLive(t, s, z.ID) {
		t.Fatal("undo should bring the paraphrases back")
	}
	if again, err := s.CrossCheck(ctx); err != nil || again.Skipped == "" {
		t.Fatalf("judged facts must not be asked again: %+v err=%v", again, err)
	}
}

// Complementary fragments become one enriched fact: a NEW row that supersedes them (facts are never edited in
// place), carries the strongest confidence, keeps the anchor's bank and provenance, and notes its source ids.
func TestCrossCheckMergesComplementaryFacts(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	a := store(t, s, StoreReq{Bank: "user", Text: "User boils water in a glass kettle", Confidence: 0.6})
	b := store(t, s, StoreReq{Bank: "user", Text: "User drinks green tea brewed at home most mornings", Confidence: 0.8})
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: fmt.Sprintf(`{"duplicates":[],"merges":[{"into":%d,"absorbs":[%d],"text":"User drinks green tea brewed in a glass kettle at home most mornings"}]}`, b.ID, a.ID)}
	}
	rs, err := s.CrossCheckRun(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Retired != 2 || rs[0].Merged != 1 {
		t.Fatalf("results: %+v", rs)
	}
	var sup int64
	if err := s.db.QueryRow(ctx, `SELECT superseded_by FROM memory_facts WHERE id=$1`, a.ID).Scan(&sup); err != nil {
		t.Fatal(err)
	}
	var text string
	var conf float32
	var tags []string
	var supersedes int64
	var emb bool
	var bankID int64
	if err := s.db.QueryRow(ctx, `SELECT text, confidence, tags, supersedes, embedding IS NOT NULL, bank_id FROM memory_facts WHERE id=$1`, sup).
		Scan(&text, &conf, &tags, &supersedes, &emb, &bankID); err != nil {
		t.Fatal(err)
	}
	if text != "User drinks green tea brewed in a glass kettle at home most mornings" || conf != 0.8 || supersedes != b.ID || !emb || bankID != b.BankID {
		t.Fatalf("enriched fact: %q conf=%v supersedes=%d emb=%v bank=%d", text, conf, supersedes, emb, bankID)
	}
	if !strings.Contains(strings.Join(tags, " "), fmt.Sprintf("xcc-of:%d,%d", b.ID, a.ID)) {
		t.Fatalf("the source ids must be recorded in the tags: %v", tags)
	}
	if xccLive(t, s, a.ID) || xccLive(t, s, b.ID) {
		t.Fatal("the sources should be retired into the enriched fact")
	}
	if !xccLive(t, s, sup) {
		t.Fatal("the enriched fact should live")
	}
	ops, _ := s.Ops(ctx)
	if len(ops) == 0 {
		t.Fatal("the merge should be undoable")
	}
	if _, err := s.Undo(ctx, ops[0].ID); err != nil {
		t.Fatal(err)
	}
	if !xccLive(t, s, a.ID) || !xccLive(t, s, b.ID) {
		t.Fatal("undo should restore the sources")
	}
	if !xccLive(t, s, sup) {
		t.Fatal("the enriched row stays live after undo: the sweep settles any duplicate the old-fashioned way")
	}
}

// An all-distinct batch retires and merges nothing, but is stamped — the pass resumes past it, once.
func TestCrossCheckStampsUnrelatedFacts(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "The NAS reboots itself on Sunday nights"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "User walks the dog before breakfast"})
	f3 := store(t, s, StoreReq{Bank: "user", Text: "User feeds the cat at seven in the evening"})
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: `{"duplicates":[],"merges":[]}`}
	}
	rs, err := s.CrossCheckRun(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Batched != 3 || rs[0].Changes() != 0 {
		t.Fatalf("results: %+v", rs)
	}
	for _, f := range []Fact{f1, f2, f3} {
		if !xccLive(t, s, f.ID) {
			t.Fatalf("#%d should have stayed live", f.ID)
		}
	}
	if n := xccTagged(t, s); n != 3 {
		t.Fatalf("an unrelated batch is still stamped as checked: %d", n)
	}
	if again, err := s.CrossCheck(ctx); err != nil || again.Skipped == "" {
		t.Fatalf("stamped facts must not be re-sent: %+v err=%v", again, err)
	}
}

// A garbage answer fails the batch without writing or stamping anything — so it is retried, not skipped.
func TestCrossCheckGarbageAnswerLeavesItRetryable(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	f1 := store(t, s, StoreReq{Bank: "user", Text: "User plays chess against the house robot"})
	f2 := store(t, s, StoreReq{Bank: "user", Text: "User paints watercolour postcards in winter"})
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: `{"duplicates":[{"keep":`} // cut off mid-object
	}
	rs, err := s.CrossCheckRun(ctx, 2)
	if err == nil || !strings.Contains(err.Error(), "cross-check") {
		t.Fatalf("expected a cross-check failure, got %v (results %+v)", err, rs)
	}
	if len(rs) != 0 {
		t.Fatalf("a failed batch must not be reported as done: %+v", rs)
	}
	var retired int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM memory_facts WHERE valid_to IS NOT NULL`).Scan(&retired); err != nil {
		t.Fatal(err)
	}
	if retired != 0 || xccTagged(t, s) != 0 {
		t.Fatalf("nothing should be written or stamped: retired=%d stamped=%d", retired, xccTagged(t, s))
	}
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: `{"duplicates":[],"merges":[]}`}
	}
	if rs, err := s.CrossCheckRun(ctx, 1); err != nil || len(rs) != 1 {
		t.Fatalf("the same facts should be retried: %+v err=%v", rs, err)
	}
	if !xccLive(t, s, f1.ID) || !xccLive(t, s, f2.ID) || xccTagged(t, s) != 2 {
		t.Fatal("the retried batch should pass cleanly and be stamped")
	}
}

// Ids the model names from another bank (or from nowhere) are ignored: the batch is the boundary. A merge that
// reaches outside it is dropped whole — its text was allowed to restate those facts, so folding only some
// would invent information.
func TestCrossCheckIgnoresForeignIds(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	u1 := store(t, s, StoreReq{Bank: "user", Text: "User waters the ferns on Fridays"})
	u2 := store(t, s, StoreReq{Bank: "user", Text: "User waters the ferns every Friday"})
	u3 := store(t, s, StoreReq{Bank: "user", Text: "User keeps the ferns on the north windowsill"})
	p1 := store(t, s, StoreReq{Bank: "project:Watch", Text: "The moisture sensor reports every hour"})
	p2 := store(t, s, StoreReq{Bank: "project:Watch", Text: "The moisture sensor runs on a coin cell"})
	p3 := store(t, s, StoreReq{Bank: "project:Watch", Text: "The sensor firmware vibrates loose twice a year"})
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: fmt.Sprintf(`{"duplicates":[{"keep":%d,"drops":[%d,%d,9999]}],"merges":[{"into":%d,"absorbs":[%d],"text":"User keeps ferns on the north windowsill and waters them every Friday"}]}`,
			u1.ID, u2.ID, p2.ID, u3.ID, p3.ID)}
	}
	rs, err := s.CrossCheckRun(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Retired != 1 || rs[0].Merged != 0 || rs[0].Batched != 3 || rs[0].Bank != "user" {
		t.Fatalf("results: %+v", rs)
	}
	if xccLive(t, s, u2.ID) {
		t.Fatal("the in-batch duplicate should be retired")
	}
	if !xccLive(t, s, u1.ID) || !xccLive(t, s, u3.ID) {
		t.Fatal("the keeper, and the fact named by the foreign merge, should stay")
	}
	for _, f := range []Fact{p1, p2, p3} {
		if !xccLive(t, s, f.ID) {
			t.Fatalf("project fact #%d belongs to another bank and must be untouched", f.ID)
		}
	}
	var tagged int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id WHERE b.kind='project' AND EXISTS(SELECT 1 FROM unnest(f.tags) t WHERE t LIKE 'xcc:%')`).Scan(&tagged); err != nil {
		t.Fatal(err)
	}
	if tagged != 0 {
		t.Fatal("facts that were never sent must not be stamped")
	}
	if n := xccTagged(t, s); n != 3 {
		t.Fatalf("only the batch (three user facts) is stamped: %d", n)
	}
}

var idLine = regexp.MustCompile(`#(\d+) \[added`)

// sendIDs returns the fact ids the model was shown in the last chat request.
func sendIDs(req map[string]any) []int64 {
	var ids []int64
	for _, m := range req["messages"].([]any) {
		cc, _ := m.(map[string]any)["content"].(string)
		for _, mm := range idLine.FindAllStringSubmatch(cc, -1) {
			if n, err := strconv.ParseInt(mm[1], 10, 64); err == nil {
				ids = append(ids, n)
			}
		}
	}
	return ids
}

func subset(ids, of []int64) bool {
	for _, id := range ids {
		if !slices.Contains(of, id) {
			return false
		}
	}
	return true
}

// The batch is the seed — the bank's oldest unchecked fact — plus its nearest unchecked neighbours when
// vectors are on (one wording cluster), or the next unchecked ids in id order while they are off. Stamped
// facts are never picked again, so batches roll across the corpus without overlap.
func TestCrossCheckBatchSelection(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	if err := s.settings.Set(ctx, settings.KeyMemory, settings.Memory{CrossCheck: true, CrossCheckBatch: 10}); err != nil {
		t.Fatal(err)
	}
	var tea, router []int64
	for i := 0; i < 12; i++ {
		tea = append(tea, store(t, s, StoreReq{Bank: "user", Text: fmt.Sprintf("User drinks green tea in the morning at home, cup %d", i)}).ID)
		router = append(router, store(t, s, StoreReq{Bank: "user", Text: fmt.Sprintf("Router firmware updates itself overnight, build %d", i)}).ID)
	}
	var rounds [][]int64
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		rounds = append(rounds, sendIDs(req))
		return testutil.Reply{Content: `{"duplicates":[],"merges":[]}`}
	}
	run := func() []int64 {
		if _, err := s.CrossCheck(ctx); err != nil {
			t.Fatal(err)
		}
		return rounds[len(rounds)-1]
	}
	first, second := run(), run()
	for _, ids := range [][]int64{first, second} {
		if len(ids) != 10 {
			t.Fatalf("a batch holds CrossCheckBatch facts: %v", ids)
		}
	}
	if s.VectorOn {
		if len(first) == 0 || first[0] != tea[0] || !subset(first, tea) {
			t.Fatalf("the seed plus its nearest neighbours should be one wording cluster, seed first: %v", first)
		}
	} else {
		var want []int64
		for i := 0; i < 5; i++ { // stores interleave the clusters, so id order mixes them
			want = append(want, tea[i], router[i])
		}
		if !slices.Equal(first, want) {
			t.Fatalf("without vectors the batch is just the next unchecked ids: %v (want %v)", first, want)
		}
	}
	for _, id := range second {
		if slices.Contains(first, id) {
			t.Fatalf("a stamped fact was sent twice: %d", id)
		}
	}
}

// maxBatches bounds the model calls (one per batch), and banks with unchecked facts are served in turn.
func TestCrossCheckRunBoundsCallsAndRotatesBanks(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	if err := s.settings.Set(ctx, settings.KeyMemory, settings.Memory{CrossCheck: true, CrossCheckBatch: 10}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		store(t, s, StoreReq{Bank: "user", Text: fmt.Sprintf("User collects vinyl records, shelf %d", i)})
	}
	for i := 0; i < 20; i++ {
		store(t, s, StoreReq{Bank: "project:Records", Text: fmt.Sprintf("The archive lists every pressing, page %d", i)})
	}
	fake.Handler = func(_ map[string]any, _ int) testutil.Reply {
		return testutil.Reply{Content: `{"duplicates":[],"merges":[]}`}
	}
	before := len(fake.Recorded())
	rs, err := s.CrossCheckRun(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 {
		t.Fatalf("expected exactly maxBatches batches: %+v", rs)
	}
	if calls := len(fake.Recorded()) - before; calls != 3 {
		t.Fatalf("one model call per batch: %d calls, want 3", calls)
	}
	if rs[0].Bank != "user" || rs[1].Bank != "project:Records" || rs[2].Bank != "user" {
		t.Fatalf("banks must rotate: %s, %s, %s", rs[0].Bank, rs[1].Bank, rs[2].Bank)
	}
	if n := xccTagged(t, s); n != 30 {
		t.Fatalf("three batches of ten stamp thirty facts: %d", n)
	}
	rest, err := s.CrossCheckRun(ctx, 10)
	if err != nil || len(rest) != 2 {
		t.Fatalf("the rest of the corpus is due, then the run stops: %+v err=%v", rest, err)
	}
	if done, err := s.CrossCheck(ctx); err != nil || done.Skipped == "" {
		t.Fatalf("the whole corpus is checked now: %+v err=%v", done, err)
	}
}
