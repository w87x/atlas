package jackett

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"atlas/internal/settings"
	"atlas/internal/tools"
)

// Limit handling: an agent rarely needs more than a handful of candidates.
const (
	defaultLimit = 5
	maxLimit     = 50
)

// trailer is the standing instruction appended to every successful output.
const trailer = "Pass the t:… token as ds_add's uri."

// categoryAliases maps friendly names to Torznab numeric category IDs.
var categoryAliases = map[string]int{
	"movies":         2000,
	"tv":             5000,
	"music":          3000,
	"music_lossless": 3040,
	"books":          7000,
	"pc":             4000,
}

// categoryAliasList is folded into the tool description.
const categoryAliasList = "movies=2000, tv=5000, music=3000, music_lossless=3040, books=7000, pc=4000"

// torrentSearchArgs is the tool's input. URI (+Name) stage a torrent the
// caller already has; the rest drive a search.
type torrentSearchArgs struct {
	Query      string `json:"query"`
	Category   string `json:"category"`
	Indexer    string `json:"indexer"`
	Limit      int    `json:"limit"`
	MinSeeders int    `json:"min_seeders"`
	URI        string `json:"uri"`
	Name       string `json:"name"`
}

// searchParams is the normalized form of a search request.
type searchParams struct {
	query      string
	indexer    string // "" or "all" → fan out over every configured tracker
	limit      int
	minSeeders int
	catID      int
}

// RegisterTools installs the torrent_search tool.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(&tools.Tool{
		Name:      "torrent_search",
		Category:  "jackett",
		Risk:      tools.RiskRead,
		Untrusted: true, // tracker content originates outside the trust boundary
		Timeout:   4 * time.Minute,
		Description: "Search torrent trackers through the local Jackett instance and return the healthiest " +
			"torrents as short t: tokens — pass one as ds_add's uri (Synology). Raw magnets and tracker links " +
			"never appear in the conversation: the token is staged in-process and the NAS pulls from Jackett itself. " +
			"The default indexer \"all\" fans out a request per configured tracker, each on its own deadline, so a " +
			"slow or dead tracker becomes a warning line instead of a stalled search. Results are sorted by seeders, " +
			"most first. category accepts a numeric Torznab ID or one of these aliases: " + categoryAliasList + ".",
		Params: tools.Obj("",
			tools.Str("query", "Search query string."),
			tools.Str("category", "Torznab category: a numeric ID or an alias ("+categoryAliasList+")."),
			tools.Str("indexer", "A specific Jackett indexer ID to search instead of all of them."),
			tools.Int("limit", "Maximum results to return (default 5, max 50)."),
			tools.Int("min_seeders", "Exclude results below this seeder count (default 0)."),
			tools.Str("uri", "Stage this single magnet or Jackett link you already have, instead of searching."),
			tools.Str("name", "Display name, when staging a single uri."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[torrentSearchArgs](raw)
			if err != nil {
				return "", err
			}
			return s.run(ctx, a)
		},
	})
}

// run is the tool body: configure, stage a bare uri or search, then render.
func (s *Service) run(ctx context.Context, a torrentSearchArgs) (string, error) {
	cfg, err := s.config(ctx)
	if err != nil {
		return "", err
	}

	// A bare uri is still accepted for staging something the caller already
	// has in hand (a magnet pasted by a human, say).
	if uri := strings.TrimSpace(a.URI); uri != "" {
		return s.stageSingle(uri, strings.TrimSpace(a.Name))
	}

	if strings.TrimSpace(a.Query) == "" {
		return "", errors.New("query is required (or pass uri to stage one you already have)")
	}

	limit := a.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	p := searchParams{
		query:      strings.TrimSpace(a.Query),
		indexer:    strings.TrimSpace(a.Indexer),
		limit:      limit,
		minSeeders: a.MinSeeders,
		catID:      resolveCategory(a.Category),
	}

	// The whole search — discovery plus fan-out — is capped by
	// TimeoutSeconds; each individual indexer by IndexerTimeoutSeconds.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()

	hc := httpClient(cfg)
	results, warnings, err := s.search(ctx, hc, cfg, p)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	n := 0
	for _, r := range results {
		uri := r.MagnetUri
		if uri == "" {
			uri = r.Link
		}
		title := strings.TrimSpace(r.Title)
		if uri == "" || title == "" {
			continue // nothing usable to stage
		}
		n++
		fmt.Fprintf(&sb, "%d. %s — %s [%s]\n", n, title, meta(r), s.Links.Stage(uri, title))
	}
	if n == 0 {
		sb.WriteString("No results.\n")
	} else {
		sb.WriteString(trailer + "\n")
	}
	if len(warnings) > 0 {
		sb.WriteString("\nWarnings:\n")
		for _, w := range warnings {
			sb.WriteString("- " + w + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// meta renders the size/seeders/tracker/date segment of a result line.
func meta(r apiResult) string {
	parts := []string{humanSize(r.Size), fmt.Sprintf("%d seeders", r.Seeders)}
	if r.Tracker != "" {
		parts = append(parts, r.Tracker)
	}
	if d := shortDate(r.PublishDate); d != "" {
		parts = append(parts, d)
	}
	return strings.Join(parts, ", ")
}

// search merges one indexer's or all indexers' results, applies the
// min_seeders filter, sorts by seeders descending and caps at limit.
func (s *Service) search(ctx context.Context, hc *http.Client, cfg settings.Jackett, p searchParams) ([]apiResult, []string, error) {
	if s.Sim {
		return s.simSearch(p), nil, nil
	}
	var results []apiResult
	var warnings []string
	if p.indexer != "" && p.indexer != "all" {
		res, err := searchIndexer(ctx, hc, cfg, p.indexer, p.query, p.catID)
		if err != nil {
			return nil, nil, fmt.Errorf("indexer %s: %w", p.indexer, err)
		}
		results = res
	} else {
		indexers, err := s.discover(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		results, warnings = fanOut(ctx, hc, cfg, indexers, p.query, p.catID)
	}

	if p.minSeeders > 0 {
		filtered := results[:0]
		for _, r := range results {
			if r.Seeders >= p.minSeeders {
				filtered = append(filtered, r)
			}
		}
		results = filtered
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Seeders > results[j].Seeders })

	if len(results) > p.limit {
		results = results[:p.limit]
	}
	return results, warnings, nil
}

// fanOut sends one concurrent request per indexer, each bounded by
// cfg.IndexerTimeoutSeconds, instead of one combined Jackett-side request that
// waits on the slowest tracker. A slow or dead indexer is dropped with a
// warning; every other indexer's results still come back.
func fanOut(ctx context.Context, hc *http.Client, cfg settings.Jackett, indexers []struct{ ID, Name string }, query string, catID int) ([]apiResult, []string) {
	type outcome struct {
		id      string
		results []apiResult
		err     error
	}
	ch := make(chan outcome, len(indexers))

	perIndexer := time.Duration(cfg.IndexerTimeoutSeconds) * time.Second
	var wg sync.WaitGroup
	for _, ix := range indexers {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			// A panic in a fan-out goroutine would take the whole process
			// down — convert it into a per-indexer warning instead.
			defer func() {
				if r := recover(); r != nil {
					ch <- outcome{id: id, err: fmt.Errorf("panic: %v", r)}
				}
			}()
			ictx, cancel := context.WithTimeout(ctx, perIndexer)
			defer cancel()
			res, err := searchIndexer(ictx, hc, cfg, id, query, catID)
			if err != nil {
				ch <- outcome{id: id, err: err}
				return
			}
			ch <- outcome{id: id, results: res}
		}(ix.ID)
	}
	wg.Wait()
	close(ch)

	var all []apiResult
	var warnings []string
	for o := range ch {
		if o.err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", o.id, o.err))
			continue
		}
		all = append(all, o.results...)
	}
	return all, warnings
}

// stageSingle stages a URI the caller already has. Staging is in-process by
// design — no fetch, no sniffing: the download side pulls from Jackett itself.
func (s *Service) stageSingle(uri, name string) (string, error) {
	switch {
	case strings.HasPrefix(uri, "magnet:"),
		strings.HasPrefix(uri, "http://"),
		strings.HasPrefix(uri, "https://"):
	default:
		return "", fmt.Errorf("uri must be a magnet: or http(s):// URL, got %.40q", uri)
	}
	if name == "" {
		name = guessName(uri)
	}
	token := s.Links.Stage(uri, name)
	return fmt.Sprintf("Staged %s [%s].\n%s", name, token, trailer), nil
}

// guessName pulls a display name out of a magnet's dn parameter, or falls back
// to the last path segment of a link.
func guessName(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		return "torrent"
	}
	if strings.HasPrefix(uri, "magnet:") {
		if dn := u.Query().Get("dn"); dn != "" {
			return dn
		}
		return "magnet"
	}
	if base := path.Base(u.Path); base != "" && base != "/" && base != "." {
		return base
	}
	return "torrent"
}

// resolveCategory maps an alias or a numeric ID to a Torznab category;
// anything unrecognized (including blank) searches every category.
func resolveCategory(s string) int {
	c := strings.ToLower(strings.TrimSpace(s))
	if c == "" {
		return 0
	}
	if id, ok := categoryAliases[c]; ok {
		return id
	}
	if n, err := strconv.Atoi(c); err == nil && n > 0 {
		return n
	}
	return 0
}

// humanSize renders a byte count in binary units, e.g. "2.1 GiB".
func humanSize(b int64) string {
	const unit = 1024
	if b <= 0 {
		return "?"
	}
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// shortDate trims a publish date to its day: Jackett emits RFC3339, but formats
// vary by indexer, so leading date-like strings are taken as-is.
func shortDate(s string) string {
	if len(s) >= 10 && s[0] >= '0' && s[0] <= '9' {
		return s[:10]
	}
	for _, layout := range []string{
		time.RFC3339,
		"Mon, 02 Jan 2006 15:04:05 -0700",
		"Mon, 02 Jan 2006 15:04:05 MST",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02")
		}
	}
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}
