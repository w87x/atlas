// Pagination walking lives in w87x/wextract/crawl; this file adapts atlas to
// drive it. The split is deliberate: the crawl package owns the walking logic
// (next-link detection, page caps, duplicate and date stops) while every page
// is fetched through the atlas ladder below — per-host learning, the SSRF
// guard, the browser tier and the archive fallback all keep applying, and
// mid-walk entity extraction runs on the atlas extraction model.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	wexcrawl "github.com/w87x/wextract/crawl"
	wexfetch "github.com/w87x/wextract/fetch"
)

// crawlSource feeds the walk from the atlas fetcher. Fetch goes through the
// full atlas ladder; the embedded wextract fetcher exists only for the script
// pagination pair (ClickNext + HeadlessAvailable), which needs a headless
// Chromium atlas does not drive that way — it launches its own when one is
// installed, and reports honestly when none is.
type crawlSource struct {
	web     *Fetcher
	browser *wexfetch.Fetcher
}

func (c *crawlSource) Fetch(ctx context.Context, rawURL string) (*wexfetch.Result, error) {
	p, err := c.web.Fetch(ctx, rawURL, "", "", 0)
	if err != nil {
		return nil, err
	}
	// a PDF listing (timetables, price lists) is extracted to text before the
	// walk: wextract would otherwise parse binary bytes and find nothing
	body := p.Body
	if isPDF(p) {
		if txt, perr := pdfText(p); perr == nil {
			body = txt
		}
	}
	return &wexfetch.Result{HTML: []byte(body), FinalURL: p.FinalURL, Method: p.Via}, nil
}

func (c *crawlSource) HeadlessAvailable() bool { return c.browser.HeadlessAvailable() }

func (c *crawlSource) ClickNext(ctx context.Context, rawURL string, maxPresses int, onPage func(html []byte, finalURL string)) (int, string) {
	return c.browser.ClickNext(ctx, rawURL, maxPresses, onPage)
}

// crawlLLM runs mid-walk entity extraction on the atlas extractor: one
// fast-model call per page, made while the walk is still deciding whether to
// continue (the until_date stop needs this cycle's entities to judge).
type crawlLLM struct {
	x *Extractor
}

func (c *crawlLLM) Extract(ctx context.Context, instruction, pageText string) ([]map[string]any, error) {
	// a page the walk already rendered to markdown: no structured-data pass
	// applies, the text is the source
	v, err := c.x.Extract(ctx, &Page{Body: pageText, ContentType: "text/plain"}, instruction, "", 0)
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	arr, _ := m["data"].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		if mm, ok := it.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out, nil
}

// crawlCaps are the agent-facing ceilings, tighter than the library's own:
// a walk an agent starts should not be able to ask for two hundred pages.
const (
	crawlDefaultPages = 10
	crawlMaxPages     = 50
	crawlMaxNext      = 20
)

// runCrawl walks a paginated listing and shapes the result for the model.
func (s *Service) runCrawl(ctx context.Context, url, what string, maxPages, maxNext int, untilDate string) (*wexcrawl.Result, error) {
	if maxPages <= 0 {
		maxPages = crawlDefaultPages
	}
	maxPages = min(maxPages, crawlMaxPages)
	maxNext = min(maxNext, crawlMaxNext)
	mode := "md"
	if strings.TrimSpace(what) != "" {
		mode = "entities"
		if s.Extract == nil || s.Extract.LLM == nil {
			return nil, fmt.Errorf("what= needs an extraction model and none is configured")
		}
	}
	c := &wexcrawl.Crawler{
		Fetcher: &crawlSource{web: s.Fetcher, browser: &wexfetch.Fetcher{}},
	}
	if mode == "entities" {
		c.LLM = &crawlLLM{x: s.Extract}
	}
	return c.Run(ctx, wexcrawl.Spec{
		StartURL:  url,
		Mode:      mode,
		What:      what,
		MaxPages:  maxPages,
		MaxNext:   maxNext,
		UntilDate: untilDate,
	})
}

// crawlOutput renders a finished walk: a provenance head, then the merged
// markdown or the extracted entities, budgeted like web_fetch budgets a page.
func (s *Service) crawlOutput(ctx context.Context, res *wexcrawl.Result, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 16000
	}
	var sb strings.Builder
	if len(res.Pages) == 0 {
		return fmt.Sprintf("No pages were walked: %s.\n", res.Stopped)
	}
	fmt.Fprintf(&sb, "Start URL: %s\nPages walked: %d\n", res.Pages[0].URL, len(res.Pages))
	if res.Pages[0].Title != "" {
		fmt.Fprintf(&sb, "Title: %s\n", res.Pages[0].Title)
	}
	fmt.Fprintf(&sb, "Methods: %s\nStopped because %s.\n", strings.Join(res.Methods, ", "), res.Stopped)

	if len(res.Entities) > 0 {
		b, _ := json.MarshalIndent(res.Entities, "", " ")
		body := string(b)
		if len(body) > maxChars {
			body = body[:maxChars] + fmt.Sprintf("\n…[%d more chars; re-run with max_chars raised or a narrower what]", len(b)-maxChars)
		}
		fmt.Fprintf(&sb, "\nEntities (%d):\n%s\n", len(res.Entities), body)
		return sb.String()
	}

	body := res.MD
	if len(body) > maxChars {
		if c, ok := s.condense(ctx, res.Pages[0].URL, body, maxChars); ok {
			body = c
		} else {
			body = body[:maxChars] + fmt.Sprintf("\n…[%d more chars; re-run with a narrower what, or max_chars raised]", len(res.MD)-maxChars)
		}
	}
	return sb.String() + "\n" + body
}
