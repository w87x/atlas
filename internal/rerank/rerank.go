// Package rerank speaks the de-facto standard /rerank API shape shared by text-embeddings-inference,
// Cohere, Jina and SiliconFlow: POST {model, query, documents, top_n} and get back
// {results: [{index, relevance_score}]} — the indices of the best documents, best first.
//
// This is the cross-encoder stage of two-stage retrieval: a bi-encoder (the embedding model) embeds
// every card once and the query once, and recalls the plausible candidates cheaply; the reranker then
// scores each (query, document) PAIR together, which is sharper than any cosine but far too slow to run
// over a whole corpus. Atlas uses it for skill search, where picking the exactly-right skill among
// near-synonymous ones is the whole point (R3-rerank-0.6b was trained for precisely this job).
package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Client talks to one reranker endpoint. URL is the FULL endpoint path (e.g.
// http://localhost:8080/rerank for a local TEI, or a hosted /v1/rerank); Model is whatever name the
// endpoint expects ("" lets the endpoint use its default); Key is a bearer token when one is needed.
type Client struct {
	URL   string
	Model string
	Key   string
	HTTP  *http.Client
}

type request struct {
	Model     string   `json:"model,omitempty"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	TopN      int      `json:"top_n"`
}

type result struct {
	Index     int     `json:"index"`
	Relevance float64 `json:"relevance_score"`
}

type response struct {
	Results []result `json:"results"`
}

// Rerank returns the indices of docs, best match for the query first, at most topN of them. Callers
// treat any error as "keep the order you had": a reranker being down must never break the search
// behind it, which is why the timeout is short — a slow rerank is a skipped rerank.
func (c *Client) Rerank(ctx context.Context, query string, docs []string, topN int) ([]int, error) {
	if c.URL == "" || query == "" || len(docs) == 0 {
		return nil, fmt.Errorf("rerank: nothing to do")
	}
	if topN <= 0 || topN > len(docs) {
		topN = len(docs)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	body, err := json.Marshal(request{Model: c.Model, Query: query, Documents: docs, TopN: topN})
	if err != nil {
		return nil, err
	}
	ectx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ectx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rerank: endpoint answered %s", resp.Status)
	}
	var out response
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	// Indices come back best-first per the API contract, but a hostile or buggy endpoint must not be
	// able to make us index out of range — every index is validated before it is trusted.
	seen := map[int]bool{}
	order := make([]int, 0, len(out.Results))
	for _, r := range out.Results {
		if r.Index < 0 || r.Index >= len(docs) || seen[r.Index] {
			continue
		}
		seen[r.Index] = true
		order = append(order, r.Index)
		// top_n is a request, not a contract: an endpoint that ignores it must not be able to grow
		// the shortlist past what the caller asked for.
		if len(order) >= topN {
			break
		}
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("rerank: endpoint returned no usable results")
	}
	return order, nil
}
