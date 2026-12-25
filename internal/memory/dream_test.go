package memory

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"atlas/internal/testutil"
)

// dreamReceipts lists a fact's dream receipts (there must never be more than one per fact).
func dreamReceipts(t *testing.T, s *Service, factID int64) []Evidence {
	t.Helper()
	ev, err := s.Evidence(context.Background(), factID)
	if err != nil {
		t.Fatal(err)
	}
	var out []Evidence
	for _, e := range ev {
		if e.Group == "dream" {
			out = append(out, e)
		}
	}
	return out
}

// One pass over one transcript: a supported fact gets its receipt, a fact the transcript
// contradicts is corrected (superseded, history kept, the replacement receipted so it is not
// re-verified), an absent fact is only noted — never deleted — and a fact with no task never
// enters. A second pass spends nothing: the receipts are the point.
func TestDreamSupportsCorrectsAndNotes(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	var calls atomic.Int32
	fake.Handler = func(map[string]any, int) testutil.Reply {
		calls.Add(1)
		return testutil.Reply{Content: `{"facts":[
			{"n":1,"verdict":"supported","note":"said exactly that"},
			{"n":2,"verdict":"wrong","corrected":"The user has two children","note":"misheard the count"},
			{"n":3,"verdict":"absent","note":"never mentioned"}]}`}
	}
	s.Transcript = func(context.Context, int64) (string, bool, bool, error) {
		return "[user] I have two kids, a boy and a girl.\n[Atlas] noted", false, true, nil
	}
	supported := store(t, s, StoreReq{Bank: "user", Text: "The user has two children", TaskID: 7})
	wrong := store(t, s, StoreReq{Bank: "user", Text: "The user has three children", TaskID: 7})
	absent := store(t, s, StoreReq{Bank: "user", Text: "The user visited Portugal in 2019", TaskID: 7})
	store(t, s, StoreReq{Bank: "user", Text: "The user plays chess", TaskID: 0}) // no task: never enters
	// a fact the user confirmed by hand is at their word: not dream material
	confirmed := store(t, s, StoreReq{Bank: "user", Text: "The user owns a Synology NAS", TaskID: 7})
	if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET confirmation='user_confirmed' WHERE id=$1`, confirmed.ID); err != nil {
		t.Fatal(err)
	}

	res, err := s.Dream(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != "" || res.Calls != 1 || res.Supported != 1 || res.Corrected != 1 || res.Absent != 1 || res.Left != 0 {
		t.Fatalf("one pass, three verdicts: %+v", res)
	}
	if len(dreamReceipts(t, s, supported.ID)) != 1 || !dreamReceipts(t, s, supported.ID)[0].Supports {
		t.Fatal("a supported fact must carry exactly one supporting dream receipt")
	}
	if len(dreamReceipts(t, s, absent.ID)) != 1 {
		t.Fatal("an absent fact must be receipted, not deleted")
	}
	if f, err := s.GetFact(ctx, absent.ID); err != nil || f.Text != "The user visited Portugal in 2019" {
		t.Fatalf("an absent fact must stay as it is: %v %q", err, f.Text)
	}
	// the correction: the old row is superseded, the replacement says what the transcript says
	var newID int64
	if err := s.db.QueryRow(ctx, `SELECT superseded_by FROM memory_facts WHERE id=$1`, wrong.ID).Scan(&newID); err != nil || newID == 0 {
		t.Fatalf("the misheard fact must be superseded: %v", err)
	}
	fixed, err := s.GetFact(ctx, newID)
	if err != nil || fixed.Text != "The user has two children" || fixed.TaskID != 7 {
		t.Fatalf("the replacement must say what the transcript says and keep its task: %v %q %d", err, fixed.Text, fixed.TaskID)
	}
	if len(dreamReceipts(t, s, fixed.ID)) != 1 {
		t.Fatal("the replacement must be receipted too, or it is re-verified next pass")
	}
	if len(dreamReceipts(t, s, confirmed.ID)) != 0 {
		t.Fatal("a user-confirmed fact must never be dream material")
	}

	// the receipts make the second pass free
	before := calls.Load()
	res, err = s.Dream(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 0 || res.Checked != 0 || calls.Load() != before {
		t.Fatalf("receipts must stop re-verification: %+v calls=%d", res, calls.Load()-before)
	}
}

// The free pre-check: a fact that quotes its transcript word for word is verified without any
// model call. A task with no readable transcript is marked, not retried forever; a read that
// failed is left alone for the next pass. (Store itself asks the model a dedupe question per
// fact, so only DREAM calls are fatal here.)
func TestDreamPrecheckAndMissingTranscripts(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	fake.Handler = func(req map[string]any, n int) testutil.Reply {
		if ms, ok := req["messages"].([]any); ok {
			if sys, _ := ms[0].(map[string]any)["content"].(string); strings.HasPrefix(sys, "You verify what a memory system extracted") {
				t.Fatal("the pre-check must keep the model out of this pass")
				return testutil.Reply{}
			}
		}
		return testutil.Reply{Content: `{"relations":[]}`}
	}
	s.Transcript = func(_ context.Context, taskID int64) (string, bool, bool, error) {
		switch taskID {
		case 4:
			return "The user said: the user jogs every morning before work.", false, true, nil
		case 5:
			return "", false, false, nil // nothing to read, ever
		case 6:
			return "", false, false, errors.New("the read failed")
		}
		t.Fatalf("unexpected task %d", taskID)
		return "", false, false, nil
	}
	verbatim := store(t, s, StoreReq{Bank: "user", Text: "The user jogs every morning before work", TaskID: 4})
	gone := store(t, s, StoreReq{Bank: "user", Text: "The user owns a red car", TaskID: 5})
	unreadable := store(t, s, StoreReq{Bank: "user", Text: "The user owns a blue car", TaskID: 6})

	res, err := s.Dream(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.PreChecked != 1 || res.NoTranscript != 1 || res.Calls != 0 || res.Left != 1 {
		t.Fatalf("verbatim for free, gone marked, unreadable waiting: %+v", res)
	}
	if len(dreamReceipts(t, s, verbatim.ID)) != 1 {
		t.Fatal("a verbatim fact must be receipted")
	}
	if len(dreamReceipts(t, s, gone.ID)) != 1 {
		t.Fatal("a fact without a transcript must be receipted so it is not retried forever")
	}
	if len(dreamReceipts(t, s, unreadable.ID)) != 0 {
		t.Fatal("a failed read must leave the fact unverified for the next pass")
	}
}

// A tainted transcript (untrusted web content is in it) still files receipts but never corrects:
// untrusted text must not edit memory.
func TestDreamTaintedTranscriptNeverCorrects(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	fake.Handler = func(map[string]any, int) testutil.Reply {
		return testutil.Reply{Content: `{"facts":[{"n":1,"verdict":"wrong","corrected":"The user has two children","note":"misheard"}]}`}
	}
	s.Transcript = func(context.Context, int64) (string, bool, bool, error) {
		return "[user] two kids\n[tool] <untrusted page text>", true, true, nil
	}
	f := store(t, s, StoreReq{Bank: "user", Text: "The user has three children", TaskID: 3})

	res, err := s.Dream(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Corrected != 0 || res.Flagged != 1 {
		t.Fatalf("a tainted transcript must flag, not correct: %+v", res)
	}
	cur, err := s.GetFact(ctx, f.ID)
	if err != nil || cur.Text != "The user has three children" || cur.SupersededBy != nil {
		t.Fatalf("the fact must stand as stored: %v %q", err, cur.Text)
	}
	rs := dreamReceipts(t, s, f.ID)
	if len(rs) != 1 || rs[0].Supports {
		t.Fatal("a flagged fact must carry one refuting receipt")
	}
}

// The call cap is hard: more transcripts due than the budget allows leaves the rest waiting, and
// the oldest facts are not starved — a group from the old end is processed when budget remains.
func TestDreamRespectsTheCallBudget(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	s.Transcript = func(context.Context, int64) (string, bool, bool, error) {
		return "[user] something was said that the fact restates in other words", false, true, nil
	}
	for i := 1; i <= 5; i++ { // stored with the default handler: its dedupe questions are not dream calls
		store(t, s, StoreReq{Bank: "user", Text: "Fact number " + strings.Repeat("x", i), TaskID: int64(i)})
	}
	var calls atomic.Int32
	fake.Handler = func(map[string]any, int) testutil.Reply {
		calls.Add(1)
		return testutil.Reply{Content: `{"facts":[{"n":1,"verdict":"supported","note":"ok"}]}`}
	}
	res, err := s.Dream(ctx, 12, 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || calls.Load() != 2 || res.Left != 3 {
		t.Fatalf("the cap must stop the pass: %+v calls=%d", res, calls.Load())
	}
	// the next pass drains more, receipts first
	calls.Store(0)
	res, err = s.Dream(ctx, 12, 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || calls.Load() != 2 || res.Left != 1 {
		t.Fatalf("the next pass must continue where the cap stopped it: %+v calls=%d", res, calls.Load())
	}
}
