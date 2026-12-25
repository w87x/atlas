package textmatch

import (
	"testing"
)

// Cov is the absolute gate behind the lexical lane: Score is only ever comparable within one
// batch (callers normalize by the top scorer, so the best weak match is 1.0 like the best
// strong one), while Cov says how much of the query a doc actually carries, whatever the batch
// looks like. These cases pin the property the memory recall fix depends on: a doc sharing one
// common token with a multi-token query must have a small Cov even when it is the ONLY hit in
// the batch (the new-conversation case — nothing relevant exists, so it "tops" trivially), and
// a doc carrying the query's rare tokens must have a high one.
func TestCoverageIsAbsoluteNotBatchRelative(t *testing.T) {
	docs := []string{
		"User goes jogging tomorrow morning",                      // shares only the common "tomorrow"
		"User buys basil and honey at the weekend farmers market", // carries the rare tokens
	}
	query := "remind me to pick up basil and honey tomorrow"
	hits := Rank(query, docs, 0)
	if len(hits) != 2 {
		t.Fatalf("expected both docs to hit, got %d", len(hits))
	}
	byIdx := map[int]Hit{}
	for _, h := range hits {
		byIdx[h.Index] = h
	}
	weak, strong := byIdx[0], byIdx[1]
	if !(weak.Cov < 0.15) {
		t.Fatalf("one common token of a nine-token query must carry almost no coverage, got %.3f", weak.Cov)
	}
	if strong.Cov < 2*weak.Cov {
		t.Fatalf("carrying the rare tokens must cover far more of the query: strong=%.3f weak=%.3f", strong.Cov, weak.Cov)
	}
	// batch-relative Score, absolute Cov: with the strong doc removed, the weak one is now the
	// best hit of the batch — its Score/top is 1.0 — but its Cov must stay a rounding-error
	// fraction (cov-side idf floors the corpus it pretends to see, so the number barely shifts;
	// the POINT is that being the only hit in a near-empty batch never turns a one-token match
	// into coverage).
	solo := Rank(query, []string{docs[0]}, 0)
	if len(solo) != 1 {
		t.Fatal("the weak doc must still hit alone")
	}
	if !(solo[0].Cov < 0.15) {
		t.Fatalf("a lone weak hit must not gain coverage by being alone in the batch, got %.3f", solo[0].Cov)
	}
}

// The degeneracy that motivated covCorpusFloor: a tiny, topically homogeneous pool — a fresh
// memory holding nothing but facts about the one project the user asks about — makes batch idf
// worth ~0 for the tokens every candidate shares, while the query's unmatched function words get
// maximal mass. Coverage must not collapse there: a doc matching every content token of the
// query is a nearly complete carry, not a weaker match than a lone token in a big pool (the
// agent package's remembered-footer test caught exactly this inversion).
func TestCoverageSurvivesHomogeneousPools(t *testing.T) {
	query := "what cedar planking does the quartz harbor observatory deck need"
	docs := []string{
		"The Quartz Harbor observatory deck is finished in cedar planking graded A",
		"The Quartz Harbor observatory deck is finished in cedar planking graded B",
		"The Quartz Harbor observatory deck is finished in cedar planking graded C",
		"The Quartz Harbor observatory deck is finished in cedar planking graded D",
	}
	hits := Rank(query, docs, 0)
	if len(hits) != 4 {
		t.Fatalf("expected all four docs to hit, got %d", len(hits))
	}
	for _, h := range hits {
		if !(h.Cov >= 0.35) { // lexCovRef, the bar memory scales lexical credit against
			t.Fatalf("matching every content token of the query must carry coverage past the lexical reference 0.35, got %.3f", h.Cov)
		}
	}
}
