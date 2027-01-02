package jackett

import (
	"context"
	"strings"
	"testing"

	"atlas/internal/settings"
)

func TestSimSearch(t *testing.T) {
	svc := &Service{}

	// Results echo the query, carry deterministic magnets, and honour the
	// limit and the seeder ordering.
	out := svc.simSearch(searchParams{query: "breaking bad", limit: 2})
	if len(out) != 2 {
		t.Fatalf("search answered %d results, want 2", len(out))
	}
	for _, r := range out {
		if !strings.Contains(r.Title, "breaking bad") {
			t.Fatalf("title %q does not echo the query", r.Title)
		}
		if !strings.HasPrefix(r.MagnetUri, "magnet:?xt=urn:btih:") {
			t.Fatalf("magnet = %q", r.MagnetUri)
		}
	}
	if out[0].Seeders < out[1].Seeders {
		t.Fatal("results are not sorted by seeders")
	}

	// min_seeders filters the way the real search does.
	out = svc.simSearch(searchParams{query: "x", minSeeders: 100})
	if len(out) != 2 {
		t.Fatalf("min_seeders=100 answered %d results, want 2", len(out))
	}

	// Deterministic: the same query answers the same hashes.
	a := svc.simSearch(searchParams{query: "same"})
	b := svc.simSearch(searchParams{query: "same"})
	if a[0].MagnetUri != b[0].MagnetUri {
		t.Fatal("magnets are not deterministic")
	}

	// Discover answers with two simulated trackers.
	trackers, err := svc.simDiscover(context.Background(), settings.Jackett{})
	if err != nil {
		t.Fatal(err)
	}
	if len(trackers) != 2 {
		t.Fatalf("discovered %d trackers, want 2", len(trackers))
	}
}
