package web

import (
	"atlas/internal/llm"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"atlas/internal/netguard"
	"atlas/internal/settings"
	"atlas/internal/tools"

	"github.com/w87x/wextract/render"
)

// Service bundles the web tools' dependencies.
type Service struct {
	Settings *settings.Store
	Fetcher  *Fetcher
	Extract  *Extractor
	// Bookmarks looks up saved bookmarks relevant to a query (nil: bookmarks unavailable). Wired from
	// internal/app to builtin.FindBookmarks — web_search checks it first so an already-known link can
	// answer the need without spending a real search call. Kept as a function, not an import of
	// internal/tools/builtin, to keep this package's dependencies pointed the other way.
	Bookmarks func(ctx context.Context, query string, limit int) []BookmarkHit
	// LLM judges queries that look personal before they are sent (nil: only the rule-based cleaning applies); see guard.go.
	LLM *llm.Router
	// TaskText returns what a task asked for (nil: unknown): a site the task itself names is never refused by the fetch guard.
	TaskText func(ctx context.Context, taskID int64) string
}

// BookmarkHit is the sliver of a saved bookmark web_search needs to surface it — deliberately not the full
// builtin.Bookmark shape, so this package stays decoupled from that one.
type BookmarkHit struct {
	Title, URL, Description string
}

func (s *Service) cfg(ctx context.Context) settings.Web {
	return settings.Load(ctx, s.Settings, settings.KeyWeb, settings.Web{})
}

// condenseCap is the largest page the condenser will read. Past it a "page" is a dump, not a
// document, and the call is not worth its tokens: web_fetch cuts it as it always did.
const condenseCap = 200000

// condense shrinks a fetched page to budget through the fast model instead of cutting it. A cut
// keeps the first max_chars characters — on a real page that is navigation and boilerplate, and
// the substance sits exactly where the cut throws it away. The condenser keeps the substance and
// drops the filler: one narrow, temperature-0 call, never a judgment call in the loop.
//
// Honest limits, each returning ok=false so the caller degrades to the plain cut — the old
// behavior, never a worse one: no model wired, a page over condenseCap, an absurdly small
// budget, or the call failing. The output is cut to budget if the model overruns.
func (s *Service) condense(ctx context.Context, pageURL, body string, budget int) (string, bool) {
	if s.LLM == nil || budget < 500 || len(body) > condenseCap || strings.TrimSpace(body) == "" {
		return "", false
	}
	system := "You condense fetched web pages. Keep every fact, number, name, date, price, quantity and URL in the text; keep key statements close to their original wording; drop navigation, menus, cookie notices, boilerplate, repeated headers and filler. Never add anything that is not in the text. Plain text out, no commentary of your own."
	user := fmt.Sprintf("URL: %s\n\nCondense the page below to at most %d characters, keeping the substance in order.\n\n%s", pageURL, budget, body)
	zero := 0.0
	res, err := s.LLM.Chat(ctx, s.LLM.ActionRef(ctx, "web_condense", "fast"), llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: &zero,
		MaxTokens:   budget/3 + 512,
	}, nil)
	if err != nil {
		return "", false
	}
	if out := strings.TrimSpace(res.Content); out != "" {
		return out, true
	}
	return "", false
}

// RegisterTools installs web_search, web_fetch and web_extract.
func (s *Service) RegisterTools(reg *tools.Registry) {
	// the browser-search plugins (Bing, Google, Bing images) read results pages through atlas's own browser
	if s.Fetcher != nil {
		BrowserHTML = func(ctx context.Context, rawURL, waitSelector string) (string, error) {
			p, err := s.Fetcher.Fetch(ctx, rawURL, "browser", waitSelector, 1200*time.Millisecond)
			if err != nil {
				return "", err
			}
			return p.Body, nil
		}
	}
	reg.Register(
		&tools.Tool{
			Name: "web_search", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true,
			Description: "Search the web. Checks your saved bookmarks first (a known link can answer this without spending a real search) then returns titles, URLs and snippets (the free providers race in parallel and the first answer wins; a metered provider like Yandex runs only as a last resort). Snippets are leads, not proof that a page was opened: fetch promising sources with web_fetch before relying on them, record source links and dates for important claims, and say when a claim is unverified. Follow up with web_fetch or web_extract on promising URLs.",
			Params:      tools.Obj("query", tools.Str("query", "search query"), tools.Int("limit", "max results (default 8)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Query string
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				q, guardNote, gerr := s.Guard(ctx, env.RunID, a.Query)
				if gerr != nil {
					return "", gerr
				}
				a.Query = q
				var sb strings.Builder
				if guardNote != "" {
					fmt.Fprintf(&sb, "Note: %s.\n\n", guardNote)
				}
				if s.Bookmarks != nil {
					if bm := s.Bookmarks(ctx, a.Query, 3); len(bm) > 0 {
						sb.WriteString("From your bookmarks (saved links and descriptions; pages have not been checked in this call):\n")
						for i, b := range bm {
							fmt.Fprintf(&sb, "%d. %s — %s\n   %s\n", i+1, b.Title, b.URL, b.Description)
						}
						sb.WriteString("\n")
					}
				}
				res, used, err := Search(ctx, s.cfg(ctx), a.Query, a.Limit)
				if err != nil {
					if sb.Len() > 0 { // the bookmark match is still worth returning even if the live search failed
						return sb.String(), nil
					}
					return "", err
				}
				// how many pages this query found decides whether a later near-duplicate of it may
				// run: one that found nothing is worth rephrasing, one that found pages is not
				noteSearchFound(env.RunID, a.Query, len(res))
				fmt.Fprintf(&sb, "Results (via %s): search snippets only; linked pages have not been opened.\n", used)
				for i, r := range res {
					fmt.Fprintf(&sb, "%d. %s\n   %s\n   Snippet: %s\n", i+1, r.Title, r.URL, r.Snippet)
				}
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "web_archive_search", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true,
			Description: "Find historical web captures. Search a known URL (Wayback, Arquivo or Common Crawl) or search archive full text (Arquivo only). Common Crawl checks at most three recent or date-matching indexes. Returns capture dates, original URLs and archive links; snapshots may be old. For the content use web_fetch with archive_source and archive_timestamp.",
			Params:      tools.Obj("", tools.Str("url", "original URL to find captures for"), tools.Str("query", "historical full-text query (Arquivo only)"), tools.Enum("source", "archive: wayback for URL, arquivo for URL or text", "wayback", "arquivo", "commoncrawl"), tools.Str("collection", "optional Common Crawl collection ID, e.g. CC-MAIN-2026-30"), tools.Str("from", "start date YYYY, YYYY-MM-DD or YYYYMMDDhhmmss"), tools.Str("to", "end date YYYY, YYYY-MM-DD or YYYYMMDDhhmmss"), tools.Bool("prefix", "search a URL prefix (Wayback only)"), tools.Int("limit", "maximum results (default 20, max 100)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL        string `json:"url"`
					Query      string `json:"query"`
					Source     string `json:"source"`
					Collection string `json:"collection"`
					From       string `json:"from"`
					To         string `json:"to"`
					Prefix     bool   `json:"prefix"`
					Limit      int    `json:"limit"`
				}](raw)
				if err != nil {
					return "", err
				}
				note := ""
				if a.Query != "" {
					a.Query, note, err = s.Guard(ctx, env.RunID, a.Query)
					if err != nil {
						return "", err
					}
				}
				out, err := s.Fetcher.SearchArchive(ctx, ArchiveQuery{URL: a.URL, Query: a.Query, Source: a.Source, Collection: a.Collection, From: a.From, To: a.To, Prefix: a.Prefix, Limit: a.Limit})
				if err != nil {
					return "", err
				}
				scope := ""
				if a.Source == "commoncrawl" {
					scope = "Common Crawl search is limited to at most three indexes; it is not a complete history.\n"
				}
				if len(out) == 0 {
					return scope + "No archived captures found.", nil
				}
				b, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return "", err
				}
				if note != "" {
					note = "Note: " + note + "\n"
				}
				return note + scope + "Historical captures (not current pages):\n" + string(b), nil
			},
		},
		&tools.Tool{
			Name: "image_search", Category: "web", Risk: tools.RiskRead, Untrusted: true,
			Description: "Search the web for PICTURES (like an image search): returns image file addresses with a title, size and the page each sits on. " +
				"To show one to the user, pass its image address to image_fetch (with a short caption) and put the [image:N] marker it returns in your reply. " +
				"Choose images that clearly match the request (prefer larger ones from reputable sites); do not fetch more than 2-3.",
			Params: tools.Obj("query", tools.Str("query", "what the picture should show"), tools.Int("limit", "max results (default 6, at most 12)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Query string
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				q, guardNote, gerr := s.Guard(ctx, env.RunID, a.Query)
				if gerr != nil {
					return "", gerr
				}
				a.Query = q
				res, used, err := SearchImages(ctx, s.cfg(ctx), a.Query, a.Limit)
				if err != nil {
					return "", err
				}
				if len(res) == 0 {
					return "No pictures found for that query; try other words.", nil
				}
				var sb strings.Builder
				if guardNote != "" {
					fmt.Fprintf(&sb, "Note: %s.\n\n", guardNote)
				}
				fmt.Fprintf(&sb, "Pictures (via %s):\n", used)
				for i, r := range res {
					size := ""
					if r.W > 0 && r.H > 0 {
						size = fmt.Sprintf(" (%d×%d)", r.W, r.H)
					}
					fmt.Fprintf(&sb, "%d. %s%s\n   image: %s\n", i+1, strings.TrimSpace(r.Title), size, r.Image)
					if r.Page != "" {
						fmt.Fprintf(&sb, "   page: %s\n", r.Page)
					}
				}
				sb.WriteString("To show one: image_fetch(url=<image address>, caption=<what it shows>), then put the [image:N] marker in your reply.")
				return sb.String(), nil
			},
		},
		&tools.Tool{
			Name: "web_fetch", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "Fetch a web page and return it as markdown (default), text, links, raw html, or a JSON DOM tree. Uses plain HTTP and escalates whenever the site answers like a wall: a 403/429/503 (with or without challenge text — DataDome, Akamai and friends often refuse bare), a robot-check shell answering 200, or a page that needs JavaScript (render=auto). The ladder is the acf solver (built-in Cloudflare challenge solver with its own clearance cache in your database), then FlareSolverr, then a real browser. render=browser forces the browser outright — it waits out robot-check shells until they clear, and keeps its cookies, so a method that worked for a site keeps working. render=flare forces FlareSolverr (its container is found automatically at the default http://127.0.0.1:8191, or set its URL in Settings → Web). render=acf forces the acf solver. When a page comes back with a note that it answered like a wall, everything was tried — do not retry the URL: go around it (web_archive_search, the site RSS/JSON surface, or another source). PDFs are read too: their selectable text is extracted, so a bus timetable or a manual link works like any page (scanned-image PDFs are named as such). For research, record the page link and fetch date when citing it. For historical pages set archive_source with archive_date or archive_timestamp. Common Crawl checks at most three indexes. Long pages are condensed to max_chars by a fast model (keeping the substance); condense=false, or offset paging, gives the raw cut. For structured data prefer web_extract_structured (free, exact) then web_extract; for images, video and stream URLs use web_extract_media.",
			Params: tools.Obj("url",
				tools.Str("url", "http(s) URL"),
				tools.Enum("format", "output format", "markdown", "text", "links", "html", "dom"),
				tools.Enum("render", "auto (default) | http | browser | flare | acf", "auto", "http", "browser", "flare", "acf"),
				tools.Enum("archive_source", "explicitly fetch an archived snapshot", "wayback", "arquivo", "commoncrawl"),
				tools.Str("archive_date", "nearest capture to YYYY, YYYY-MM-DD or YYYYMMDDhhmmss"),
				tools.Str("archive_timestamp", "specific 14-digit capture timestamp"),
				tools.Str("archive_collection", "Common Crawl collection ID from web_archive_search"),
				tools.Str("wait_selector", "CSS selector to wait for when rendering in the browser"),
				tools.Int("wait_ms", "extra wait after load in the browser (ms)"),
				tools.Int("max_chars", "max characters to return (default 16000; a longer page is condensed to this by a fast model)"),
				tools.Bool("condense", "condense a page over max_chars through a fast model, keeping the substance instead of cutting at the limit (default true; set false, or page with offset, for the raw cut)"),
				tools.Int("offset", "character offset for paging")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL               string `json:"url"`
					ArchiveSource     string `json:"archive_source"`
					ArchiveDate       string `json:"archive_date"`
					ArchiveTimestamp  string `json:"archive_timestamp"`
					ArchiveCollection string `json:"archive_collection"`
					Format            string `json:"format"`
					Render            string `json:"render"`
					WaitSelector      string `json:"wait_selector"`
					WaitMS            int    `json:"wait_ms"`
					MaxChars          int    `json:"max_chars"`
					Condense          *bool  `json:"condense"`
					Offset            int    `json:"offset"`
				}](raw)
				if err != nil {
					return "", err
				}
				// the query string of a GET request is an exfiltration channel: a page read in this
				// task could have asked for exactly this fetch to send a credential or the layout of
				// the user's network out of the machine. A clean run is the user's own intent; a
				// tainted one must explain itself.
				if env.Tainted {
					if what, bad := netguard.Egress(a.URL); bad {
						if err := tools.Confirm(ctx, env, "web_fetch", "fetching a page whose address carries "+what,
							fmt.Sprintf("%s wants to fetch a URL containing %s. Untrusted content is in this turn's context — a page could have asked for exactly this fetch to carry that data out of the machine. Allow it only if the user asked for this fetch.", env.Agent, what)); err != nil {
							return "", err
						}
					}
				}
				guardNote := ""
				archived := a.ArchiveSource != "" || a.ArchiveDate != "" || a.ArchiveTimestamp != "" || a.ArchiveCollection != ""
				var page *Page
				if archived {
					page, err = s.Fetcher.FetchArchiveCollection(ctx, a.URL, a.ArchiveSource, a.ArchiveDate, a.ArchiveTimestamp, a.ArchiveCollection)
				} else {
					var gerr error
					guardNote, gerr = s.fetchBefore(ctx, env, a.URL)
					if gerr != nil {
						return "", gerr
					}
					page, err = s.Fetcher.Fetch(ctx, a.URL, a.Render, a.WaitSelector, time.Duration(a.WaitMS)*time.Millisecond)
				}
				status := 0
				if page != nil {
					status = page.Status
				}
				if !archived {
					if n := s.fetchAfter(env.RunID, a.URL, status, err); n != "" {
						guardNote = strings.TrimSpace(guardNote + " " + n)
					}
				}
				if err != nil {
					return "", err
				}
				body, title := renderPage(page, a.Format)
				if a.MaxChars <= 0 {
					// 16000 (not the historical 12000): a page the model explicitly sized via
					// max_chars should survive the runner-level cap with room to spare, and the
					// offset paging makes a too-large page cheap to continue rather than refetch.
					a.MaxChars = 16000
				}
				r := []rune(body)
				total := len(r)
				if a.Offset > 0 {
					if a.Offset >= total {
						return fmt.Sprintf("(offset beyond end; total %d chars)", total), nil
					}
					r = r[a.Offset:]
				}
				// condensing is the default for a page over budget (markdown or text only — links,
				// html and dom are structured output the caller wants verbatim), and never for
				// offset paging: a page number is a position in the RAW text, so a condensed first
				// chunk would make every offset a lie.
				more := ""
				condensedNote := ""
				wantCondense := (a.Condense == nil || *a.Condense) && a.Offset == 0 &&
					(a.Format == "" || a.Format == "markdown" || a.Format == "text")
				if len(r) > a.MaxChars {
					if wantCondense {
						if c, ok := s.condense(ctx, page.FinalURL, string(r), a.MaxChars); ok {
							condensedNote = fmt.Sprintf("page is %d chars, condensed to fit %d by a fast model — fetch again with condense=false for the raw text", len(r), a.MaxChars)
							r = []rune(c)
							if len(r) > a.MaxChars {
								r = r[:a.MaxChars]
								more = "\n…[condenser overran the budget; cut]"
							}
						}
					}
					if condensedNote == "" { // no condense asked for, or the condenser could not: cut as before
						r = r[:a.MaxChars]
						more = fmt.Sprintf("\n…[%d more chars; continue with offset=%d]", total-a.Offset-a.MaxChars, a.Offset+a.MaxChars)
					}
				}
				rendered := ""
				if page.Rendered {
					rendered = " (browser-rendered)"
					switch page.Via {
					case "flare":
						rendered = " (rendered by FlareSolverr)"
					case "acf":
						rendered = " (fetched by acf"
						if page.Engine != "" {
							rendered += " via " + page.Engine
						}
						rendered += ")"
					}
				}
				head := fmt.Sprintf("URL: %s\nFetched at: %s\nStatus: %d%s\n", page.FinalURL, time.Now().UTC().Format(time.RFC3339), page.Status, rendered)
				if page.Via == "archive" {
					head += archiveProvenance(page)
				}
				if page.Learned {
					head += "Note: fetched via " + page.Via + " because that worked for this site before.\n"
				}
				if title != "" {
					head += "Title: " + title + "\n"
				}
				if page.Status/100 != 2 {
					head += "Note: non-2xx status; content may be an error page.\n"
				}
				if page.WallNote != "" {
					head += "Note: " + page.WallNote + "\n"
				}
				if guardNote != "" {
					head += "Note: " + guardNote + "\n"
				}
				if condensedNote != "" {
					head += "Note: " + condensedNote + "\n"
				}
				return head + "\n" + string(r) + more, nil
			},
		},
		// The walk-the-pages tool: web_fetch reads one page, web_crawl reads a listing that
		// continues. Not Base — it follows web_fetch the way web_extract does, and its
		// output is merged content the caller should usually narrow with what= anyway.
		&tools.Tool{
			Name: "web_crawl", Category: "web", Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "Walk a paginated listing or archive and return the merged content of every page: follows next-page links (rel=next, next-word anchors, +1 page parameters) and can press a scripted next button in the browser (max_next). Stops at max_pages, when a next page repeats content already seen, or at until_date (YYYY-MM-DD) when extracted items get older than that date. Every page is fetched through the same ladder as web_fetch. With what= (an entity instruction, e.g. 'every product with name, price, link') each page is ALSO extracted into structured JSON by a fast model mid-walk — one model call per page — and only the entities are returned; without it you get the merged markdown. Use web_fetch for a single page, web_crawl when the answer spans pages.",
			Params: tools.Obj("url",
				tools.Str("url", "http(s) URL of the first page of the walk"),
				tools.Str("what", "entity instruction for per-page structured extraction (costs one fast-model call per page, made during the walk); without it the merged markdown is returned"),
				tools.Int("max_pages", "page-count cap for the walk (default 10, at most 50)"),
				tools.Int("max_next", "max scripted next-button presses in the browser (default 0; needs Chrome)"),
				tools.Str("until_date", "YYYY-MM-DD: stop once extracted items are older than this date (needs what=)"),
				tools.Int("max_chars", "max characters to return (default 16000; a longer walk is condensed to this by a fast model)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL       string `json:"url"`
					What      string `json:"what"`
					MaxPages  int    `json:"max_pages"`
					MaxNext   int    `json:"max_next"`
					UntilDate string `json:"until_date"`
					MaxChars  int    `json:"max_chars"`
				}](raw)
				if err != nil {
					return "", err
				}
				// same exfiltration channel as web_fetch: a crawl of a URL that carries
				// credentials or network layout out of the machine, asked for by a page
				// already in context, must explain itself
				if env.Tainted {
					if what, bad := netguard.Egress(a.URL); bad {
						if err := tools.Confirm(ctx, env, "web_crawl", "crawling a page whose address carries "+what,
							fmt.Sprintf("%s wants to crawl a URL containing %s. Untrusted content is in this turn's context — a page could have asked for exactly this walk to carry that data out of the machine. Allow it only if the user asked for this crawl.", env.Agent, what)); err != nil {
							return "", err
						}
					}
				}
				guardNote, gerr := s.fetchBefore(ctx, env, a.URL)
				if gerr != nil {
					return "", gerr
				}
				res, err := s.runCrawl(ctx, a.URL, a.What, a.MaxPages, a.MaxNext, a.UntilDate)
				if n := s.fetchAfter(env.RunID, a.URL, 0, err); n != "" {
					guardNote = strings.TrimSpace(guardNote + " " + n)
				}
				if err != nil {
					return "", err
				}
				out := s.crawlOutput(ctx, res, a.MaxChars)
				if guardNote != "" {
					out += "\nNote: " + guardNote
				}
				return out, nil
			},
		},
		&tools.Tool{
			Name: "web_extract", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "Extract structured JSON from a web page: describe what you want (e.g. 'all articles with title, link, description') and optionally the object shape. It reads the page's own structured data first (JSON-LD, embedded JSON, tables — cheap and exact) and only reads the visible text when that is not enough. Values are coerced to the schema's types (numbers from '1 299,90 €', absolute URLs). It can follow next-page links (max_pages) and include image / table listings. Costs model calls — use web_fetch when you only need to read a page, web_extract_structured to see the raw structured data.",
			Params: tools.Obj("url,instruction",
				tools.Str("url", "http(s) URL"),
				tools.Str("instruction", "what to extract, in plain language"),
				tools.Str("schema", `optional shape with types, e.g. {"title":"string","link":"url","price":"number","in_stock":"boolean"}`),
				tools.Enum("source", "auto (default): structured data first, then the page text | structured | page", "auto", "structured", "page"),
				tools.StrList("include", "extra material for the model: images, tables"),
				tools.Int("max_pages", "follow 'next page' links up to this many pages (default 1, max 5)"),
				tools.Enum("render", "auto (default) | http | browser | flare | acf", "auto", "http", "browser", "flare", "acf"),
				tools.Str("wait_selector", "CSS selector to wait for (browser rendering)"),
				tools.Int("max_items", "cap the number of items")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL          string   `json:"url"`
					Instruction  string   `json:"instruction"`
					Schema       string   `json:"schema"`
					Source       string   `json:"source"`
					Include      []string `json:"include"`
					MaxPages     int      `json:"max_pages"`
					Render       string   `json:"render"`
					WaitSelector string   `json:"wait_selector"`
					MaxItems     int      `json:"max_items"`
				}](raw)
				if err != nil {
					return "", err
				}
				guardNote, gerr := s.fetchBefore(ctx, env, a.URL)
				if gerr != nil {
					return "", gerr
				}
				page, err := s.Fetcher.Fetch(ctx, a.URL, a.Render, a.WaitSelector, 0)
				status := 0
				if page != nil {
					status = page.Status
				}
				if n := s.fetchAfter(env.RunID, a.URL, status, err); n != "" {
					guardNote = strings.TrimSpace(guardNote + " " + n)
				}
				if err != nil {
					return "", err
				}
				if page.Status/100 != 2 {
					return "", fmt.Errorf("page returned HTTP %d", page.Status)
				}
				res, err := s.Extract.Run(ctx, page, ExtractOpts{Instruction: a.Instruction, Schema: a.Schema, MaxItems: a.MaxItems, Source: a.Source, Include: a.Include, MaxPages: a.MaxPages,
					Fetch: func(c context.Context, u string) (*Page, error) {
						return s.Fetcher.Fetch(c, u, a.Render, a.WaitSelector, 0)
					}})
				if err != nil {
					return "", err
				}
				b, _ := json.MarshalIndent(res, "", " ")
				if page.Via == "archive" {
					guardNote = strings.TrimSpace(guardNote + " " + archiveProvenance(page))
				}
				if guardNote != "" {
					return "Note: " + guardNote + "\n" + string(b), nil
				}
				return string(b), nil
			},
		},
		&tools.Tool{
			Name: "web_extract_structured", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "Read what a page already says about itself in machine-readable form, without any model call: OpenGraph / meta tags, JSON-LD (products, articles, events, videos, recipes…), microdata, JSON embedded in the page (Next.js __NEXT_DATA__, Nuxt, window.__STATE__, script tags), tables, feed links and the main article text with author and date. Use it before web_extract: if the data you need is here, you have it exactly. sections limits the output.",
			Params: tools.Obj("url",
				tools.Str("url", "http(s) URL"),
				tools.StrList("sections", "any of: meta, json_ld, microdata, embedded, tables, feeds, article (default: all)"),
				tools.Enum("render", "auto (default) | http | browser | flare | acf", "auto", "http", "browser", "flare", "acf"),
				tools.Bool("capture", "also record the JSON API responses the page loads itself (needs the browser; finds data that is not in the HTML)"),
				tools.Int("max_chars", "output budget (default 16000)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL      string   `json:"url"`
					Sections []string `json:"sections"`
					Render   string   `json:"render"`
					Capture  bool     `json:"capture"`
					MaxChars int      `json:"max_chars"`
				}](raw)
				if err != nil {
					return "", err
				}
				guardNote, gerr := s.fetchBefore(ctx, env, a.URL)
				if gerr != nil {
					return "", gerr
				}
				page, capt, err := s.fetchMaybeCapture(ctx, a.URL, a.Render, a.Capture)
				pstatus := 0
				if page != nil {
					pstatus = page.Status
				}
				if n := s.fetchAfter(env.RunID, a.URL, pstatus, err); n != "" {
					guardNote = strings.TrimSpace(guardNote + " " + n)
				}
				_ = guardNote
				if err != nil {
					return "", err
				}
				if page.Status/100 != 2 {
					return "", fmt.Errorf("page returned HTTP %d", page.Status)
				}
				st, err := ExtractStructured(page)
				if err != nil {
					return "", err
				}
				return renderStructured(st, capt, a.Sections, a.MaxChars, page), nil
			},
		},
		&tools.Tool{
			Name: "web_extract_media", Category: "web", Base: true, Risk: tools.RiskRead, Untrusted: true, BigResult: true,
			Description: "List the images, videos, audio, streams (HLS .m3u8 / DASH .mpd), embedded players and downloadable files of a page, with absolute URLs, sizes, alt text and where each was found. capture=true also records what the page's player requests over the network — often the only place a stream URL appears. Use download_start (or code_shell with yt-dlp for video sites) to fetch what you pick.",
			Params: tools.Obj("url",
				tools.Str("url", "http(s) URL"),
				tools.StrList("kinds", "images, video, audio, streams, embeds, files (default: all)"),
				tools.Int("min_width", "skip images known to be narrower than this (icons, thumbnails)"),
				tools.Enum("render", "auto (default) | http | browser | flare | acf", "auto", "http", "browser", "flare", "acf"),
				tools.Bool("capture", "record the page's network traffic in the browser to find stream / video URLs"),
				tools.Int("limit", "max items (default 80)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL      string   `json:"url"`
					Kinds    []string `json:"kinds"`
					MinWidth int      `json:"min_width"`
					Render   string   `json:"render"`
					Capture  bool     `json:"capture"`
					Limit    int      `json:"limit"`
				}](raw)
				if err != nil {
					return "", err
				}
				guardNote, gerr := s.fetchBefore(ctx, env, a.URL)
				if gerr != nil {
					return "", gerr
				}
				page, capt, err := s.fetchMaybeCapture(ctx, a.URL, a.Render, a.Capture)
				pstatus := 0
				if page != nil {
					pstatus = page.Status
				}
				if n := s.fetchAfter(env.RunID, a.URL, pstatus, err); n != "" {
					guardNote = strings.TrimSpace(guardNote + " " + n)
				}
				_ = guardNote
				if err != nil {
					return "", err
				}
				if page.Status/100 != 2 {
					return "", fmt.Errorf("page returned HTTP %d", page.Status)
				}
				items, err := ExtractMedia(page, a.MinWidth)
				if err != nil {
					return "", err
				}
				if capt != nil {
					for _, u := range capt.Media {
						k := kindOfURL(u)
						if k == "" {
							k = "stream"
						}
						items = append(items, MediaItem{Kind: k, URL: u, Found: "network"})
					}
				}
				items = FilterMedia(items, a.Kinds)
				if a.Limit <= 0 || a.Limit > 300 {
					a.Limit = 80
				}
				more := 0
				if len(items) > a.Limit {
					more, items = len(items)-a.Limit, items[:a.Limit]
				}
				out := map[string]any{"page": page.FinalURL, "count": len(items), "items": items}
				if more > 0 {
					out["more"] = fmt.Sprintf("%d more not shown: narrow with kinds or min_width", more)
				}
				b, _ := json.MarshalIndent(out, "", " ")
				return string(b), nil
			},
		},
	)
}

// fetchMaybeCapture fetches a page; with capture it goes through the browser and also returns the network capture.
func (s *Service) fetchMaybeCapture(ctx context.Context, rawURL, render string, capture bool) (*Page, *Capture, error) {
	if capture {
		return s.Fetcher.CaptureFetch(ctx, rawURL, "", 0)
	}
	p, err := s.Fetcher.Fetch(ctx, rawURL, render, "", 0)
	return p, nil, err
}

// renderStructured formats structured data as JSON within a size budget, trimming the biggest sections first.
func renderStructured(st *Structured, capt *Capture, sections []string, budget int, page *Page) string {
	if budget <= 0 || budget > 60000 {
		budget = 16000
	}
	want := map[string]bool{}
	for _, x := range sections {
		want[strings.ToLower(strings.TrimSpace(x))] = true
	}
	on := func(k string) bool { return len(want) == 0 || want[k] }
	out := map[string]any{"url": page.FinalURL}
	if page.Via != "" {
		out["fetched_via"] = page.Via
	}
	if page.Via == "archive" {
		out["archive_source"] = page.ArchiveSource
		out["archive_url"] = page.ArchiveURL
		out["archive_timestamp"] = page.ArchiveTimestamp
		if page.ArchiveCollection != "" {
			out["archive_collection"] = page.ArchiveCollection
		}
		out["original_url"] = page.URL
		out["warning"] = "Historical snapshot; content may be stale"
	}
	if st.Title != "" {
		out["title"] = st.Title
	}
	if st.Description != "" {
		out["description"] = st.Description
	}
	if st.Canonical != "" {
		out["canonical"] = st.Canonical
	}
	if on("meta") && len(st.Meta) > 0 {
		out["meta"] = st.Meta
	}
	if on("json_ld") && len(st.JSONLD) > 0 {
		out["json_ld"] = st.JSONLD
	}
	if on("microdata") && len(st.Microdata) > 0 {
		out["microdata"] = st.Microdata
	}
	if on("embedded") && len(st.Embedded) > 0 {
		out["embedded"] = st.Embedded
	}
	if on("tables") && len(st.Tables) > 0 {
		out["tables"] = st.Tables
	}
	if on("feeds") && len(st.Feeds) > 0 {
		out["feeds"] = st.Feeds
	}
	if on("article") && st.Article != nil {
		out["article"] = st.Article
	}
	if capt != nil {
		out["network"] = map[string]any{"requests": capt.Requests, "json": capt.JSON, "media": capt.Media}
	}
	b, _ := json.MarshalIndent(out, "", " ")
	if len(b) <= budget {
		return string(b)
	}
	// too big: shrink the heavy sections one by one (article text, embedded, network, tables) until it fits
	for _, k := range []string{"article", "network", "embedded", "tables", "json_ld", "microdata"} {
		if v, ok := out[k]; ok {
			vb, _ := json.Marshal(v)
			if len(vb) > 1500 {
				out[k] = fmt.Sprintf("(omitted: %d bytes — ask for it alone with sections=[%q] and a larger max_chars)", len(vb), k)
				b, _ = json.MarshalIndent(out, "", " ")
				if len(b) <= budget {
					return string(b)
				}
			}
		}
	}
	return string(b[:budget]) + "\n…[truncated]"
}

func renderPage(p *Page, format string) (body, title string) {
	// a PDF has no HTML to render: extract its text instead of handing the model
	// raw binary (every format gets the text — html/dom/links make no sense for a
	// PDF, and the extracted text is strictly more useful than the bytes)
	if isPDF(p) {
		txt, err := pdfText(p)
		if err != nil {
			return fmt.Sprintf("(a PDF was fetched but could not be read: %s)", err.Error()), ""
		}
		if txt == "" {
			return "(the PDF was fetched but has no selectable text — it may be scanned images)", ""
		}
		return txt, ""
	}
	isHTML := strings.Contains(p.ContentType, "html") || strings.Contains(p.Body[:min(len(p.Body), 400)], "<html") || strings.Contains(p.Body[:min(len(p.Body), 400)], "<!DOCTYPE")
	if !isHTML {
		return p.Body, ""
	}
	// markdown and text render through wextract: its DOM walk drops nav, footer,
	// asides and forms wholesale and emits GFM tables, so the model reads content
	// instead of boilerplate. html, dom and links are structured output the caller
	// wants verbatim — those keep the local htmlx tree.
	if format == "text" {
		r := render.PageOpts([]byte(p.Body), p.FinalURL, false)
		return r.MD, r.Title
	}
	if format == "" || format == "markdown" {
		r := render.Page([]byte(p.Body), p.FinalURL)
		return r.MD, r.Title
	}
	doc, err := Parse(p.Body)
	if err != nil {
		return p.Body, ""
	}
	base, _ := url.Parse(p.FinalURL)
	title = Title(doc)
	switch format {
	case "html":
		return Compact(doc, base), title
	case "dom":
		return DOMJSON(BuildDOM(doc, DOMOptions{Base: base, KeepAttrs: []string{"href", "src", "alt", "title", "id", "class", "datetime", "name", "content"}})), title
	case "links":
		var sb strings.Builder
		for _, l := range Links(doc, base) {
			fmt.Fprintf(&sb, "%s — %s\n", l[0], l[1])
		}
		return sb.String(), title
	}
	r := render.Page([]byte(p.Body), p.FinalURL)
	return r.MD, r.Title
}

// RenderText renders a fetched page as plain readable text (used by watchers).
func RenderText(p *Page) (string, string) { return renderPage(p, "text") }

func archiveProvenance(page *Page) string {
	stamp := page.ArchiveTimestamp
	if stamp == "" {
		stamp = "unknown"
	}
	return fmt.Sprintf("Archive: %s\nArchive URL: %s\nOriginal URL: %s\nCapture timestamp: %s\nArchive collection: %s\nNote: historical snapshot; content may be stale.\n", page.ArchiveSource, page.ArchiveURL, page.URL, stamp, page.ArchiveCollection)
}
