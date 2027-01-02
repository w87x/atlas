package tvmaze

import (
	"strings"
	"testing"
)

func TestSimGet(t *testing.T) {
	svc := &Service{}

	// Search echoes the query back.
	var shows []searchResult
	if err := svc.simGet("/search/shows?q=dark%20matter", &shows); err != nil {
		t.Fatal(err)
	}
	if len(shows) != 1 || shows[0].Show.ID != 12345 {
		t.Fatalf("search = %+v", shows)
	}
	if !strings.Contains(shows[0].Show.Name, "dark matter") {
		t.Fatalf("show name = %q, want the query echoed", shows[0].Show.Name)
	}

	// Episodes airdate into the future, so the schedule window has something.
	var eps []tvEpisode
	if err := svc.simGet("/shows/12345/episodes", &eps); err != nil {
		t.Fatal(err)
	}
	if len(eps) != 3 {
		t.Fatalf("episodes = %d, want 3", len(eps))
	}

	// The by-id fetch carries the next-episode embed.
	var sh tvShow
	if err := svc.simGet("/shows/12345?embed=nextepisode", &sh); err != nil {
		t.Fatal(err)
	}
	if sh.ID != 12345 {
		t.Fatalf("show id = %d", sh.ID)
	}
	if sh.Embedded.NextEpisode == nil {
		t.Fatal("show has no next episode")
	}
}
