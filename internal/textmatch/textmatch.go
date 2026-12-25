// Package textmatch is a tiny BM25 scorer for ranking short documents
// (tool descriptions, skill summaries, agent traits, bookmarks) with no index.
package textmatch

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// Tokens lowercases and splits s into word tokens (letters/digits, any script),
// splitting snake_case and camelCase-ish separators too.
func Tokens(s string) []string {
	f := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }
	raw := strings.FieldsFunc(strings.ToLower(s), f)
	out := raw[:0]
	for _, t := range raw {
		if len(t) > 1 || t[0] >= 0x80 {
			out = append(out, t)
		}
	}
	return out
}

type Hit struct {
	Index int
	Score float64
	// Cov is how much of the query this doc actually carries: the fraction of the query's
	// idf mass (idf computed over this doc set) that the doc matches. Score is relative to the
	// best scorer in this batch — the best weak match still scores 1.0 when normalized — while
	// Cov is absolute: a doc sharing one common word with an eight-word query has a small Cov
	// no matter how it ranks. Callers that gate on relevance (as opposed to just ordering)
	// multiply their credit by Cov so a thin match cannot pass a floor it did not earn.
	Cov float64
}

// covCorpusFloor is the smallest corpus Cov's idf pretends to see. A pool of a handful of docs
// says nothing about the language: with plain batch idf, tokens every candidate shares score
// ~0 mass while unmatched function words get maximal mass, so a fact matching six content
// tokens of a ten-token query could end up with less coverage than a lone common-token match —
// exactly what a fresh (small) memory must not do. 64 keeps a shared token informative and an
// absent token heavy; above it (normal pools run to hundreds) the floor is idle.
const covCorpusFloor = 64

// covIDF is the idf used for query-coverage mass: like BM25 idf but against a corpus of at
// least covCorpusFloor documents.
func covIDF(n, df int) float64 {
	if n < covCorpusFloor {
		n = covCorpusFloor
	}
	return math.Log(1 + (float64(n)-float64(df)+0.5)/(float64(df)+0.5))
}

// Rank scores docs against query and returns hits (score>0) best-first, up to limit (0 = all).
func Rank(query string, docs []string, limit int) []Hit {
	q := Tokens(query)
	if len(q) == 0 || len(docs) == 0 {
		return nil
	}
	toks := make([][]string, len(docs))
	df := map[string]int{}
	total := 0
	for i, d := range docs {
		toks[i] = Tokens(d)
		total += len(toks[i])
		seen := map[string]bool{}
		for _, t := range toks[i] {
			if !seen[t] {
				seen[t] = true
				df[t]++
			}
		}
	}
	avg := float64(total)/float64(len(docs)) + 1e-9
	// The query's total idf mass — the denominator of every Cov below. Tokens no doc contains
	// still weigh in (their idf is maximal), so a doc that misses the one rare token the query
	// hangs on cannot claim coverage.
	//
	// The idf here is deliberately NOT the batch idf used for Score. Score only orders hits
	// within one batch, so idf over the batch is right for it. Cov gates relevance, and batch
	// idf collapses on a small or topically homogeneous pool: when every candidate contains
	// the query's content words (a fresh memory with four facts about the one project the
	// user is asking about), those words have df = N and idf ~ 0, while the query's function
	// words — matched by nothing — get maximal idf, and a genuinely relevant fact ends up
	// with less coverage than a one-token match in a big pool. A floor on the corpus size idf
	// pretends to see (covCorpusFloor below) restores the statistics of a modest corpus: a
	// token every candidate shares stays informative, an unmatched token stays heavy, and Cov
	// remains a fraction of query mass carried — monotone in how much of the query matches.
	qidf := 0.0
	for _, qt := range q {
		qidf += covIDF(len(docs), df[qt])
	}
	const k1, b = 1.4, 0.75
	var hits []Hit
	for i, tk := range toks {
		tf := map[string]int{}
		for _, t := range tk {
			tf[t]++
		}
		score := 0.0
		cov := 0.0
		for _, qt := range q {
			idf := math.Log(1 + (float64(len(docs))-float64(df[qt])+0.5)/(float64(df[qt])+0.5))
			f := float64(tf[qt])
			if f == 0 {
				// prefix match gives partial credit ("schedul" ~ "schedule")
				for t, c := range tf {
					if len(qt) >= 4 && (strings.HasPrefix(t, qt) || strings.HasPrefix(qt, t) && len(t) >= 4) {
						f += 0.6 * float64(c)
					}
				}
				if f == 0 {
					continue
				}
			}
			cov += covIDF(len(docs), df[qt])
			score += idf * (f * (k1 + 1)) / (f + k1*(1-b+b*float64(len(tk))/avg))
		}
		if score > 0 {
			hits = append(hits, Hit{Index: i, Score: score, Cov: cov / qidf})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}
