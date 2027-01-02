package opds

import (
	"strings"
	"testing"

	"atlas/internal/settings"
)

func TestSimCatalog(t *testing.T) {
	svc := &Service{}
	cfg := settings.Opds{URL: "https://cat.example.com/opds"}

	// The root advertises two shelves and a search endpoint.
	root := svc.simRoot(cfg)
	if root.title == "" {
		t.Fatal("root has no title")
	}
	if len(root.sections) != 2 {
		t.Fatalf("root has %d sections, want 2", len(root.sections))
	}
	if !strings.HasSuffix(root.sections[0].Path, "/fiction") {
		t.Fatalf("first section path = %q, want under /fiction", root.sections[0].Path)
	}
	if !strings.Contains(root.searchTemplate, "{searchTerms}") {
		t.Fatalf("search template = %q, want a {searchTerms} placeholder", root.searchTemplate)
	}

	// Search echoes the query back.
	f := svc.simFetch(cfg, "https://cat.example.com/opds/search/breaking+bad")
	if len(f.Entries) != 4 {
		t.Fatalf("search answered %d entries, want 4", len(f.Entries))
	}
	if !strings.Contains(f.Entries[0].Title, "breaking bad") {
		t.Fatalf("search entry title = %q, want the query echoed", f.Entries[0].Title)
	}

	// Shelves answer with their own counts; anything else is a book detail.
	if got := len(svc.simFetch(cfg, "https://cat.example.com/opds/fiction").Entries); got != 5 {
		t.Fatalf("fiction shelf answered %d entries, want 5", got)
	}
	if got := len(svc.simFetch(cfg, "https://cat.example.com/opds/nonfiction").Entries); got != 5 {
		t.Fatalf("nonfiction shelf answered %d entries, want 5", got)
	}
	if got := len(svc.simFetch(cfg, "https://cat.example.com/opds/download/epub/x/1.epub").Entries); got != 1 {
		t.Fatalf("detail answered %d entries, want 1", got)
	}

	// The entries render the way entryToBook would produce them: authors,
	// acquisition links in both formats, a genre.
	b := entryToBook(f.Entries[0], "https://cat.example.com")
	if len(b.Authors) == 0 || b.Authors[0] != "Fixture Author" {
		t.Fatalf("book authors = %v", b.Authors)
	}
	if len(b.Download) != 2 {
		t.Fatalf("book has %d download formats, want 2", len(b.Download))
	}
	if len(b.Genres) == 0 {
		t.Fatal("book has no genres")
	}
}
