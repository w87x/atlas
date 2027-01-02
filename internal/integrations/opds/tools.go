package opds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"atlas/internal/settings"
	"atlas/internal/tools"
)

// opdsSearchArgs, opdsBrowseArgs and opdsBookArgs are the tools' inputs.
type (
	opdsSearchArgs struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	opdsBrowseArgs struct {
		Path string `json:"path"`
	}
	opdsBookArgs struct {
		Book string `json:"book"`
	}
)

// RegisterTools installs the opds_* catalog tools. Every one is a read whose
// output is text fetched from the catalog: RiskRead throughout, Untrusted so
// remote content taints the turn.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "opds_search", Category: "opds", Risk: tools.RiskRead, Untrusted: true,
			Description: "Search the e-book library's OPDS catalog for books by title or author text. " +
				"Each result lists title, authors, genres, a short summary and direct download links per format " +
				"(epub, fb2, pdf…); result pages are followed up to three. opds_list_shelves/opds_browse explore by " +
				"section instead when the catalog has no search.",
			Params: tools.Obj("query",
				tools.Str("query", "Title or author text to search for."),
				tools.Int("limit", "Maximum results (default 15, max 40)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[opdsSearchArgs](raw)
				if err != nil {
					return "", err
				}
				return s.searchTool(ctx, a.Query, a.Limit)
			},
		},

		&tools.Tool{
			Name: "opds_list_shelves", Category: "opds", Risk: tools.RiskRead, Untrusted: true,
			Description: "List the OPDS catalog's root shelves and sections (genres, authors, series…), " +
				"each with the path to drill into with opds_browse. The first stop for \"what's in my library\" " +
				"questions.",
			Params: tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				return s.shelvesTool(ctx)
			},
		},

		&tools.Tool{
			Name: "opds_browse", Category: "opds", Risk: tools.RiskRead, Untrusted: true,
			Description: "Browse one OPDS feed by path: a navigation feed lists its sections with their own " +
				"paths, a book feed lists books with a short summary and download links per format — and a " +
				"“More:” line when another page follows (browse that path for the next page). Empty path = " +
				"the catalog root.",
			Params: tools.Obj("",
				tools.Str("path", "Path from opds_list_shelves/opds_browse output, or an absolute URL. Empty = catalog root."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[opdsBrowseArgs](raw)
				if err != nil {
					return "", err
				}
				return s.browseTool(ctx, a.Path)
			},
		},

		&tools.Tool{
			Name: "opds_get_book", Category: "opds", Risk: tools.RiskRead, Untrusted: true,
			Description: "Show one book's full record from a detail path or URL printed by opds_browse or " +
				"opds_search: authors, genres, the whole description and every downloadable format's URL. " +
				"The book itself is never downloaded — the URL is the deliverable.",
			Params: tools.Obj("book",
				tools.Str("book", "A book detail path (relative to the catalog) or absolute URL, as shown by opds_browse/opds_search."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[opdsBookArgs](raw)
				if err != nil {
					return "", err
				}
				return s.bookTool(ctx, a.Book)
			},
		},
	)
}

// prepare runs the config/client prefix every tool shares.
func (s *Service) prepare(ctx context.Context) (settings.Opds, *http.Client, error) {
	cfg, err := s.config(ctx)
	if err != nil {
		return cfg, nil, err
	}
	return cfg, httpClient(cfg), nil
}

// searchTool handles opds_search: resolve the catalog's search template,
// swap in the query and follow rel="next" pages up to searchMaxPages
// (the module's flow), then render the books.
func (s *Service) searchTool(ctx context.Context, query string, limit int) (string, error) {
	cfg, hc, err := s.prepare(ctx)
	if err != nil {
		return "", err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is required")
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	root, err := s.ensureRoot(ctx, hc, cfg)
	if err != nil {
		return "", fmt.Errorf("OPDS catalog: %w", err)
	}
	if root.searchTemplate == "" {
		return "", errors.New("the catalog does not advertise a search endpoint — use opds_list_shelves and opds_browse instead")
	}

	feedURL := searchURL(root.searchTemplate, query, cfg.URL)
	var entries []atomEntry
	for page := 0; page < searchMaxPages && len(entries) < limit; page++ {
		feed, err := s.fetchFeed(ctx, hc, cfg, feedURL)
		if err != nil {
			if page == 0 {
				return "", fmt.Errorf("search failed: %w", err)
			}
			break
		}
		entries = append(entries, feed.Entries...)
		next := feed.nextURL()
		if next == "" {
			break
		}
		feedURL = resolveHrefAgainst(next, cfg.URL)
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}

	if len(entries) == 0 {
		return fmt.Sprintf("No books found for %q.", query), nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "OPDS search %q — %d books:\n\n", query, len(entries))
	writeBookList(&sb, entries, cfg.URL, listSummaryRunes)
	return strings.TrimRight(sb.String(), "\n"), nil
}

// shelvesTool handles opds_list_shelves: the cached root feed's sections.
func (s *Service) shelvesTool(ctx context.Context) (string, error) {
	cfg, hc, err := s.prepare(ctx)
	if err != nil {
		return "", err
	}
	root, err := s.ensureRoot(ctx, hc, cfg)
	if err != nil {
		return "", fmt.Errorf("OPDS catalog: %w", err)
	}
	if len(root.sections) == 0 {
		return fmt.Sprintf("%s has no browsable sections.", rootTitle(root, cfg)), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s — shelves and sections:\n\n", rootTitle(root, cfg))
	for _, sec := range root.sections {
		fmt.Fprintf(&sb, "• %s — %s\n", sec.Title, sec.Path)
	}
	sb.WriteString("\nBrowse one with opds_browse; search by title or author with opds_search.")
	return sb.String(), nil
}

// rootTitle renders the catalog's name, falling back to its URL.
func rootTitle(root *rootFeed, cfg settings.Opds) string {
	if strings.TrimSpace(root.title) != "" {
		return root.title
	}
	return cfg.URL
}

// browseTool handles opds_browse: fetch the feed at path (or the root) and
// render it by kind — sections for navigation, books for acquisition feeds —
// with the module's rel="next" surfaced as a More line.
func (s *Service) browseTool(ctx context.Context, path string) (string, error) {
	cfg, hc, err := s.prepare(ctx)
	if err != nil {
		return "", err
	}
	feedURL := cfg.URL
	if path = strings.TrimSpace(path); path != "" {
		feedURL = resolveHrefAgainst(path, cfg.URL)
	}
	feed, err := s.fetchFeed(ctx, hc, cfg, feedURL)
	if err != nil {
		return "", fmt.Errorf("browse failed: %w", err)
	}

	var sb strings.Builder
	if feedIsAcquisition(feed) {
		books := make([]book, 0, len(feed.Entries))
		for _, e := range feed.Entries {
			books = append(books, entryToBook(e, cfg.URL))
		}
		fmt.Fprintf(&sb, "%s — %d books:\n\n", feedTitle(feed, feedURL), len(books))
		writeBooks(&sb, books, listSummaryRunes)
	} else {
		var sections []navSection
		for _, e := range feed.Entries {
			if href, ok := entryNavPath(e, cfg.URL); ok {
				sections = append(sections, navSection{Title: strings.TrimSpace(e.Title), Path: href})
			}
		}
		if len(sections) == 0 {
			return fmt.Sprintf("%s has no entries.", feedTitle(feed, feedURL)), nil
		}
		fmt.Fprintf(&sb, "%s — %d sections:\n\n", feedTitle(feed, feedURL), len(sections))
		for _, sec := range sections {
			fmt.Fprintf(&sb, "• %s — %s\n", sec.Title, sec.Path)
		}
	}
	if next := feed.nextURL(); next != "" {
		fmt.Fprintf(&sb, "\nMore: %s", resolveHrefAgainst(next, cfg.URL))
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// feedTitle renders a feed's name, falling back to its URL.
func feedTitle(feed *atomFeed, feedURL string) string {
	if strings.TrimSpace(feed.Title) != "" {
		return feed.Title
	}
	return feedURL
}

// bookTool handles opds_get_book: fetch the feed at the given detail link and
// render its acquisition entries in full — the whole description, every
// format's URL. A navigation feed gets guidance instead of a book.
func (s *Service) bookTool(ctx context.Context, detail string) (string, error) {
	cfg, hc, err := s.prepare(ctx)
	if err != nil {
		return "", err
	}
	if detail = strings.TrimSpace(detail); detail == "" {
		return "", errors.New("a book detail path or URL (from opds_browse/opds_search output) is required")
	}
	feedURL := resolveHrefAgainst(detail, cfg.URL)
	feed, err := s.fetchFeed(ctx, hc, cfg, feedURL)
	if err != nil {
		return "", fmt.Errorf("book feed failed: %w", err)
	}

	books := make([]book, 0, len(feed.Entries))
	for _, e := range feed.Entries {
		if len(acquisitionLinks(e.Links)) > 0 {
			books = append(books, entryToBook(e, cfg.URL))
		}
	}
	switch {
	case len(books) > 0:
		shown := books
		if len(shown) > bookDetailLimit {
			shown = shown[:bookDetailLimit]
		}
		var sb strings.Builder
		for i, b := range shown {
			if i > 0 {
				sb.WriteString("\n")
			}
			writeBookBlock(&sb, b, detailSummaryRunes)
		}
		if left := len(books) - len(shown); left > 0 {
			sb.WriteString("\n")
			fmt.Fprintf(&sb, "(+%d more books in this feed — opds_browse lists them.)", left)
		}
		return strings.TrimRight(sb.String(), "\n"), nil
	case len(feed.Entries) > 0:
		return "", fmt.Errorf("%q is a section (%s), not a book — opds_browse it to list its books", detail, feedTitle(feed, feedURL))
	default:
		return "", fmt.Errorf("no book entries at %q — use opds_search or opds_browse to find one", detail)
	}
}

// writeBookList renders a compact list of entries: book blocks in feed order.
func writeBookList(sb *strings.Builder, entries []atomEntry, base string, summaryRunes int) {
	books := make([]book, 0, len(entries))
	for _, e := range entries {
		books = append(books, entryToBook(e, base))
	}
	writeBooks(sb, books, summaryRunes)
}

// writeBooks renders book blocks separated by blank lines.
func writeBooks(sb *strings.Builder, books []book, summaryRunes int) {
	for i, b := range books {
		if i > 0 {
			sb.WriteString("\n")
		}
		writeBookBlock(sb, b, summaryRunes)
	}
}

// writeBookBlock renders one book: title and authors, genres, download URLs
// by format, then the summary.
func writeBookBlock(sb *strings.Builder, b book, summaryRunes int) {
	line := b.Title
	if len(b.Authors) > 0 {
		line += " — " + strings.Join(b.Authors, ", ")
	}
	fmt.Fprintf(sb, "• %s\n", line)
	if len(b.Genres) > 0 {
		fmt.Fprintf(sb, "  Genres: %s\n", strings.Join(b.Genres, "; "))
	}
	if len(b.Download) > 0 {
		fmt.Fprintf(sb, "  Download: %s\n", formatDownloads(b.Download))
	}
	if b.Summary != "" {
		fmt.Fprintf(sb, "  %s\n", truncateRunes(b.Summary, summaryRunes))
	}
}

// formatDownloads renders a download map as "epub <url>; mobi <url>", formats
// sorted for stable output.
func formatDownloads(dl map[string]string) string {
	fmts := make([]string, 0, len(dl))
	for f := range dl {
		fmts = append(fmts, f)
	}
	sort.Strings(fmts)
	parts := make([]string, 0, len(fmts))
	for _, f := range fmts {
		parts = append(parts, f+" "+dl[f])
	}
	return strings.Join(parts, "; ")
}
