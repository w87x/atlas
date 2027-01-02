package rutracker

import (
	"strings"
	"testing"
)

func TestSimSearchPage(t *testing.T) {
	svc := &Service{}

	page := svc.simSearchPage(SearchQuery{Query: "the movie"})
	if page.Total != 4 || len(page.Results) != 4 {
		t.Fatalf("page = %+v, want 4 results", page)
	}
	for _, r := range page.Results {
		if !strings.Contains(r.Title, "the movie") {
			t.Fatalf("title %q does not echo the query", r.Title)
		}
	}
	if page.Results[0].Seeders < page.Results[3].Seeders {
		t.Fatal("results are not sorted by seeders")
	}

	// The client-side filters behave the way the real ones do.
	p2 := svc.simSearchPage(SearchQuery{Query: "x", MinSeeders: 100})
	if len(p2.Results) != 2 {
		t.Fatalf("min_seeders=100 answered %d results, want 2", len(p2.Results))
	}
	p3 := svc.simSearchPage(SearchQuery{Query: "x", Limit: 1})
	if len(p3.Results) != 1 {
		t.Fatalf("limit=1 answered %d results, want 1", len(p3.Results))
	}
}

func TestSimTorrent(t *testing.T) {
	// The staged .torrent is well-formed bencode: parseTorrent reads it the
	// way the real fetch path does.
	meta, err := parseTorrent(simTorrent(42000001))
	if err != nil {
		t.Fatalf("simTorrent does not parse: %v", err)
	}
	if meta.Name == "" {
		t.Fatal("torrent has no name")
	}
	if meta.Announce == "" {
		t.Fatal("torrent has no announce")
	}
}
