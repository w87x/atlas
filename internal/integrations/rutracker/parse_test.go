package rutracker

import (
	"strings"
	"testing"
)

// parseSearchPage is pure, so the fixture here is a plain UTF-8 reader (the
// charset decode belongs to the client, tested in client_test.go).
func TestParseSearchPageRows(t *testing.T) {
	res, err := parseSearchPage(strings.NewReader(trackerHTML))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("want the 3 parseable rows (spacer and broken rows skipped), got %d", len(res))
	}
	// the href fallback row is the third parseable row
	if res[2].TopicID != 3003 || res[2].Title != "Старая раздача" {
		t.Fatalf("the viewtopic href fallback row was not parsed: %+v", res[2])
	}
	if res[0].State != "проверено" || res[0].Category != "Ubuntu" {
		t.Fatalf("state/category not extracted: %+v", res[0])
	}
}

func TestParseSearchPageTotal(t *testing.T) {
	page, err := parsePage(strings.NewReader(trackerHTML))
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasTotal || page.Total != 42 {
		t.Fatalf("want the site total 42, got %+v", page)
	}
}

// A page without the counter line reports no total, and a page without the
// results table parses to an empty result set — neither is an error, because
// a search with no hits looks exactly like this.
func TestParseSearchPageEmptyAndMissingTotal(t *testing.T) {
	page, err := parsePage(strings.NewReader(`<html><body><p class="med">Ничего не найдено</p></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Results) != 0 || page.HasTotal {
		t.Fatalf("want an empty page without a total, got %+v", page)
	}
}
