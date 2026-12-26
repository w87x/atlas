package rutracker

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// Result is one row of the tracker search table.
type Result struct {
	TopicID    int64
	Title      string
	Category   string
	State      string // e.g. проверено (approved)
	Size       int64
	Seeders    int
	Leechers   int
	Downloads  int
	Registered int64 // unix seconds
}

// searchPage is one parsed tracker.php reply: the rows plus the site total,
// which the tool reports so the model knows how much was trimmed by the limit.
type searchPage struct {
	Results  []Result
	Total    int
	HasTotal bool
}

// sortKey normalizes a sort name; anything unknown falls back to seeds,
// the ordering the tracker is most useful in.
func sortKey(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "date", "size", "downloads", "title":
		return strings.ToLower(strings.TrimSpace(s))
	}
	return "seeds"
}

// parseSearchPage parses one tracker.php reply into results. It is pure
// (reader in, structs out) so tests exercise it with fixtures alone.
func parseSearchPage(r io.Reader) ([]Result, error) {
	page, err := parsePage(r)
	if err != nil {
		return nil, err
	}
	return page.Results, nil
}

// parsePage parses the results table and the total count. Tolerance is the
// point: rows without a topic id (spacer rows, approval banners, group
// headers) are skipped rather than failing the page — one odd row must not
// lose every other result.
func parsePage(r io.Reader) (searchPage, error) {
	var page searchPage
	doc, err := html.Parse(r)
	if err != nil {
		return page, fmt.Errorf("parsing search page: %w", err)
	}
	if tbl := findNode(doc, isTorrentTable); tbl != nil {
		for _, tr := range collectRows(tbl) {
			if res, ok := parseRow(tr); ok {
				page.Results = append(page.Results, res)
			}
		}
	}
	page.Total, page.HasTotal = findTotal(doc)
	return page, nil
}

// isTorrentTable matches the results table by its stable id.
func isTorrentTable(n *html.Node) bool {
	return n.Type == html.ElementNode && n.Data == "table" && attrVal(n, "id") == "tor-tbl"
}

// findNode returns the first node matching pred in document order.
func findNode(n *html.Node, pred func(*html.Node) bool) *html.Node {
	if pred(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findNode(c, pred); found != nil {
			return found
		}
	}
	return nil
}

// collectRows lists the tr elements of the table that are not nested inside
// another tr (a nested row belongs to a layout table inside a cell, and its
// columns would be misread as the outer row).
func collectRows(tbl *html.Node) []*html.Node {
	var rows []*html.Node
	var walk func(n *html.Node, inRow bool)
	walk = func(n *html.Node, inRow bool) {
		if n.Type == html.ElementNode && n.Data == "tr" {
			if inRow {
				return
			}
			rows = append(rows, n)
			inRow = true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inRow)
		}
	}
	walk(tbl, false)
	return rows
}

// parseRow reads one torrent row. The cell layout is fixed by the site:
// td[0] carries the state in its title attribute, td[1] the category anchor,
// td[2] the title anchor, td[4] the size in data-ts_text, td[5..7] seeders,
// leechers and downloads, td[8] the registered timestamp in data-ts_text.
func parseRow(tr *html.Node) (Result, bool) {
	var tds []*html.Node
	for c := tr.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == "td" {
			tds = append(tds, c)
		}
	}
	if len(tds) < 9 {
		return Result{}, false
	}
	id := topicID(tds[2])
	title := collapseSpace(allText(tds[2]))
	if id == 0 || title == "" {
		return Result{}, false
	}
	return Result{
		TopicID:    id,
		Title:      title,
		State:      collapseSpace(attrVal(tds[0], "title")),
		Category:   collapseSpace(anchorText(tds[1])),
		Size:       attrInt(tds[4], "data-ts_text"),
		Seeders:    int(textInt(tds[5])),
		Leechers:   int(textInt(tds[6])),
		Downloads:  int(textInt(tds[7])),
		Registered: attrInt(tds[8], "data-ts_text"),
	}, true
}

// topicHrefRe finds the topic id inside a viewtopic link.
var topicHrefRe = regexp.MustCompile(`viewtopic\.php\?t=(\d+)`)

// topicID reads the topic id of the title cell: the data-topic_id attribute
// when present, otherwise the t= parameter of the viewtopic link.
func topicID(td *html.Node) int64 {
	var found int64
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if found != 0 {
			return
		}
		if n.Type == html.ElementNode && n.Data == "a" {
			if v := parseDigits(attrVal(n, "data-topic_id")); v != 0 {
				found = v
				return
			}
			if m := topicHrefRe.FindStringSubmatch(attrVal(n, "href")); m != nil {
				found = parseDigits(m[1])
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(td)
	return found
}

// anchorText returns the text of the first anchor in the cell, or the whole
// cell text when there is no anchor.
func anchorText(n *html.Node) string {
	if a := findNode(n, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "a" }); a != nil {
		return allText(a)
	}
	return allText(n)
}

// attrVal returns one attribute, or "".
func attrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// attrInt reads a numeric attribute.
func attrInt(n *html.Node, key string) int64 {
	return parseDigits(attrVal(n, key))
}

// textInt reads the digits out of a cell (the site formats numbers with
// non-breaking spaces, so stray characters are simply dropped).
func textInt(n *html.Node) int64 {
	return parseDigits(allText(n))
}

// parseDigits keeps only the digit characters and parses them; a string with
// no digits is 0.
func parseDigits(s string) int64 {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return 0
	}
	v, err := strconv.ParseInt(b.String(), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// allText aggregates the text of a subtree.
func allText(n *html.Node) string {
	var b strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// collapseSpace trims a rendered cell to single-spaced text, folding the
// newlines the HTML walker inserts between elements.
func collapseSpace(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '\u00a0':
			space = b.Len() > 0
		default:
			if space {
				b.WriteByte(' ')
				space = false
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// totalRe matches the result counter line, e.g. "Результатов поиска: 42".
var totalRe = regexp.MustCompile(`Результатов поиска:\s*([\d\x{00a0} ]*)`)

// findTotal reads the result count from the p.med line. A page without the
// line simply reports no total.
func findTotal(doc *html.Node) (int, bool) {
	var found int
	var walk func(n *html.Node) bool
	walk = func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "p" && strings.Contains(attrVal(n, "class"), "med") {
			if m := totalRe.FindStringSubmatch(allText(n)); m != nil {
				if v := parseDigits(m[1]); v > 0 {
					found = int(v)
					return true
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if walk(c) {
				return true
			}
		}
		return false
	}
	if walk(doc) {
		return found, true
	}
	return 0, false
}
