package opds

import (
	"fmt"
	"net/url"
	"strings"

	"atlas/internal/settings"
)

// The sim lane: a simulated atlas still browses a catalog — the feeds come
// from these fixtures instead. The root advertises two shelves and a search
// endpoint; every feed answers with book entries carrying acquisition links,
// so search, browse and the book detail all render the way the real catalog
// would (entryToBook, writeBookList and friends run for real).

// simBase is the catalog's address in the sim lane: the configured URL when
// there is one, a placeholder otherwise (the sim database is usually fresh).
func simBase(cfg settings.Opds) string {
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if base == "" {
		base = "https://catalog.sim.local"
	}
	return base
}

func (s *Service) simRoot(cfg settings.Opds) *rootFeed {
	base := simBase(cfg)
	return &rootFeed{
		title:    "Simulated Catalog",
		sections: []navSection{{Title: "Fiction", Path: base + "/fiction"}, {Title: "Non-Fiction", Path: base + "/nonfiction"}},
		// searchURL substitutes {searchTerms} and resolves the result against
		// the catalog; an absolute template keeps the sim routing one rule:
		// anything under /search is a search, anything under a shelf is a shelf.
		searchTemplate: base + "/search/{searchTerms}",
	}
}

func (s *Service) simFetch(cfg settings.Opds, rawURL string) *atomFeed {
	switch {
	case strings.Contains(rawURL, "/search"):
		q := ""
		if i := strings.Index(rawURL, "/search/"); i >= 0 {
			q, _ = url.QueryUnescape(rawURL[i+len("/search/"):])
		}
		if q == "" {
			q = "something"
		}
		return &atomFeed{Title: "Search results", Entries: simBooks(q, 4)}
	case strings.Contains(rawURL, "/nonfiction"):
		return &atomFeed{Title: "Non-Fiction", Entries: simBooks("Non-Fiction", 5)}
	case strings.Contains(rawURL, "/fiction"):
		return &atomFeed{Title: "Fiction", Entries: simBooks("Fiction", 5)}
	default: // a book's detail path: one entry, complete with its formats
		return &atomFeed{Title: "Book", Entries: simBooks("The Simulated Library", 1)}
	}
}

var simAuthors = []string{"Fixture Author", "A. Novelist", "Q. Simulated"}

// simBooks builds n book entries under a shelf or query label: titles, a
// rotating author, one summary, and epub+pdf acquisition links — enough for
// entryToBook to produce a full book and writeBookList a full listing.
func simBooks(label string, n int) []atomEntry {
	slug := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(label), " ", "-"))
	entries := make([]atomEntry, 0, n)
	for i := range n {
		entries = append(entries, atomEntry{
			Title:   fmt.Sprintf("%s, Vol. %d", label, i+1),
			Authors: []atomAuthor{{Name: simAuthors[i%len(simAuthors)]}},
			Summary: "A simulated book: the catalog answers from fixtures.",
			Links: []atomLink{
				{Rel: "http://opds-spec.org/acquisition", Type: "application/epub+zip", Href: fmt.Sprintf("https://catalog.sim.local/download/epub/%s/%d.epub", slug, i+1)},
				{Rel: "http://opds-spec.org/acquisition", Type: "application/pdf", Href: fmt.Sprintf("https://catalog.sim.local/download/pdf/%s/%d.pdf", slug, i+1)},
			},
			Categories: []atomCategory{{Term: "sim", Label: "Simulated"}},
		})
	}
	return entries
}
