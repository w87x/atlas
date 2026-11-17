package rss

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ── parsing ─────────────────────────────────────────────────────────────────

func TestParseFeedRSS(t *testing.T) {
	body := rssPayload("Tech News",
		"g1|First post|https://example.com/1|Sat, 14 Nov 2026 09:00:00 +0000",
		"g2|Second post|https://example.com/2|Sat, 14 Nov 2026 08:00:00 +0000",
	)
	out, err := parseFeed([]byte(body))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if out.Title != "Tech News" {
		t.Errorf("title = %q, want Tech News", out.Title)
	}
	if len(out.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(out.Items))
	}
	if out.Items[0].GUID != "g1" || out.Items[0].Title != "First post" || out.Items[0].URL != "https://example.com/1" {
		t.Errorf("first item = %+v", out.Items[0])
	}
	if out.Items[0].Published == nil || out.Items[0].Published.UTC().Format(time.RFC3339) != "2026-11-14T09:00:00Z" {
		t.Errorf("first published = %v, want 2026-11-14T09:00:00Z", out.Items[0].Published)
	}
}

// TestParseFeedBrokenRSS: entities and stray markup must not kill the parse,
// missing guids fall back to the link, and dc:date steps in for pubDate.
func TestParseFeedBrokenRSS(t *testing.T) {
	const broken = `<?xml version="1.0" encoding="ISO-8859-1"?>
<rss version="2.0">
<channel>
<title>Feed &amp; Stuff</title>
<description>the real world serves &nbsp;these</description>
<item>
<title>Post &lt;One&gt; &amp; more</title>
<link>http://example.com/1</link>
<guid></guid>
<pubDate>Tue, 11 Nov 2026 10:11:12 GMT</pubDate>
<description><![CDATA[<p>Hello <i>world</i> &amp; goodbye</p>]]></description>
</item>
<item>
<title>Dateless</title>
<description>only a dublin core date</description>
<dc:date>2026-11-12T08:00:00Z</dc:date>
</item>
</channel>
</rss>`
	out, err := parseFeed([]byte(broken))
	if err != nil {
		t.Fatalf("parseFeed on a broken feed: %v", err)
	}
	if out.Title != "Feed & Stuff" {
		t.Errorf("title = %q, want %q", out.Title, "Feed & Stuff")
	}
	if len(out.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(out.Items))
	}
	first := out.Items[0]
	if first.GUID != "http://example.com/1" {
		t.Errorf("guid fallback = %q, want the link", first.GUID)
	}
	if first.Title != "Post <One> & more" {
		t.Errorf("title = %q, want entity-decoded text", first.Title)
	}
	if first.Summary != "Hello world & goodbye" {
		t.Errorf("summary = %q, want stripped single-line text", first.Summary)
	}
	if first.Published == nil || first.Published.UTC().Format(time.RFC3339) != "2026-11-11T10:11:12Z" {
		t.Errorf("published = %v, want the pubDate in UTC", first.Published)
	}
	second := out.Items[1]
	if !strings.HasPrefix(second.GUID, "sha256:") {
		t.Errorf("guidless dateless item guid = %q, want a sha256: hash", second.GUID)
	}
	if second.Published == nil || second.Published.UTC().Format(time.RFC3339) != "2026-11-12T08:00:00Z" {
		t.Errorf("dc:date published = %v, want 2026-11-12T08:00:00Z", second.Published)
	}
}

func TestParseFeedAtom(t *testing.T) {
	const atom = `<?xml version="1.0"?>
<feed xmlns="http://www.w3.org/2005/Atom">
<title>Atom Life</title>
<entry>
<title>First Entry</title>
<id>tag:example.com,2026:1</id>
<link rel="alternate" href="http://example.com/1"/>
<link rel="self" href="http://example.com/feed"/>
<updated>2026-11-13T12:00:00Z</updated>
<summary type="html">&lt;p&gt;Some &lt;b&gt;text&lt;/b&gt;&lt;/p&gt;</summary>
</entry>
<entry>
<title>Content Only</title>
<id>tag:example.com,2026:2</id>
<link href="http://example.com/2"/>
<published>2026-11-14T09:30:00Z</published>
<content type="html">&lt;p&gt;Longer body&lt;/p&gt;</content>
</entry>
</feed>`
	out, err := parseFeed([]byte(atom))
	if err != nil {
		t.Fatalf("parseFeed atom: %v", err)
	}
	if out.Title != "Atom Life" {
		t.Errorf("title = %q", out.Title)
	}
	if len(out.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(out.Items))
	}
	if out.Items[0].GUID != "tag:example.com,2026:1" {
		t.Errorf("atom guid = %q, want the id", out.Items[0].GUID)
	}
	if out.Items[0].URL != "http://example.com/1" {
		t.Errorf("atom link = %q, want the alternate rel", out.Items[0].URL)
	}
	// no <published> → <updated> stands in
	if out.Items[0].Published == nil || out.Items[0].Published.UTC().Format(time.RFC3339) != "2026-11-13T12:00:00Z" {
		t.Errorf("atom updated = %v, want 2026-11-13T12:00:00Z", out.Items[0].Published)
	}
	if out.Items[0].Summary != "Some text" {
		t.Errorf("atom summary = %q", out.Items[0].Summary)
	}
	// no <summary> → <content> stands in
	if out.Items[1].Summary != "Longer body" {
		t.Errorf("atom content summary = %q", out.Items[1].Summary)
	}
}

// TestParseFeedRDF: RSS 1.0 puts items next to the channel, not inside it.
func TestParseFeedRDF(t *testing.T) {
	const rdf = `<?xml version="1.0"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/" xmlns:dc="http://purl.org/dc/elements/1.1/">
<channel rdf:about="http://example.com">
<title>RDF News</title>
<items><rdf:Seq><rdf:li resource="http://example.com/1"/></rdf:Seq></items>
</channel>
<item rdf:about="http://example.com/1">
<title>RDF Item</title>
<link>http://example.com/1</link>
<dc:date>2026-11-15T07:00:00Z</dc:date>
<description>rdf body</description>
</item>
</rdf:RDF>`
	out, err := parseFeed([]byte(rdf))
	if err != nil {
		t.Fatalf("parseFeed rdf: %v", err)
	}
	if out.Title != "RDF News" {
		t.Errorf("title = %q", out.Title)
	}
	if len(out.Items) != 1 {
		t.Fatalf("items = %d, want the channel-sibling item", len(out.Items))
	}
	if out.Items[0].GUID != "http://example.com/1" {
		t.Errorf("guid = %q, want the link fallback", out.Items[0].GUID)
	}
	if out.Items[0].Published == nil || out.Items[0].Published.UTC().Format(time.RFC3339) != "2026-11-15T07:00:00Z" {
		t.Errorf("published = %v, want the dc:date", out.Items[0].Published)
	}
}

func TestParseFeedRejectsNonFeed(t *testing.T) {
	if _, err := parseFeed([]byte(`<html><body>not a feed</body></html>`)); err == nil ||
		!strings.Contains(err.Error(), "unrecognised feed format") {
		t.Errorf("err = %v, want the unrecognised-format error", err)
	}
	if _, err := parseFeed([]byte("just some text")); err == nil ||
		!strings.Contains(err.Error(), "not a valid feed") {
		t.Errorf("err = %v, want the not-a-feed error", err)
	}
}

// ── guid fallback ───────────────────────────────────────────────────────────

func TestItemGUIDFallback(t *testing.T) {
	if got := itemGUID(" g ", "", "t", "d"); got != "g" {
		t.Errorf("guid = %q, want the trimmed guid", got)
	}
	if got := itemGUID("", " http://l ", "t", "d"); got != "http://l" {
		t.Errorf("guid = %q, want the trimmed link", got)
	}
	h1 := itemGUID("", "", "Title", "2026-01-01")
	h2 := itemGUID("", "", "Title", "2026-01-01")
	if h1 != h2 || !strings.HasPrefix(h1, "sha256:") {
		t.Errorf("hash guid = %q vs %q, want a stable sha256: hash", h1, h2)
	}
	if h3 := itemGUID("", "", "Other", "2026-01-01"); h3 == h1 {
		t.Errorf("different content must hash differently: %q", h3)
	}
}

// ── helpers ────────────────────────────────────────────────────────────────

func TestParseDate(t *testing.T) {
	cases := map[string]string{
		"Mon, 02 Jan 2006 15:04:05 -0700": "2006-01-02T22:04:05Z",
		"Tue, 11 Nov 2026 10:11:12 GMT":   "2026-11-11T10:11:12Z",
		"2026-11-16T10:00:00Z":            "2026-11-16T10:00:00Z",
		"2026-11-16":                      "2026-11-16T00:00:00Z",
	}
	for in, want := range cases {
		got := parseDate(in)
		if got == nil || got.UTC().Format(time.RFC3339) != want {
			t.Errorf("parseDate(%q) = %v, want %s", in, got, want)
		}
	}
	if parseDate("") != nil {
		t.Error("parseDate(\"\") must be nil, not a zero time")
	}
	if parseDate("next tuesday") != nil {
		t.Error("parseDate on junk must be nil")
	}
}

func TestStripHTML(t *testing.T) {
	if got := stripHTML("<p>a<b>b</b>c &amp; d</p>\n more "); got != "abc & d more" {
		t.Errorf("stripHTML = %q, want single-line plain text", got)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("abc", 5); got != "abc" {
		t.Errorf("truncate short = %q", got)
	}
	if got := truncate("abcdef", 3); got != "abc…" {
		t.Errorf("truncate long = %q", got)
	}
	if got := truncate("транслировать", 5); got != "транс…" {
		t.Errorf("truncate must count runes, got %q", got)
	}
}

// ── fetching ────────────────────────────────────────────────────────────────

func TestFetchFeedHeadersAndNotModified(t *testing.T) {
	var gotUA, gotAccept, gotINM string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA, gotAccept, gotINM = r.Header.Get("User-Agent"), r.Header.Get("Accept"), r.Header.Get("If-None-Match")
		if gotINM == `"v1"` {
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprint(w, rssPayload("Header Test"))
	}))
	t.Cleanup(srv.Close)

	s := &Service{}
	ctx := context.Background()
	out, err := s.fetchFeed(ctx, srv.URL, "", "", true)
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if out.Title != "Header Test" {
		t.Errorf("title = %q", out.Title)
	}
	if gotUA != "Mozilla/5.0 (assistant feed reader)" || !strings.Contains(gotAccept, "application/atom+xml") {
		t.Errorf("user-agent = %q, accept = %q, want the house feed-reader headers", gotUA, gotAccept)
	}
	out, err = s.fetchFeed(ctx, srv.URL, `"v1"`, "", true)
	if err != nil {
		t.Fatalf("conditional fetch: %v", err)
	}
	if !out.NotModified {
		t.Error("a 304 must surface as NotModified, not as a parsed empty feed")
	}
	if out.Items != nil {
		t.Error("a 304 carries no items")
	}
}

func TestFetchFeedNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	if _, err := (&Service{}).fetchFeed(context.Background(), srv.URL, "", "", true); err == nil ||
		!strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("err = %v, want HTTP 404", err)
	}
}

func TestFetchFeedRefusesPrivate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	_, err := (&Service{}).fetchFeed(context.Background(), srv.URL, "", "", false)
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("err = %v, want netguard's refusal of the loopback address", err)
	}
}
