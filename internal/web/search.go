package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"atlas/internal/netguard"
	"atlas/internal/settings"
	"atlas/internal/textutil"
)

type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

type provider struct {
	id     string
	label  string
	free   bool // free: plain HTTP and no money per call — races in parallel. A metered API or a browser scrape never races.
	avail  func(c settings.Web) bool
	search func(ctx context.Context, c settings.Web, q string, limit int) ([]Result, error)
}

// apiClient is the HTTP client for search-provider calls. It goes through netguard — like every
// other atlas egress — so an environment proxy is honored (web_fetch already dials that way; on a
// proxied network a bare client is why every provider "failed" while the archive tools worked)
// and a self-hosted provider URL on a private host keeps working when "allow private" is set.
func apiClient(c settings.Web, timeout time.Duration) *http.Client {
	return netguard.Client(c.AllowPrivate, timeout)
}

func readAll(r io.Reader) []byte { b, _ := io.ReadAll(io.LimitReader(r, 4<<20)); return b }

func providers() []provider {
	return []provider{
		{"yandex", "Yandex Search", false, func(c settings.Web) bool { return c.YandexKey != "" && c.YandexFolder != "" }, searchYandex},
		{"anysearch", "AnySearch", true, func(c settings.Web) bool { return c.AnySearchKey != "" }, searchAnySearch},
		{"tavily", "Tavily", true, func(c settings.Web) bool { return c.TavilyKey != "" }, searchTavily},
		{"ddg", "DuckDuckGo", true, func(c settings.Web) bool { return true }, searchDDG},
		{"bing", "Bing (browser)", false, func(c settings.Web) bool { return browserAvailable() }, searchBing},
		{"google", "Google (browser)", false, func(c settings.Web) bool { return browserAvailable() }, searchGoogle},
	}
}

// ProviderInfo describes a provider for the settings UI.
type ProviderInfo struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
}

func ProviderList(c settings.Web) []ProviderInfo {
	var out []ProviderInfo
	for _, p := range providers() {
		out = append(out, ProviderInfo{p.id, p.label, p.avail(c)})
	}
	return out
}

// DefaultOrder lists the search providers tried when the user has not chosen one. The free ones
// come first and the metered one (Yandex) last: money is spent only when everything free has
// failed, and the race below means the free ones answer fast enough to make that rare.
func DefaultOrder() []string { return []string{"anysearch", "tavily", "ddg", "bing", "yandex"} }

// Search runs the query for its results. The free HTTP providers race in parallel and the first
// non-empty answer wins — one provider being slow, rate-limited or down no longer stalls the
// search behind its timeout. Providers that are not free to race (a paid API answers with a bill,
// a browser scrape monopolises the browser) are a fallback only: they run serially, in the
// configured order, after the race comes back empty — so a metered provider is the last resort,
// never the default route.
func Search(ctx context.Context, c settings.Web, query string, limit int) (results []Result, used string, err error) {
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	order := c.SearchOrder
	if len(order) == 0 {
		order = DefaultOrder()
	}
	byID := map[string]provider{}
	for _, p := range providers() {
		byID[p.id] = p
	}
	var raced, fallback []provider
	for _, id := range order {
		p, ok := byID[id]
		if !ok || !p.avail(c) {
			continue
		}
		if p.free {
			raced = append(raced, p)
		} else {
			fallback = append(fallback, p)
		}
	}
	if len(raced) == 0 && len(fallback) == 0 {
		return nil, "", errors.New("no search provider is available")
	}
	var mu sync.Mutex
	var errs []string
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, s)
	}
	if len(raced) > 0 {
		// rctx stops the losers the moment a winner is chosen: their requests already went out
		// (a spent free call is spent), but their goroutines do not linger past the answer.
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type answer struct {
			id  string
			res []Result
		}
		answers := make(chan answer, len(raced))
		var wg sync.WaitGroup
		for _, p := range raced {
			p := p
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := p.search(rctx, c, query, limit)
				if err != nil {
					note(p.id + ": " + err.Error())
					return
				}
				if len(res) == 0 {
					note(p.id + ": no results")
					return
				}
				answers <- answer{p.id, res}
			}()
		}
		go func() { wg.Wait(); close(answers) }()
		for a := range answers {
			return a.res, a.id, nil // first non-empty answer; the deferred cancel stops the rest
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
	}
	for _, p := range fallback {
		res, err := p.search(ctx, c, query, limit)
		if err != nil {
			errs = append(errs, p.id+": "+err.Error())
			continue
		}
		if len(res) == 0 {
			errs = append(errs, p.id+": no results")
			continue
		}
		return res, p.id, nil
	}
	if len(errs) == 0 {
		return nil, "", errors.New("no search provider is available")
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

// ── DuckDuckGo (HTML endpoint, no key) ─────────────────────────────────────

// ddgSearchURL is a variable so tests can point the provider at a local server.
var ddgSearchURL = "https://html.duckduckgo.com/html/"

func searchDDG(ctx context.Context, c settings.Web, q string, limit int) ([]Result, error) {
	form := url.Values{"q": {q}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ddgSearchURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent(c))
	resp, err := apiClient(c, 30*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b := readAll(resp.Body)
	// the anomaly wall answers HTTP 202 with a challenge page — a 2xx success by
	// status. Without this check the parser finds no results in it and the chain
	// reports "no results", which reads as an empty answer to the query rather
	// than a block; naming it lets the model (and the user) tell the two apart.
	if resp.StatusCode == http.StatusAccepted || strings.Contains(string(b), "anomaly.js") {
		return nil, errors.New("blocked by an anti-bot challenge (keyless DuckDuckGo is rate-limited from this network)")
	}
	doc, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	var out []Result
	var walk func(*html.Node)
	var cur *Result
	hasClass := func(n *html.Node, cls string) bool {
		for _, f := range strings.Fields(attr(n, "class")) {
			if f == cls {
				return true
			}
		}
		return false
	}
	walk = func(n *html.Node) {
		if len(out) >= limit {
			return
		}
		if n.Type == html.ElementNode {
			switch {
			case n.Data == "a" && hasClass(n, "result__a"):
				href := attr(n, "href")
				if u, err := url.Parse(href); err == nil {
					if t := u.Query().Get("uddg"); t != "" {
						href = t
					} else if strings.HasPrefix(href, "//") {
						href = "https:" + href
					}
				}
				out = append(out, Result{Title: textOf(n), URL: href})
				cur = &out[len(out)-1]
			case cur != nil && hasClass(n, "result__snippet"):
				cur.Snippet = textOf(n)
				cur = nil
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)
	return out, nil
}

// ── Tavily ─────────────────────────────────────────────────────────────────

func searchTavily(ctx context.Context, c settings.Web, q string, limit int) ([]Result, error) {
	body, _ := json.Marshal(map[string]any{"query": q, "max_results": limit, "search_depth": "basic"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.TavilyKey)
	resp, err := apiClient(c, 30*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b := readAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, textutil.Brief(string(b), 200))
	}
	var r struct {
		Results []struct{ Title, URL, Content string } `json:"results"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	var out []Result
	for _, x := range r.Results {
		out = append(out, Result{x.Title, x.URL, textutil.Brief(x.Content, 400)})
	}
	return out, nil
}

// ── AnySearch ──────────────────────────────────────────────────────────────

func searchAnySearch(ctx context.Context, c settings.Web, q string, limit int) ([]Result, error) {
	base := strings.TrimRight(c.AnySearchURL, "/")
	if base == "" {
		base = "https://api.anysearch.com"
	}
	body, _ := json.Marshal(map[string]any{"query": q, "max_results": min(limit, 10)})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/search", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.AnySearchKey)
	resp, err := apiClient(c, 30*time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b := readAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, textutil.Brief(string(b), 200))
	}
	var r struct {
		Data struct {
			Results []anyItem `json:"results"`
		} `json:"data"`
		Results []anyItem `json:"results"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	items := r.Data.Results
	if len(items) == 0 {
		items = r.Results
	}
	var out []Result
	for _, x := range items {
		out = append(out, Result{x.Title, x.URL, textutil.Brief(textutil.FirstNonEmpty(x.Snippet, x.Content), 400)})
	}
	return out, nil
}

type anyItem struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Content string `json:"content"`
}

// ExtractAnySearch fetches page content via AnySearch's MCP "extract" tool.
func ExtractAnySearch(ctx context.Context, c settings.Web, target string) (string, error) {
	base := strings.TrimRight(c.AnySearchURL, "/")
	if base == "" {
		base = "https://api.anysearch.com"
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "extract", "arguments": map[string]any{"url": target}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.AnySearchKey)
	resp, err := apiClient(c, 60*time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		Result struct {
			Content []struct{ Type, Text string } `json:"content"`
		} `json:"result"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(readAll(resp.Body), &r); err != nil {
		return "", err
	}
	if r.Error != nil {
		return "", errors.New(r.Error.Message)
	}
	var parts []string
	for _, b := range r.Result.Content {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n"), nil
}

// ── Yandex Search API v2 (async operation) ─────────────────────────────────

// yandexSearchURL is a variable so tests can point the provider at a local server.
var yandexSearchURL = "https://searchapi.api.cloud.yandex.net/v2/web/searchAsync"

func searchYandex(ctx context.Context, c settings.Web, q string, limit int) ([]Result, error) {
	payload := map[string]any{
		"query":          map[string]any{"searchType": "SEARCH_TYPE_RU", "queryText": q, "page": "0"},
		"groupSpec":      map[string]any{"groupMode": "GROUP_MODE_FLAT", "groupsOnPage": fmt.Sprint(max(1, min(limit, 100))), "docsInGroup": "1"},
		"maxPassages":    "4",
		"folderId":       c.YandexFolder,
		"responseFormat": "FORMAT_XML",
	}
	if c.YandexRegion != "" {
		payload["region"] = c.YandexRegion
	}
	body, _ := json.Marshal(payload)
	do := func(req *http.Request) ([]byte, int, error) {
		req.Header.Set("Authorization", "Api-Key "+c.YandexKey)
		resp, err := apiClient(c, 30*time.Second).Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		return readAll(resp.Body), resp.StatusCode, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, yandexSearchURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	b, code, err := do(req)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, fmt.Errorf("HTTP %d: %s", code, textutil.Brief(string(b), 200))
	}
	var op struct {
		ID       string                    `json:"id"`
		Done     bool                      `json:"done"`
		Error    *struct{ Message string } `json:"error"`
		Response struct {
			RawData string `json:"rawData"`
		} `json:"response"`
	}
	if err := json.Unmarshal(b, &op); err != nil || op.ID == "" {
		return nil, errors.New("could not parse Yandex operation response")
	}
	deadline := time.Now().Add(20 * time.Second)
	for !op.Done {
		if time.Now().After(deadline) {
			return nil, errors.New("Yandex operation timed out")
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		greq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://operation.api.cloud.yandex.net/operations/"+op.ID, nil)
		b, code, err = do(greq)
		if err != nil {
			return nil, err
		}
		if code/100 != 2 {
			return nil, fmt.Errorf("operation status HTTP %d", code)
		}
		op.Response.RawData = ""
		if err := json.Unmarshal(b, &op); err != nil {
			return nil, err
		}
	}
	if op.Error != nil {
		return nil, errors.New(op.Error.Message)
	}
	raw, err := base64.StdEncoding.DecodeString(op.Response.RawData)
	if err != nil {
		return nil, fmt.Errorf("bad rawData: %w", err)
	}
	return parseYandexXML(raw, limit)
}

func parseYandexXML(raw []byte, limit int) ([]Result, error) {
	var doc struct {
		Response struct {
			Error struct {
				Code string `xml:"code,attr"`
				Text string `xml:",chardata"`
			} `xml:"error"`
			Docs []struct {
				URL      string     `xml:"url"`
				Title    innerXML   `xml:"title"`
				Headline innerXML   `xml:"headline"`
				Passages []innerXML `xml:"passages>passage"`
			} `xml:"results>grouping>group>doc"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if t := strings.TrimSpace(doc.Response.Error.Text); t != "" {
		return nil, fmt.Errorf("yandex error %s: %s", doc.Response.Error.Code, t)
	}
	var out []Result
	for _, d := range doc.Response.Docs {
		if len(out) >= limit {
			break
		}
		desc := strings.TrimSpace(string(d.Headline))
		if desc == "" && len(d.Passages) > 0 {
			desc = strings.TrimSpace(string(d.Passages[0]))
		}
		out = append(out, Result{strings.TrimSpace(string(d.Title)), strings.TrimSpace(d.URL), desc})
	}
	return out, nil
}

// innerXML captures an element's text including nested markup (<hlword>) flattened.
type innerXML string

func (s *innerXML) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var sb strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	*s = innerXML(sb.String())
	return nil
}

func userAgent(c settings.Web) string {
	if c.UserAgent != "" {
		return c.UserAgent
	}
	return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15"
}
