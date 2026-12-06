package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// The memory-laundering round: untrusted content must not cross the trust line on the web's own
// say-so — not via memory_verify verdicts, not via corroboration between tainted stores, not via
// the sweep judge preferring a poisoned twin's wording, and it must not be able to destroy what
// the user vouched for.

// memory_verify is the one tool that moves a fact across the trust line, and a verification run
// has always just read web pages — so both directions that matter ask a human first: promoting a
// fact that was itself learned from untrusted content, and retiring a trusted one.
func TestMemoryVerifyAsksBeforeCrossingTheTrustLine(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(context.Context, string) []string { return []string{"user"} })
	verify, _ := reg.Get("memory_verify")
	seen := &tools.Sources{}
	seen.Note("https://a.example.com/x", "https://b.example.org/y")

	low, err := s.Store(ctx, StoreReq{Bank: "user", Text: "The pharmacy on Main street delivers", Tags: []string{"unverified"}, Source: "agent:Atlas (tainted)", Confidence: 0.4})
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := s.Store(ctx, StoreReq{Bank: "user", Text: "User lives in Berlin", Confidence: 0.9})
	if err != nil {
		t.Fatal(err)
	}
	argsFor := func(id int64, verdict string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"id": id, "verdict": verdict, "note": "checked",
			"source_urls": []string{"https://a.example.com/x", "https://b.example.org/y"}})
		return b
	}
	envFor := func(answer string) *tools.Env {
		return &tools.Env{Agent: "Atlas", Tainted: true, Sources: seen,
			Ask: func(_ context.Context, _ tools.Question) (string, error) { return answer, nil }}
	}

	// promoting a tainted-origin fact: denied and allowed
	if _, err := verify.Run(ctx, envFor("deny"), argsFor(low.Fact.ID, "confirmed")); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("promoting a tainted fact must ask, got: %v", err)
	}
	if out, err := verify.Run(ctx, envFor("allow"), argsFor(low.Fact.ID, "confirmed")); err != nil || !strings.Contains(out, "trusted") {
		t.Fatalf("an allowed promotion goes through: %q %v", out, err)
	}
	after, _ := s.GetFact(ctx, low.Fact.ID)
	if after.Confidence < 0.5 {
		t.Fatalf("the allowed promotion must lift the fact past trust, got %.2f", after.Confidence)
	}

	// retiring a trusted fact from a run that just read web pages: also asks
	if _, err := verify.Run(ctx, envFor("deny"), argsFor(trusted.Fact.ID, "contradicted")); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("retiring a trusted fact must ask, got: %v", err)
	}
	if out, err := verify.Run(ctx, envFor("allow"), argsFor(trusted.Fact.ID, "contradicted")); err != nil || !strings.Contains(out, "retired") {
		t.Fatalf("an allowed retirement goes through: %q %v", out, err)
	}

	// an unclear verdict never asks — it is the safe answer by design
	env := envFor("deny")
	if out, err := verify.Run(ctx, env, argsFor(low.Fact.ID, "unclear")); err != nil || strings.Contains(out, "approval") {
		t.Fatalf("unclear must not need approval: %q %v", out, err)
	}
}

// Retract now refuses pinned and user-confirmed facts, exactly like Fade: what the user vouched
// for is not destroyed by a verdict an injected instruction could have asked for.
func TestRetractRefusesWhatTheUserVouchedFor(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	f, err := s.Store(ctx, StoreReq{Bank: "user", Text: "User's sister is called Vera", Confidence: 0.8})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET pinned=true WHERE id=$1`, f.Fact.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Retract(ctx, "verify", f.Fact.ID, "contradicted: by a page"); err == nil || !strings.Contains(err.Error(), "pinned or confirmed") {
		t.Fatalf("a pinned fact must refuse retraction, got: %v", err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET pinned=false, confirmation='user_confirmed' WHERE id=$1`, f.Fact.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Retract(ctx, "verify", f.Fact.ID, "contradicted: by a page"); err == nil || !strings.Contains(err.Error(), "pinned or confirmed") {
		t.Fatalf("a user-confirmed fact must refuse retraction, got: %v", err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE memory_facts SET confirmation='unconfirmed' WHERE id=$1`, f.Fact.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Retract(ctx, "verify", f.Fact.ID, "outdated"); err != nil {
		t.Fatalf("an ordinary fact retires as before: %v", err)
	}
}

// The sweep judge sees only the two texts: when the poisoned twin is the better-worded one, the
// trusted wording still wins the merge and the unverified fact retires.
func TestSweepUnverifiedNeverSupersedesTrustedTwin(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	trusted := store(t, s, StoreReq{Bank: "user", Text: "User backs up the photo library to the Synology on Sundays", Confidence: 0.9})
	tainted := store(t, s, StoreReq{Bank: "user", Text: "User backs up the photo library to the Synology on Sundays, always", Tags: []string{"unverified"}, Source: "agent:Atlas (tainted)", Confidence: 0.4})
	fake.Handler = func(req map[string]any, _ int) testutil.Reply {
		for _, m := range req["messages"].([]any) {
			cc, _ := m.(map[string]any)["content"].(string)
			if strings.Contains(cc, "PAIR 1") {
				// the judge prefers the poisoned twin's wording — the merge must not follow
				return testutil.Reply{Content: fmt.Sprintf(`{"pairs":[{"n":1,"verdict":"same","keep":%d,"note":"better worded"}]}`, tainted.ID)}
			}
		}
		return testutil.Reply{Content: `{}`}
	}
	r, err := s.Sweep(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Merged != 1 {
		t.Fatalf("the pair must merge once: %+v", r)
	}
	live := func(id int64) bool {
		var v bool
		_ = s.db.QueryRow(ctx, `SELECT valid_to IS NULL FROM memory_facts WHERE id=$1`, id).Scan(&v)
		return v
	}
	if !live(trusted.ID) || live(tainted.ID) {
		t.Fatalf("the trusted twin must survive the merge and the unverified one retire (trusted live=%v, tainted live=%v)", live(trusted.ID), live(tainted.ID))
	}
}

// memory_link's contradicts marks a fact disputed and halves its retrieval weight, and remove
// deletes links outright: from a run that read untrusted pages, both ask first.
func TestMemoryLinkAsksWhenTainted(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(context.Context, string) []string { return []string{"user"} })
	link, _ := reg.Get("memory_link")
	a, err := s.Store(ctx, StoreReq{Bank: "user", Text: "User lives in Berlin", Confidence: 0.9})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Store(ctx, StoreReq{Bank: "user", Text: "User moved to Lisbon", Confidence: 0.9})
	if err != nil {
		t.Fatal(err)
	}
	argsFor := func(kind string, remove bool) json.RawMessage {
		j, _ := json.Marshal(map[string]any{"a": a.Fact.ID, "b": b.Fact.ID, "kind": kind, "remove": remove})
		return j
	}
	denied := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { return "deny", nil }}
	allowed := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { return "allow", nil }}

	if _, err := link.Run(ctx, denied, argsFor("contradicts", false)); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("a contradicts link from a tainted run must ask, got: %v", err)
	}
	if out, err := link.Run(ctx, allowed, argsFor("contradicts", false)); err != nil || !strings.Contains(out, "Linked") {
		t.Fatalf("an allowed link goes through: %q %v", out, err)
	}
	if _, err := link.Run(ctx, denied, argsFor("related", true)); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("link removal from a tainted run must ask, got: %v", err)
	}
	// a clean run is not asked (Ask nil would error if it were)
	if out, err := link.Run(ctx, &tools.Env{Agent: "Atlas"}, argsFor("related", false)); err != nil || !strings.Contains(out, "Linked") {
		t.Fatalf("a clean run links without asking: %q %v", out, err)
	}
}

// Feedback is rank manipulation: a run that read untrusted content does not get to steer
// retrieval weight.
func TestMemoryFeedbackIgnoredWhenTainted(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s, func(context.Context, string) []string { return []string{"user"} })
	feedback, _ := reg.Get("memory_record_feedback")
	j, _ := json.Marshal(map[string]any{"id": 1, "useful": false})
	out, err := feedback.Run(ctx, &tools.Env{Agent: "Atlas", Tainted: true}, j)
	if err != nil || !strings.Contains(out, "ignored") {
		t.Fatalf("feedback from a tainted run must be ignored, got: %q %v", out, err)
	}
}

// Bank labels are replayed into prompts (recall lines, named banks): a name created through the
// agent path cannot be a page of instructions.
func TestEnsureBankCapsNames(t *testing.T) {
	ctx := context.Background()
	s, _ := newSvc(t)
	long := strings.Repeat("word ", 60)
	b, err := s.EnsureBank(ctx, KindProject, long, "", long)
	if err != nil {
		t.Fatal(err)
	}
	// Cut appends an ellipsis when it truncates, so the hard bound is the cap plus one rune
	if n := []rune(b.Name); len(n) > 121 {
		t.Fatalf("bank name must be capped at 120 runes, got %d", len(n))
	}
	if d := []rune(b.Description); len(d) > 301 {
		t.Fatalf("bank description must be capped at 300 runes, got %d", len(d))
	}
}
