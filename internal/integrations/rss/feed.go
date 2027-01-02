package rss

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"atlas/internal/netguard"
)

// One feed fetch is bounded the same way the one-shot rss_read tool bounds a
// read: at most 10 MB of body, 30 seconds end to end.
const (
	maxFeedBytes = 10 << 20
	fetchTimeout = 30 * time.Second
)

// parsedFeed is the outcome of one fetch: either the feed's items, or — via
// NotModified — the statement that the stored validators still hold and
// nothing new exists.
type parsedFeed struct {
	Title        string
	ETag         string
	LastModified string
	NotModified  bool
	Items        []parsedItem
}

type parsedItem struct {
	GUID      string
	Title     string
	URL       string
	Published *time.Time
	Summary   string
}

// fetchFeed GETs a feed under the app's web-tool guards — private addresses
// are refused unless allowPrivate, redirects are re-checked, the body read is
// capped — and sends the validators stored from the previous fetch as
// If-None-Match / If-Modified-Since, so an unchanged feed costs one 304
// instead of a full re-download and re-parse.
func (s *Service) fetchFeed(ctx context.Context, feedURL, etag, lastModified string, allowPrivate bool) (*parsedFeed, error) {
	if s.Sim { // the sim lane: fixtures instead of the network
		return s.simFetch(feedURL), nil
	}
	if !allowPrivate {
		if err := netguard.CheckURL(ctx, feedURL); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid feed URL: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (atlas feed reader)")
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, */*")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}

	resp, err := netguard.Client(allowPrivate, fetchTimeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		// A 304 may or may not echo its validators; the DB keeps the old
		// ones when the response carries none (see refreshOne).
		return &parsedFeed{
			ETag:         resp.Header.Get("ETag"),
			LastModified: resp.Header.Get("Last-Modified"),
			NotModified:  true,
		}, nil
	case http.StatusOK:
	default:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes))
	if err != nil {
		return nil, fmt.Errorf("reading the feed body: %w", err)
	}
	out, err := parseFeed(body)
	if err != nil {
		return nil, err
	}
	out.ETag = resp.Header.Get("ETag")
	out.LastModified = resp.Header.Get("Last-Modified")
	return out, nil
}

// feedDoc carries every shape a feed body may take: RSS 2.0 (items inside
// <channel>), RDF / RSS 1.0 (items next to <channel>) and Atom (<entry>).
// Fields accept each other's tags wherever real-world feeds mix them.
type feedDoc struct {
	XMLName xml.Name
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
	RootItems []rssItem   `xml:"item"` // RDF sibling items
	Title     string      `xml:"title"`
	Entries   []atomEntry `xml:"entry"`
}

type rssItem struct {
	Title   string  `xml:"title"`
	Link    string  `xml:"link"`
	GUID    xmlGUID `xml:"guid"`
	PubDate string  `xml:"pubDate"`
	Date    string  `xml:"date"`    // dc:date
	Summary string  `xml:"summary"` // RSS <summary> as a description stand-in
	Desc    string  `xml:"description"`
}

// xmlGUID reads both <guid>text</guid> and attribute-only GUIDs; the chardata
// is what survives.
type xmlGUID struct {
	Value string `xml:",chardata"`
}

type atomEntry struct {
	Title     string    `xml:"title"`
	ID        string    `xml:"id"`
	Links     []xmlLink `xml:"link"`
	Published string    `xml:"published"`
	Updated   string    `xml:"updated"`
	Summary   string    `xml:"summary"`
	Content   string    `xml:"content"`
}

type xmlLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

// parseFeed decodes a feed body tolerantly: real-world feeds ship unclosed
// tags, stray HTML entities and mixed namespaces, so the decoder is
// non-strict, resolves HTML entities and passes unknown charsets through.
// (There is deliberately no xml.HTMLAutoClose: its void-element list makes
// <link> self-close, which would eat every RSS item's link. Non-strict mode
// already survives unclosed inline tags inside descriptions.) The root
// element decides the format; anything that is not RSS, RDF or Atom is
// rejected rather than misread.
func parseFeed(body []byte) (*parsedFeed, error) {
	var doc feedDoc
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) { return input, nil }
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("not a valid feed: %w", err)
	}

	out := &parsedFeed{}
	switch doc.XMLName.Local {
	case "feed": // Atom
		out.Title = strings.TrimSpace(doc.Title)
		for _, e := range doc.Entries {
			link := ""
			for _, l := range e.Links {
				if l.Rel == "alternate" || l.Rel == "" {
					link = l.Href
					break
				}
			}
			rawText := e.Summary
			if rawText == "" {
				rawText = e.Content
			}
			dateStr := e.Published
			if dateStr == "" {
				dateStr = e.Updated
			}
			out.Items = append(out.Items, parsedItem{
				GUID:      itemGUID(e.ID, link, e.Title, dateStr),
				Title:     strings.TrimSpace(e.Title),
				URL:       link,
				Published: parseDate(dateStr),
				Summary:   truncate(stripHTML(rawText), summaryMaxRunes),
			})
		}
	case "rss", "RDF", "rdf":
		out.Title = strings.TrimSpace(doc.Channel.Title)
		items := append(append([]rssItem(nil), doc.Channel.Items...), doc.RootItems...)
		for _, it := range items {
			rawText := it.Desc
			if rawText == "" {
				rawText = it.Summary
			}
			dateStr := it.PubDate
			if dateStr == "" {
				dateStr = it.Date
			}
			out.Items = append(out.Items, parsedItem{
				GUID:      itemGUID(it.GUID.Value, it.Link, it.Title, dateStr),
				Title:     strings.TrimSpace(it.Title),
				URL:       strings.TrimSpace(it.Link),
				Published: parseDate(dateStr),
				Summary:   truncate(stripHTML(rawText), summaryMaxRunes),
			})
		}
	default:
		return nil, fmt.Errorf("unrecognised feed format <%s>", doc.XMLName.Local)
	}
	return out, nil
}

// summaryMaxRunes is the one-line budget for an item's summary in reports.
const summaryMaxRunes = 500

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// stripHTML reduces a rich item body to single-line plain text: tags go,
// entities — which CDATA content carries literally — are unescaped, and any
// leftover whitespace (including the &nbsp;s real feeds love) collapses, so
// an item's summary cannot break the one-item-per-block report format.
func stripHTML(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(htmlTagRe.ReplaceAllString(s, ""))), " ")
}

// truncate caps s at maxRunes, marking the cut with an ellipsis.
func truncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}

// dateFmts covers the formats feeds actually emit, from RFC-1123 pubDates to
// bare ISO dates; unparseable dates (and empty ones) leave Published nil,
// sorted after dated items rather than dropped.
var dateFmts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC3339,
	"Mon, 02 Jan 2006 15:04:05 -0700",
	"Mon, 02 Jan 2006 15:04:05 MST",
	"02 Jan 2006 15:04:05 -0700",
	"02 Jan 2006 15:04:05 MST",
	"2006-01-02T15:04:05-07:00",
	"2006-01-02T15:04:05Z",
	"2006-01-02",
}

func parseDate(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range dateFmts {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

// itemGUID picks the stable identity for an item: the feed's own GUID (or the
// Atom id), else its link, else a hash of title and date. The fallback is what
// keeps id-less feeds from re-announcing the same item on every refresh or
// double-inserting within one.
func itemGUID(guid, link, title, pubDate string) string {
	if g := strings.TrimSpace(guid); g != "" {
		return g
	}
	if l := strings.TrimSpace(link); l != "" {
		return l
	}
	h := sha256.Sum256([]byte(title + "\x00" + pubDate))
	return fmt.Sprintf("sha256:%x", h[:8])
}
