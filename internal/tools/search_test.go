package tools

import (
	"context"
	"strings"
	"testing"
)

// The fusion contract, in three tests: a semantic winner with zero lexical overlap must beat the
// lexical winner; an embedder that fails must leave the lexical result byte-identical to no
// embedder at all; and card vectors must be embedded once per registry content, not per search.

// testEmbedder hands the query a fixed vector and each card the vector chosen for it. The card map
// is keyed by card-text prefix, because the doc string is name + category + description and the
// test controls all three.
func testEmbedder(queryVec []float32, cards map[string][]float32, cardCalls *int) Embedder {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		if len(texts) == 1 {
			return [][]float32{queryVec}, nil
		}
		if cardCalls != nil {
			*cardCalls++
		}
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			for prefix, v := range cards {
				if strings.HasPrefix(txt, prefix) {
					out[i] = v
					break
				}
			}
		}
		return out, nil
	}
}

func searchNames(r *Registry, ctx context.Context, query string, limit int) []string {
	var out []string
	for _, t := range r.Search(ctx, query, limit) {
		out = append(out, t.Name)
	}
	return out
}

func TestSearchSemanticWinnerBeatsLexicalWinner(t *testing.T) {
	// query "collect distant gauge readings": the gauge tool shares four words with it (the lexical
	// winner by a mile), the grass tool shares none — but its card vector points at the query vector
	// while the gauge card is orthogonal to it. The whole point of the seam: meaning, not spelling.
	r := NewRegistry(nil)
	r.Register(
		&Tool{Name: "gauge_reading_collect", Category: "data", Description: "collect distant gauge readings nightly"},
		&Tool{Name: "grass_trim", Category: "home", Description: "trims lawn edges and hedges weekly"},
	)
	lexical := searchNames(r, context.Background(), "collect distant gauge readings", 5)
	if len(lexical) == 0 || lexical[0] != "gauge_reading_collect" {
		t.Fatalf("the lexical baseline must rank the gauge tool first, got %v", lexical)
	}

	r.Embed = testEmbedder([]float32{1, 0}, map[string][]float32{
		"gauge reading collect": {0, 1},  // orthogonal to the query: cosine 0
		"grass trim":            {10, 1}, // same direction: cosine ~0.995
	}, nil)
	fused := searchNames(r, context.Background(), "collect distant gauge readings", 5)
	if len(fused) == 0 || fused[0] != "grass_trim" {
		t.Fatalf("a card semantically alike with the query must outrank a lexically alike one, got %v", fused)
	}
	// and the lexical winner is still in the list: fusion ranks, it does not gate
	if len(fused) < 2 || fused[1] != "gauge_reading_collect" {
		t.Fatalf("the lexical winner must stay in the results, got %v", fused)
	}
}

func TestSearchEmbedderFailureIsLexicalByteForByte(t *testing.T) {
	r := NewRegistry(nil)
	r.Register(
		&Tool{Name: "gauge_reading_collect", Category: "data", Description: "collect distant gauge readings nightly"},
		&Tool{Name: "grass_trim", Category: "home", Description: "trims lawn edges and hedges weekly"},
		&Tool{Name: "readings_archive", Category: "data", Description: "archive old gauge readings safely"},
	)
	ctx := context.Background()
	for _, q := range []string{"collect distant gauge readings", "trim the lawn", "archive readings", "nothing matches this"} {
		want := searchNames(r, ctx, q, 5) // Embed nil: the deterministic baseline

		broken := NewRegistry(nil)
		broken.Register(
			&Tool{Name: "gauge_reading_collect", Category: "data", Description: "collect distant gauge readings nightly"},
			&Tool{Name: "grass_trim", Category: "home", Description: "trims lawn edges and hedges weekly"},
			&Tool{Name: "readings_archive", Category: "data", Description: "archive old gauge readings safely"},
		)
		broken.Embed = func(ctx context.Context, texts []string) ([][]float32, error) {
			return nil, context.DeadlineExceeded // any error: offline, rate limit, crash — irrelevant which
		}
		got := searchNames(broken, ctx, q, 5)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("query %q: embedder failure must be byte-identical to the lexical baseline, want %v got %v", q, want, got)
		}

		// the other failure half: the query embeds fine but the card batch fails — the search must
		// still come back exactly lexical, not a 0.75-weighted rank that would surface zero-hit cards
		halfBroken := NewRegistry(nil)
		halfBroken.Register(
			&Tool{Name: "gauge_reading_collect", Category: "data", Description: "collect distant gauge readings nightly"},
			&Tool{Name: "grass_trim", Category: "home", Description: "trims lawn edges and hedges weekly"},
			&Tool{Name: "readings_archive", Category: "data", Description: "archive old gauge readings safely"},
		)
		halfBroken.Embed = func(ctx context.Context, texts []string) ([][]float32, error) {
			if len(texts) == 1 {
				return [][]float32{{1, 0}}, nil
			}
			return nil, context.DeadlineExceeded
		}
		got = searchNames(halfBroken, ctx, q, 5)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("query %q: card-embed failure must be byte-identical to the lexical baseline, want %v got %v", q, want, got)
		}
	}
}

func TestSearchEmbedsCardsOncePerRegistryContent(t *testing.T) {
	r := NewRegistry(nil)
	r.Register(
		&Tool{Name: "gauge_reading_collect", Category: "data", Description: "collect distant gauge readings nightly"},
		&Tool{Name: "grass_trim", Category: "home", Description: "trims lawn edges and hedges weekly"},
	)
	calls := 0
	r.Embed = testEmbedder([]float32{1, 0}, map[string][]float32{
		"gauge reading collect": {1, 0},
		"grass trim":            {0, 1},
	}, &calls)
	ctx := context.Background()
	searchNames(r, ctx, "collect distant gauge readings", 5)
	searchNames(r, ctx, "trim the hedges", 5) // a second query, same registry
	if calls != 1 {
		t.Fatalf("cards must be embedded once across searches, got %d card embed calls", calls)
	}

	// a registration changes the card text, so the fingerprint moves and the index rebuilds — a
	// stale vector for a renamed or re-described tool would be a quiet wrong-answer bug
	r.Register(&Tool{Name: "bread_bake", Category: "home", Description: "bakes bread from flour"})
	searchNames(r, ctx, "bake bread", 5)
	if calls != 2 {
		t.Fatalf("a registry change must rebuild the card index, got %d card embed calls", calls)
	}
}

// A disabled tool must be findable AS disabled: tool_search needs to say "it is switched off",
// not "it does not exist" — the difference ends a rephrase loop at the first query.
func TestSearchDisabledNamesSwitchedOffTools(t *testing.T) {
	r := NewRegistry(nil)
	r.Register(&Tool{Name: "torrent_search", Category: "jackett", Description: "Search torrent trackers through the local Jackett instance and return the healthiest torrents."})
	r.Register(&Tool{Name: "web_search", Category: "web", Description: "Search the web for pages about a query."})
	r.state["torrent_search"] = stateRow{enabled: false}
	if got := searchNames(r, context.Background(), "torrent", 5); len(got) != 0 {
		t.Fatalf("Search must hide the disabled tool: %v", got)
	}
	var names []string
	for _, tl := range r.SearchDisabled("torrent", 5) {
		names = append(names, tl.Name)
	}
	if len(names) != 1 || names[0] != "torrent_search" {
		t.Fatalf("SearchDisabled = %v, want [torrent_search]", names)
	}
}
