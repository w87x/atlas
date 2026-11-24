package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

// ArchiveCapture retains provenance even when the archived page is no longer live.
type ArchiveCapture struct {
	Source      string `json:"source"`
	OriginalURL string `json:"original_url"`
	ArchiveURL  string `json:"archive_url"`
	Timestamp   string `json:"timestamp"`
	Status      string `json:"status,omitempty"`
	Title       string `json:"title,omitempty"`
	Snippet     string `json:"snippet,omitempty"`
	Collection  string `json:"collection,omitempty"`
	crawl       crawlRecord
}

type ArchiveQuery struct {
	URL, Query, Source, From, To, Collection string
	Prefix                                   bool
	Limit                                    int
}

func (f *Fetcher) arquivoBase() string {
	if f.ArquivoBase != "" {
		return strings.TrimRight(f.ArquivoBase, "/")
	}
	return "https://arquivo.pt"
}
func (f *Fetcher) waybackBase() string {
	if f.ArchiveBase != "" {
		return strings.TrimRight(f.ArchiveBase, "/")
	}
	return "https://web.archive.org"
}

// publicArchiveTarget prevents accidentally sending private URLs or credentials to third parties,
// even when the user has enabled private-network fetching. Tests may use local mock archives.
func (f *Fetcher) publicArchiveTarget(ctx context.Context, raw string) (*url.URL, error) {
	u, err := checkURL(raw)
	if err != nil {
		return nil, err
	}
	if u.User != nil {
		return nil, errors.New("archive lookup refuses URLs containing credentials")
	}
	for key := range u.Query() {
		k := strings.ToLower(key)
		for _, secret := range []string{"token", "password", "passwd", "secret", "api_key", "apikey", "access_key", "auth", "session", "signature", "credential"} {
			if strings.Contains(k, secret) {
				return nil, errors.New("archive lookup refuses URLs with credential-like query parameters")
			}
		}
	}
	if f.AllowPrivate && f.ArchiveBase != "" {
		return u, nil
	}
	if _, private := netguard.PrivateInText(u.Hostname()); private {
		return nil, errors.New("archive lookup refuses private addresses")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && netguard.Private(ip) {
		return nil, errors.New("archive lookup refuses private addresses")
	}
	if err := netguard.CheckURL(ctx, raw); err != nil && !isHostNotFound(err) {
		return nil, err
	}
	return u, nil
}

func archiveDate(s string) (string, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if s == "" {
		return "", nil
	}
	if len(s) != 4 && len(s) != 8 && len(s) != 14 {
		return "", errors.New("date must be YYYY, YYYY-MM-DD, YYYYMMDD or YYYYMMDDhhmmss")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", errors.New("invalid archive date")
		}
	}
	layout := map[int]string{4: "2006", 8: "20060102", 14: "20060102150405"}[len(s)]
	if _, err := time.Parse(layout, s); err != nil {
		return "", fmt.Errorf("invalid archive date: %w", err)
	}
	return s, nil
}
func archiveEnd(s string) string {
	if len(s) == 4 {
		return s + "1231235959"
	}
	if len(s) == 8 {
		return s + "235959"
	}
	return s
}
func (f *Fetcher) archiveGet(ctx context.Context, raw string) ([]byte, error) {
	cfg := settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{})
	u, err := checkURL(raw)
	if err != nil {
		return nil, err
	}
	if !f.allowPrivate(cfg) {
		if err = netguard.CheckURL(ctx, u.String()); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent(cfg))
	client := archiveClient(f.allowPrivate(cfg), u, 20*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("archive HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return b, err
}

// SearchArchive searches the Wayback URL index or Arquivo's URL/full-text index.
func (f *Fetcher) SearchArchive(ctx context.Context, q ArchiveQuery) ([]ArchiveCapture, error) {
	if (q.URL == "") == (q.Query == "") {
		return nil, errors.New("supply exactly one of url or query")
	}
	if q.URL != "" {
		if _, err := f.publicArchiveTarget(ctx, q.URL); err != nil {
			return nil, err
		}
	}
	from, err := archiveDate(q.From)
	if err != nil {
		return nil, err
	}
	to, err := archiveDate(q.To)
	if err != nil {
		return nil, err
	}
	if to != "" {
		to = archiveEnd(to)
	}
	if from != "" && to != "" && from > to {
		return nil, errors.New("archive start date is after end date")
	}
	if q.Collection != "" && q.Source != "commoncrawl" {
		return nil, errors.New("collection applies only to Common Crawl")
	}
	if q.Limit <= 0 || q.Limit > 100 {
		q.Limit = 20
	}
	source := q.Source
	if source == "" {
		if q.Query != "" {
			source = "arquivo"
		} else {
			source = "wayback"
		}
	}
	v := url.Values{}
	switch source {
	case "wayback":
		if q.Query != "" {
			return nil, errors.New("Wayback searches URLs, not full text; use arquivo")
		}
		v.Set("url", q.URL)
		v.Set("output", "json")
		v.Set("fl", "timestamp,original,statuscode")
		v.Set("filter", "statuscode:200")
		v.Set("limit", strconv.Itoa(q.Limit))
		if q.Prefix {
			v.Set("matchType", "prefix")
		}
		if from != "" {
			v.Set("from", from)
		}
		if to != "" {
			v.Set("to", to)
		}
		b, err := f.archiveGet(ctx, f.waybackBase()+"/cdx/search/cdx?"+v.Encode())
		if err != nil || len(b) == 0 {
			return nil, err
		}
		var rows [][]string
		if err = json.Unmarshal(b, &rows); err != nil {
			return nil, fmt.Errorf("Wayback index: %w", err)
		}
		out := []ArchiveCapture{}
		for _, row := range rows {
			if len(row) < 3 || row[0] == "timestamp" {
				continue
			}
			if _, err := archiveDate(row[0]); err != nil || len(row[0]) != 14 {
				continue
			}
			out = append(out, ArchiveCapture{Source: source, Timestamp: row[0], OriginalURL: row[1], Status: row[2], ArchiveURL: f.waybackBase() + "/web/" + row[0] + "/" + row[1]})
		}
		return out, nil
	case "commoncrawl":
		if q.Query != "" || q.Prefix {
			return nil, errors.New("Common Crawl supports exact URL lookups only")
		}
		return f.crawlSearch(ctx, q.URL, from, to, "", q.Collection, q.Limit)
	case "arquivo":
		if q.Prefix {
			return nil, errors.New("prefix URL search is supported by Wayback only")
		}
		if q.URL != "" {
			v.Set("versionHistory", q.URL)
		} else {
			v.Set("q", q.Query)
		}
		v.Set("maxItems", strconv.Itoa(q.Limit))
		if from != "" {
			v.Set("from", from)
		}
		if to != "" {
			v.Set("to", to)
		}
		b, err := f.archiveGet(ctx, f.arquivoBase()+"/textsearch?"+v.Encode())
		if err != nil || len(b) == 0 {
			return nil, err
		}
		var result struct {
			Items []struct {
				Title     string `json:"title"`
				Original  string `json:"originalURL"`
				Timestamp string `json:"tstamp"`
				Snippet   string `json:"snippet"`
				Status    int    `json:"statusCode"`
			} `json:"response_items"`
		}
		if err = json.Unmarshal(b, &result); err != nil {
			return nil, fmt.Errorf("Arquivo search: %w", err)
		}
		out := []ArchiveCapture{}
		for _, it := range result.Items {
			if _, err := archiveDate(it.Timestamp); err != nil || len(it.Timestamp) != 14 {
				continue
			}
			if _, err := checkURL(it.Original); err != nil {
				continue
			}
			out = append(out, ArchiveCapture{Source: source, OriginalURL: it.Original, Timestamp: it.Timestamp, ArchiveURL: f.arquivoBase() + "/noFrame/replay/" + it.Timestamp + "/" + it.Original, Status: strconv.Itoa(it.Status), Title: it.Title, Snippet: it.Snippet})
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown archive source %q", source)
	}
}

// FetchArchive selects a snapshot via the index, then reads only from the archive host.
func (f *Fetcher) FetchArchive(ctx context.Context, raw, source, date, timestamp string) (*Page, error) {
	return f.FetchArchiveCollection(ctx, raw, source, date, timestamp, "")
}
func (f *Fetcher) FetchArchiveCollection(ctx context.Context, raw, source, date, timestamp, collection string) (*Page, error) {
	u, err := f.publicArchiveTarget(ctx, raw)
	if err != nil {
		return nil, err
	}
	if source == "" {
		source = "wayback"
	}
	if source != "wayback" && source != "arquivo" && source != "commoncrawl" {
		return nil, fmt.Errorf("unknown archive source %q", source)
	}
	date, err = archiveDate(date)
	if err != nil {
		return nil, err
	}
	timestamp, err = archiveDate(timestamp)
	if err != nil {
		return nil, err
	}
	if timestamp != "" && len(timestamp) != 14 {
		return nil, errors.New("snapshot timestamp must have 14 digits")
	}
	if date != "" && timestamp != "" {
		return nil, errors.New("choose either date or timestamp")
	}
	if source == "commoncrawl" {
		return f.fetchCrawl(ctx, u.String(), date, timestamp, collection)
	}
	if collection != "" {
		return nil, errors.New("archive_collection applies only to Common Crawl")
	}
	var capture ArchiveCapture
	if timestamp != "" {
		capture = ArchiveCapture{Source: source, OriginalURL: u.String(), Timestamp: timestamp}
	} else if source == "wayback" {
		v := url.Values{"url": {u.String()}, "output": {"json"}, "fl": {"timestamp,original,statuscode"}, "filter": {"statuscode:200"}, "limit": {"-1"}}
		if date != "" {
			v.Set("closest", date)
			v.Set("limit", "1")
		}
		b, e := f.archiveGet(ctx, f.waybackBase()+"/cdx/search/cdx?"+v.Encode())
		if e != nil {
			return nil, e
		}
		var rows [][]string
		if len(b) > 0 {
			if e = json.Unmarshal(b, &rows); e != nil {
				return nil, e
			}
		}
		for _, row := range rows {
			if len(row) >= 3 && row[0] != "timestamp" {
				capture = ArchiveCapture{Source: source, Timestamp: row[0], OriginalURL: row[1], Status: row[2]}
				break
			}
		}
	} else if source == "arquivo" {
		// Arquivo returns newest first. For nearest dates request the closest earlier and later
		// candidates separately; the latter is paged to avoid silently picking a non-nearest result.
		caps, e := f.arquivoNearest(ctx, u.String(), date)
		if e != nil {
			return nil, e
		}
		if len(caps) > 0 {
			capture = caps[0]
		}
	} else {
		return nil, fmt.Errorf("unknown archive source %q", source)
	}
	if len(capture.Timestamp) != 14 {
		return nil, errors.New("no archived capture found")
	}
	if _, err = archiveDate(capture.Timestamp); err != nil {
		return nil, err
	}
	base, path := f.waybackBase(), "/web/"
	if source == "arquivo" {
		base, path = f.arquivoBase(), "/noFrame/replay/"
	}
	target := base + path + capture.Timestamp + "/" + capture.OriginalURL
	cfg := settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{})
	au, err := checkURL(target)
	if err != nil {
		return nil, err
	}
	if !f.allowPrivate(cfg) {
		if err = netguard.CheckURL(ctx, au.String()); err != nil {
			return nil, err
		}
	}
	p, err := f.archiveHTTP(ctx, au, cfg)
	if err != nil {
		return nil, err
	}
	final, err := url.Parse(p.FinalURL)
	if err != nil || !sameAuthority(final, au) {
		return nil, errors.New("archive redirected outside its host")
	}
	if p.Status/100 != 2 || p.Body == "" || looksLikeChallenge(p.Body) {
		return nil, fmt.Errorf("archive snapshot unavailable (HTTP %d)", p.Status)
	}
	if actual := archiveTimestamp(p.FinalURL); actual != "" && actual != capture.Timestamp {
		return nil, fmt.Errorf("archive returned capture %s instead of %s", actual, capture.Timestamp)
	}
	p.URL = u.String()
	p.Via = "archive"
	p.ArchiveSource = source
	p.ArchiveTimestamp = capture.Timestamp
	p.ArchiveURL = p.FinalURL
	return p, nil
}

func (f *Fetcher) arquivoNearest(ctx context.Context, raw, date string) ([]ArchiveCapture, error) {
	// Bound scan to prevent unbounded requests. If there are more than 100 newer captures,
	// report the limit rather than claiming a nearest result we could not establish.
	q := ArchiveQuery{URL: raw, Source: "arquivo", Limit: 100}
	caps, err := f.SearchArchive(ctx, q)
	if err != nil {
		return nil, err
	}
	complete := len(caps) < 100
	oldest := ""
	for _, c := range caps {
		if oldest == "" || c.Timestamp < oldest {
			oldest = c.Timestamp
		}
	}
	usable := caps[:0]
	for _, c := range caps {
		if c.Status == "200" {
			usable = append(usable, c)
		}
	}
	caps = usable
	if date == "" {
		return caps, nil
	}
	target := date
	if len(target) == 4 {
		target += "0101000000"
	} else if len(target) == 8 {
		target += "000000"
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].Timestamp < caps[j].Timestamp })
	if !complete && target < oldest {
		return nil, errors.New("more captures exist than the search limit; use an exact timestamp from archive_search")
	}
	wanted, _ := time.Parse("20060102150405", target)
	sort.Slice(caps, func(i, j int) bool {
		a, _ := time.Parse("20060102150405", caps[i].Timestamp)
		b, _ := time.Parse("20060102150405", caps[j].Timestamp)
		da := a.Sub(wanted)
		if da < 0 {
			da = -da
		}
		db := b.Sub(wanted)
		if db < 0 {
			db = -db
		}
		return da < db
	})
	return caps, nil
}
func sameAuthority(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// Archive redirects must remain on the chosen archive, including intermediate hops.
func archiveClient(allowPrivate bool, base *url.URL, timeout time.Duration) *http.Client {
	c := netguard.Client(allowPrivate, timeout)
	previous := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameAuthority(req.URL, base) {
			return errors.New("archive redirected outside its host")
		}
		return previous(req, via)
	}
	return c
}
func (f *Fetcher) archiveHTTP(ctx context.Context, u *url.URL, cfg settings.Web) (*Page, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent(cfg))
	resp, err := archiveClient(f.allowPrivate(cfg), u, 40*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 6<<20))
	if err != nil {
		return nil, err
	}
	return &Page{URL: u.String(), FinalURL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: decodeBody(b, resp.Header.Get("Content-Type"))}, nil
}

// autoArchive tries each public archive briefly; failure leaves the original fetch result intact.
func (f *Fetcher) autoArchive(ctx context.Context, cfg settings.Web, u *url.URL) (*Page, error) {
	if _, err := f.publicArchiveTarget(ctx, u.String()); err != nil {
		return nil, err
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	p, err := f.viaArchive(c, cfg, u)
	cancel()
	if err == nil {
		return p, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c, cancel = context.WithTimeout(ctx, 10*time.Second)
	p, err = f.FetchArchive(c, u.String(), "arquivo", "", "")
	cancel()
	if err == nil {
		return p, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c, cancel = context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return f.FetchArchive(c, u.String(), "commoncrawl", "", "")
}
