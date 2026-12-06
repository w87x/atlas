package rerank

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The tests speak to the wire shape itself: the request must carry model/query/documents/top_n and a
// bearer key when one is configured, and the answer must be trusted only as far as its indices are
// valid — best-first order kept, junk filtered, top_n enforced on our side too.

func TestRerankOrdersFiltersAndSendsTheRightRequest(t *testing.T) {
	var got request
	var auth, ctype, method string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		auth = r.Header.Get("Authorization")
		ctype = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		// index 99 is out of range, index 2 appears twice — both must be dropped, and top_n=2 must
		// stop the order after two good entries even though a third (index 1) is usable
		io.WriteString(w, `{"results":[{"index":2,"relevance_score":0.9},{"index":0,"relevance_score":0.5},{"index":99,"relevance_score":0.4},{"index":2,"relevance_score":0.3},{"index":1,"relevance_score":0.2}]}`)
	}))
	defer srv.Close()

	c := &Client{URL: srv.URL + "/rerank", Model: "r3", Key: "k1"}
	order, err := c.Rerank(context.Background(), "trim grass", []string{"mow lawn", "bake bread", "edge trimmer"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost {
		t.Fatalf("expected POST, got %s", method)
	}
	if auth != "Bearer k1" {
		t.Fatalf("expected the bearer key, got %q", auth)
	}
	if !strings.HasPrefix(ctype, "application/json") {
		t.Fatalf("expected a JSON content type, got %q", ctype)
	}
	if got.Query != "trim grass" || got.Model != "r3" || got.TopN != 2 {
		t.Fatalf("wrong request: %+v", got)
	}
	if len(got.Documents) != 3 || got.Documents[2] != "edge trimmer" {
		t.Fatalf("documents did not round-trip: %+v", got.Documents)
	}
	if len(order) != 2 || order[0] != 2 || order[1] != 0 {
		t.Fatalf("expected [2 0] after filtering and top_n, got %v", order)
	}
}

func TestRerankErrorsOnBadStatusAndGarbage(t *testing.T) {
	// a down or unhappy endpoint is an error, never a silent empty answer — the caller keeps its
	// recall order either way, but the distinction should stay visible to tests and logs
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL}
	if _, err := c.Rerank(context.Background(), "q", []string{"a", "b"}, 2); err == nil {
		t.Fatal("a 503 endpoint must be an error")
	}

	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"results":[{"index":7}]}`) // only out-of-range indices
	}))
	defer garbage.Close()
	c = &Client{URL: garbage.URL}
	if _, err := c.Rerank(context.Background(), "q", []string{"a", "b"}, 2); err == nil {
		t.Fatal("an answer with no usable indices must be an error")
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `not json`)
	}))
	defer broken.Close()
	c = &Client{URL: broken.URL}
	if _, err := c.Rerank(context.Background(), "q", []string{"a", "b"}, 2); err == nil {
		t.Fatal("a non-JSON body must be an error")
	}
}

func TestRerankNoopGuards(t *testing.T) {
	c := &Client{}
	if _, err := c.Rerank(context.Background(), "q", []string{"a"}, 1); err == nil {
		t.Fatal("no URL must be an error, not a mystery request to somewhere")
	}
	c = &Client{URL: "http://localhost:1/rerank"}
	if _, err := c.Rerank(context.Background(), "", []string{"a"}, 1); err == nil {
		t.Fatal("an empty query must be an error")
	}
	if _, err := c.Rerank(context.Background(), "q", nil, 1); err == nil {
		t.Fatal("no documents must be an error")
	}
	// top_n wider than the pool or unset: clamped to the pool, never a slice-out-of-range
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"results":[{"index":0},{"index":1}]}`)
	}))
	defer srv.Close()
	c = &Client{URL: srv.URL}
	order, err := c.Rerank(context.Background(), "q", []string{"a", "b"}, 99)
	if err != nil || len(order) != 2 {
		t.Fatalf("top_n past the pool must clamp, got %v (%v)", order, err)
	}
	order, err = c.Rerank(context.Background(), "q", []string{"a", "b"}, 0)
	if err != nil || len(order) != 2 {
		t.Fatalf("top_n=0 must mean all, got %v (%v)", order, err)
	}
}
