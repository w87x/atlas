package rss

import (
	"context"
	"strings"
	"testing"
)

func TestSimFetch(t *testing.T) {
	svc := &Service{Sim: true}
	ctx := context.Background()

	f, err := svc.fetchFeed(ctx, "https://news.example.com/feed.xml", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if f.Title == "" {
		t.Fatal("feed has no title")
	}
	if len(f.Items) != len(simArticleTitles) {
		t.Fatalf("feed has %d items, want %d", len(f.Items), len(simArticleTitles))
	}
	if !strings.Contains(f.Items[0].Title, "news.example.com") {
		t.Fatalf("item title = %q, want the feed host echoed", f.Items[0].Title)
	}
	for _, it := range f.Items {
		if it.GUID == "" || it.URL == "" || it.Published == nil {
			t.Fatalf("item %+v is missing a field", it)
		}
	}

	// GUIDs are stable: a second refresh dedupes exactly the way a real
	// unchanged feed would.
	f2, err := svc.fetchFeed(ctx, "https://news.example.com/feed.xml", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Items {
		if f.Items[i].GUID != f2.Items[i].GUID {
			t.Fatalf("guid %d drifted between refreshes", i)
		}
	}
}
