package web

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"atlas/internal/netguard"
	"atlas/internal/settings"
)

var crawlID = regexp.MustCompile(`^CC-MAIN-\d{4}-\d{2}$`)

const commonCrawlCount = 3

type crawlIndex struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
}
type crawlRecord struct {
	URL       string `json:"url"`
	Timestamp string `json:"timestamp"`
	Status    string `json:"status"`
	Filename  string `json:"filename"`
	Offset    string `json:"offset"`
	Length    string `json:"length"`
}

func (f *Fetcher) crawlIndexBase() string {
	if f.CommonCrawlIndexBase != "" {
		return strings.TrimRight(f.CommonCrawlIndexBase, "/")
	}
	return "https://index.commoncrawl.org"
}
func (f *Fetcher) crawlDataBase() string {
	if f.CommonCrawlDataBase != "" {
		return strings.TrimRight(f.CommonCrawlDataBase, "/")
	}
	return "https://data.commoncrawl.org"
}

// crawlSearch checks at most three crawl indexes, sequentially, to respect the index service.
// The result is explicitly limited to those indexes; it is not a complete archive history.
func (f *Fetcher) crawlSearch(ctx context.Context, raw, from, to, near, collection string, limit int) ([]ArchiveCapture, error) {
	b, err := f.archiveGet(ctx, f.crawlIndexBase()+"/collinfo.json")
	if err != nil {
		return nil, err
	}
	var indexes []crawlIndex
	if err = json.Unmarshal(b, &indexes); err != nil {
		return nil, fmt.Errorf("Common Crawl index list: %w", err)
	}
	valid := indexes[:0]
	for _, idx := range indexes {
		if !crawlID.MatchString(idx.ID) {
			continue
		}
		if collection != "" && idx.ID != collection {
			continue
		}
		if from != "" && strings.ReplaceAll(idx.To[:min(10, len(idx.To))], "-", "") < from[:min(8, len(from))] {
			continue
		}
		if to != "" && strings.ReplaceAll(idx.From[:min(10, len(idx.From))], "-", "") > to[:min(8, len(to))] {
			continue
		}
		valid = append(valid, idx)
	}
	indexes = valid
	if collection != "" && !crawlID.MatchString(collection) {
		return nil, errors.New("invalid Common Crawl collection")
	}
	if near != "" {
		target := near
		if len(target) == 4 {
			target += "0101"
		}
		if len(target) >= 8 {
			target = target[:8]
		}
		t, _ := time.Parse("20060102", target)
		sort.SliceStable(indexes, func(i, j int) bool {
			a, _ := time.Parse("2006-01-02", indexes[i].From[:min(10, len(indexes[i].From))])
			b, _ := time.Parse("2006-01-02", indexes[j].From[:min(10, len(indexes[j].From))])
			da := a.Sub(t)
			if da < 0 {
				da = -da
			}
			db := b.Sub(t)
			if db < 0 {
				db = -db
			}
			return da < db
		})
	}
	if len(indexes) > commonCrawlCount {
		indexes = indexes[:commonCrawlCount]
	}
	out := []ArchiveCapture{}
	var failures []string
	for i, idx := range indexes {
		if i > 0 {
			select {
			case <-ctx.Done():
				return out, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		v := url.Values{"url": {raw}, "output": {"json"}, "filter": {"status:200"}, "limit": {strconv.Itoa(limit)}}
		if from != "" {
			v.Set("from", from)
		}
		if to != "" {
			v.Set("to", to)
		}
		data, e := f.archiveGet(ctx, f.crawlIndexBase()+"/"+idx.ID+"-index?"+v.Encode())
		if e != nil {
			failures = append(failures, idx.ID+": "+e.Error())
			continue
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var r crawlRecord
			if json.Unmarshal(line, &r) != nil {
				return nil, errors.New("invalid Common Crawl index response")
			}
			if len(r.Timestamp) != 14 {
				continue
			}
			if _, e = archiveDate(r.Timestamp); e != nil {
				continue
			}
			if _, e = checkURL(r.URL); e != nil {
				continue
			}
			out = append(out, ArchiveCapture{Source: "commoncrawl", OriginalURL: r.URL, Timestamp: r.Timestamp, Status: r.Status, Collection: idx.ID, ArchiveURL: f.crawlIndexBase() + "/" + idx.ID + "-index?" + v.Encode(), crawl: r})
		}
	}
	if len(out) == 0 && len(failures) > 0 {
		return nil, fmt.Errorf("Common Crawl: %s", strings.Join(failures, "; "))
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *Fetcher) fetchCrawl(ctx context.Context, raw, date, timestamp, collection string) (*Page, error) {
	near := date
	if timestamp != "" {
		near = timestamp
	}
	caps, err := f.crawlSearch(ctx, raw, "", "", near, collection, 100)
	if err != nil {
		return nil, err
	}
	if len(caps) == 0 {
		return nil, errors.New("no captures in the selected Common Crawl indexes")
	}
	if timestamp != "" {
		filtered := caps[:0]
		for _, c := range caps {
			if c.Timestamp == timestamp {
				filtered = append(filtered, c)
			}
		}
		caps = filtered
		if len(caps) == 0 {
			return nil, errors.New("capture not found in the selected Common Crawl indexes")
		}
	}
	sort.Slice(caps, func(i, j int) bool {
		if near == "" {
			return caps[i].Timestamp > caps[j].Timestamp
		}
		n := near
		if len(n) == 4 {
			n += "0101000000"
		} else if len(n) == 8 {
			n += "000000"
		}
		target, _ := time.Parse("20060102150405", n)
		a, _ := time.Parse("20060102150405", caps[i].Timestamp)
		b, _ := time.Parse("20060102150405", caps[j].Timestamp)
		da := a.Sub(target)
		if da < 0 {
			da = -da
		}
		db := b.Sub(target)
		if db < 0 {
			db = -db
		}
		return da < db
	})
	c := caps[0]
	r := c.crawl
	offset, e := strconv.ParseInt(r.Offset, 10, 64)
	if e != nil || offset < 0 {
		return nil, errors.New("invalid Common Crawl offset")
	}
	length, e := strconv.ParseInt(r.Length, 10, 64)
	if e != nil || length <= 0 || length > 12<<20 || offset > 1<<62-length {
		return nil, errors.New("invalid Common Crawl record length")
	}
	if !strings.HasPrefix(r.Filename, "crawl-data/") || strings.Contains(r.Filename, "..") || strings.ContainsAny(r.Filename, "?#\\") {
		return nil, errors.New("invalid Common Crawl record path")
	}
	u, e := checkURL(f.crawlDataBase() + "/" + r.Filename)
	if e != nil {
		return nil, e
	}
	cfg := settings.Load(ctx, f.Settings, settings.KeyWeb, settings.Web{})
	if !f.allowPrivate(cfg) {
		if e = netguard.CheckURL(ctx, u.String()); e != nil {
			return nil, e
		}
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, e := archiveClient(f.allowPrivate(cfg), u, 30*time.Second).Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("Common Crawl range returned HTTP %d", resp.StatusCode)
	}
	if want := fmt.Sprintf("bytes %d-%d/", offset, offset+length-1); !strings.HasPrefix(resp.Header.Get("Content-Range"), want) {
		return nil, errors.New("invalid Common Crawl Content-Range")
	}
	compressed, e := io.ReadAll(io.LimitReader(resp.Body, length+1))
	if e != nil || int64(len(compressed)) != length {
		return nil, errors.New("incomplete Common Crawl record")
	}
	gz, e := gzip.NewReader(bytes.NewReader(compressed))
	if e != nil {
		return nil, e
	}
	defer gz.Close()
	reader := bufio.NewReader(io.LimitReader(gz, 8<<20))
	line, e := reader.ReadString('\n')
	if e != nil || !strings.HasPrefix(line, "WARC/") {
		return nil, errors.New("invalid WARC record")
	}
	headers, e := textproto.NewReader(reader).ReadMIMEHeader()
	if e != nil {
		return nil, e
	}
	if !strings.EqualFold(headers.Get("Warc-Type"), "response") {
		return nil, errors.New("Common Crawl record is not a response")
	}
	if headers.Get("Warc-Target-Uri") != r.URL {
		return nil, errors.New("Common Crawl record URL does not match its index")
	}
	httpResp, e := http.ReadResponse(reader, nil)
	if e != nil {
		return nil, e
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("archived page returned HTTP %d", httpResp.StatusCode)
	}
	body, e := io.ReadAll(io.LimitReader(httpResp.Body, 6<<20))
	if e != nil {
		return nil, e
	}
	return &Page{URL: raw, FinalURL: raw, ArchiveURL: c.ArchiveURL, Status: httpResp.StatusCode, ContentType: httpResp.Header.Get("Content-Type"), Body: decodeBody(body, httpResp.Header.Get("Content-Type")), Via: "archive", ArchiveSource: "commoncrawl", ArchiveTimestamp: c.Timestamp, ArchiveCollection: c.Collection}, nil
}
