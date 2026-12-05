package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"atlas/internal/memory"
	"atlas/internal/testutil"
)

// recallFactText builds a fact that lexical recall finds for the quartz-harbor query (it shares the
// query's distinctive words) but that is far past the recall budget on its own — several of these give
// the budget something to drop, which is what separates the pack's survivors from its candidates.
func recallFactText(filler string) string {
	return "The Quartz Harbor observatory deck is finished in cedar planking " + filler + " " + strings.Repeat("maintenance detail ", 220)
}

// A turn whose recall pack had facts must log its reply with the facts that ACTUALLY made it into the
// pack attached as the "what I remembered" footer — the post-truncation set, never the candidates: facts
// the token budget dropped never reached the model, and showing them would be a lie about what the reply
// leaned on.
func TestRememberedFooterCarriesPackFacts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	query := "what cedar planking does the Quartz Harbor observatory deck need"
	var texts []string
	for _, filler := range []string{"graded A", "graded B", "graded C", "graded D"} {
		f := recallFactText(filler)
		texts = append(texts, f)
		if _, err := h.e.Memory.Store(ctx, memory.StoreReq{Bank: "user", Text: f, Source: "user"}); err != nil {
			t.Fatal(err)
		}
	}
	// a constant reply: the planner, routing and memory's dedupe classifier all take model calls too,
	// and only the final answer matters here
	h.fake.Handler = func(_ map[string]any, _ int) testutil.Reply { return testutil.Reply{Content: "Cedar, as always."} }
	key := ChatKey("web", "")
	if err := h.e.UserMessage(ctx, UserMsg{Text: query}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool { return !h.e.ChatBusy(key) })
	hist, err := h.e.ChatHistory(ctx, "web", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var reply *ChatMsg
	for i := range hist {
		if hist[i].Role == "agent" && !hist[i].Interim {
			reply = &hist[i]
		}
	}
	if reply == nil {
		t.Fatal("no agent reply was logged")
	}
	// each fact alone blows the 250-token recall budget, so the pack could carry exactly one line
	if len(reply.Remembered) != 1 {
		t.Fatalf("the footer must carry the pack's single surviving fact, got %d: %+v", len(reply.Remembered), reply.Remembered)
	}
	if reply.Remembered[0].Bank != "user" {
		t.Fatalf("the footer must name the fact's bank, got %q", reply.Remembered[0].Bank)
	}
	want := strings.TrimSpace(reply.Remembered[0].Text)
	known := false
	for _, tx := range texts {
		if want == strings.TrimSpace(tx) {
			known = true
		}
	}
	if !known {
		t.Fatalf("the footer fact must be one of the stored facts, got %q", want)
	}
	// and it must be exactly what the model was told: the system prompt's recall section carries the
	// same single fact — the footer and the prompt cannot disagree
	sawPack := false
	for _, req := range h.fake.Recorded() {
		if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, "## Relevant memory") {
			continue
		}
		sys := req.Messages[0].Content
		if n := strings.Count(sys, "- [fact"); n != 1 {
			t.Fatalf("the recall pack sent to the model must carry one line, got %d", n)
		}
		if !strings.Contains(sys, want) {
			t.Fatalf("the pack line and the footer fact must be the same fact: %q not in prompt", want)
		}
		sawPack = true
	}
	if !sawPack {
		t.Fatal("the run never received a recall pack, so the footer cannot be trusted to reflect it")
	}
	// proof the budget really dropped something: recall had several candidates to choose from
	cands, err := h.e.Memory.Find(ctx, memory.FindReq{Query: query, Banks: []string{"user", "profile:" + AtlasName}, Agent: AtlasName, K: 6, MinRel: 0.4, NoLinks: true})
	if err != nil || len(cands) < 2 {
		t.Fatalf("recall must have had several candidates for the budget to drop, got %d (%v)", len(cands), err)
	}
}

// A turn that recalled nothing logs no footer — the feature must be invisible without recall, not a
// dangling "remembered · 0" stub on every reply.
func TestRememberedNoFooterWithoutRecall(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Handler = func(_ map[string]any, _ int) testutil.Reply { return testutil.Reply{Content: "Hello!"} }
	key := ChatKey("web", "")
	if err := h.e.UserMessage(ctx, UserMsg{Text: "hi there"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, func() bool { return !h.e.ChatBusy(key) })
	hist, err := h.e.ChatHistory(ctx, "web", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range hist {
		if m.Role == "agent" && !m.Interim && len(m.Remembered) > 0 {
			t.Fatalf("a turn with no recall must log no footer, got %+v", m.Remembered)
		}
	}
}
