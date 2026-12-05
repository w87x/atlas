package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"atlas/internal/testutil"
)

// Bank routing prevents topic forks at write time. The fakes here use hashed bag-of-words
// embeddings (testutil.Embed), so token overlap between fact texts is what similarity means:
// texts are crafted to land in the tiers routing distinguishes (name match / clear content /
// ambiguous content / unrelated).

func TestRouteBankNameVariantsSnapWithoutAModel(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	store(t, s, StoreReq{Bank: "domain:GLM", Text: "GLM is a family of bilingual LLMs from Zhipu AI"})
	before := len(fake.Recorded())

	// the same bank, written differently: canonical spelling, never a reroute
	for _, spec := range []string{"domain:GLM", "domain:glm", "domain:Glm", "domain: G L M "} {
		got, from := s.routeBank(ctx, spec, "", "GLM-5.3 was released")
		if from != "" {
			t.Fatalf("%q: a spelling variant is the same bank, not a reroute", spec)
		}
		if got != "domain:GLM" {
			t.Fatalf("%q: expected canonical domain:GLM, got %q", spec, got)
		}
	}
	// personal banks and malformed specs pass through untouched
	for _, spec := range []string{"user", "profile:Scout", "project:", "nonsense"} {
		if got, from := s.routeBank(ctx, spec, "Scout", "any text"); got != spec || from != "" {
			t.Fatalf("%q: should pass through unchanged, got %q (from %q)", spec, got, from)
		}
	}
	// a new kind is not a candidate for an old one: projects and domains stay separate here
	if got, from := s.routeBank(ctx, "project:GLM", "", "GLM is a family of bilingual LLMs from Zhipu AI"); from != "" || got != "project:GLM" {
		t.Fatalf("cross-kind banks must not snap, got %q from %q", got, from)
	}
	if n := len(fake.Recorded()); n != before {
		t.Fatalf("name routing must not spend a model call: %d extra", n-before)
	}
}

func TestRouteBankContentTiers(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	store(t, s, StoreReq{Bank: "domain:Alpha", Text: "alpha bravo charlie delta"})
	store(t, s, StoreReq{Bank: "domain:Alpha", Text: "alpha bravo charlie echo"})
	store(t, s, StoreReq{Bank: "domain:Unrelated", Text: "zulu yankee whiskey xray victor"})

	answers := map[string]bool{} // "confirm" calls answered true unless overridden below
	asked := 0
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		msgs, _ := req["messages"].([]any)
		body := ""
		if len(msgs) > 0 {
			if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
				body = fmt.Sprint(last["content"])
			}
		}
		if strings.Contains(body, "New bank:") {
			asked++
			if answers["no"] {
				return testutil.Reply{Content: `{"same":false}`}
			}
			return testutil.Reply{Content: `{"same":true}`}
		}
		return testutil.Reply{Content: `{"facts":[]}`}
	}

	// clear content match: near-paraphrase of the bank's contents — snaps without asking
	got, from := s.routeBank(ctx, "domain:Alfa", "", "alpha bravo charlie delta")
	if got != "domain:Alpha" || from != "domain:Alfa" {
		t.Fatalf("clear match should snap, got %q from %q", got, from)
	}
	if asked != 0 {
		t.Fatalf("a clear match must not ask the model, asked %d", asked)
	}

	// ambiguous match: some overlap, not enough to decide alone — the model confirms
	got, from = s.routeBank(ctx, "domain:Alfa 2", "", "alpha bravo golf")
	if got != "domain:Alpha" || from != "domain:Alfa 2" {
		t.Fatalf("ambiguous match should snap after confirmation, got %q from %q", got, from)
	}
	if asked != 1 {
		t.Fatalf("exactly one confirmation expected, got %d", asked)
	}

	// the verdict is remembered: the same name pair never asks again
	spec, _ := s.routeBank(ctx, "domain:Alfa 2", "", "alpha bravo golf")
	if spec != "domain:Alpha" {
		t.Fatalf("a repeated pair should still snap from cache, got %q", spec)
	}
	if asked != 1 {
		t.Fatalf("a repeated pair must hit the cache, asked %d", asked)
	}

	// unrelated: no candidate is even similar enough to ask about
	answers["no"] = true
	before := asked
	got, from = s.routeBank(ctx, "domain:November", "", "november oscar papa quebec romeo")
	if from != "" || got != "domain:November" {
		t.Fatalf("an unrelated topic stays its own bank, got %q from %q", got, from)
	}
	if asked != before {
		t.Fatalf("no model call expected for an unrelated bank, got %d more", asked-before)
	}
}

func TestDistilRoutesVariantBanksAndLeavesATrail(t *testing.T) {
	ctx := context.Background()
	s, fake := newSvc(t)
	// hashed bag-of-words embeddings make similarity mean token overlap, so the bank's facts
	// are crafted to share most of their tokens with what extraction will propose
	store(t, s, StoreReq{Bank: "domain:Alpha", Text: "alpha bravo charlie delta"})
	store(t, s, StoreReq{Bank: "domain:Alpha", Text: "alpha bravo charlie echo"})

	// the extraction proposes a fork of the same topic under a new name; the fact is a clear
	// content match for the existing bank, so it is filed there and the move is audited
	fake.Handler = func(req map[string]any, call int) testutil.Reply {
		msgs, _ := req["messages"].([]any)
		body := ""
		if len(msgs) > 0 {
			if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
				body = fmt.Sprint(last["content"])
			}
		}
		if strings.Contains(body, "New bank:") {
			return testutil.Reply{Content: `{"same":true}`}
		}
		return testutil.Reply{Content: `{"facts":[{"text":"alpha bravo golf","bank":"domain:Alfa","confidence":0.9,"value_ratio":0.6,"subject":"alpha","predicate":"bravo","object":"golf"}]}`}
	}
	raws := []rawRow{{id: 1, from: "user", to: "Atlas", text: "alpha bravo golf", agent: "Atlas", at: time.Now()}}
	stored, pending, err := s.distil(ctx, "Atlas", raws, "")
	if err != nil || stored != 1 || pending != 0 {
		t.Fatalf("distil: stored=%d pending=%d err=%v", stored, pending, err)
	}
	if _, err := s.BankBySpec(ctx, "domain:Alfa", "", false); err == nil {
		t.Fatal("the fork bank must not have been created, but exists")
	}
	alpha, err := s.BankBySpec(ctx, "domain:Alpha", "", false)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM memory_audit WHERE action='move' AND fact_id IN (SELECT id FROM memory_facts WHERE bank_id=$1)`, alpha.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected one routed-at-store audit entry for the fact, got %d", n)
	}
}
