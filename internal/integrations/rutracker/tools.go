package rutracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/tools"
)

// Limit handling: an agent rarely needs more than a handful of candidates.
const (
	defaultLimit = 5
	maxLimit     = 50
)

// trailer is the standing instruction appended to every staged download — the
// same idiom the jackett tools use, so the model meets one pattern.
const trailer = "Pass the t:… token as the uri of ds_add."

// searchArgs is the rutracker_search input.
type searchArgs struct {
	Query      string `json:"query"`
	Limit      int    `json:"limit"`
	MinSeeders int    `json:"min_seeders"`
	Sort       string `json:"sort"`
}

// fetchArgs is the rutracker_fetch input.
type fetchArgs struct {
	TopicID int64  `json:"topic_id"`
	Name    string `json:"name"`
}

// RegisterTools installs the rutracker_search and rutracker_fetch tools.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(&tools.Tool{
		Name:      "rutracker_search",
		Category:  "rutracker",
		Risk:      tools.RiskRead,
		Untrusted: true, // tracker content originates outside the trust boundary
		Timeout:   90 * time.Second,
		Description: "Search rutracker.org torrents with the forum account from Settings → Integrations and list the " +
			"healthiest candidates: seeders, size, title, category and a topic id. No links are returned — pass the topic id " +
			"of the chosen torrent to rutracker_fetch, which stages it as a magnet behind a t: token for ds_add. " +
			"Results are already in the requested order on the site side; min_seeders trims the list further.",
		Params: tools.Obj("query",
			tools.Str("query", "Search query string."),
			tools.Int("limit", "Maximum results to return (default 5, max 50)."),
			tools.Int("min_seeders", "Exclude results below this seeder count (default 0)."),
			tools.Enum("sort", "Result ordering: seeds (default), date, size, downloads, title.",
				"seeds", "date", "size", "downloads", "title"),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[searchArgs](raw)
			if err != nil {
				return "", err
			}
			return s.runSearch(ctx, a)
		},
	})

	reg.Register(&tools.Tool{
		Name:      "rutracker_fetch",
		Category:  "rutracker",
		Risk:      tools.RiskRead,
		Untrusted: true,
		Timeout:   2 * time.Minute,
		Description: "Download the .torrent file of a rutracker topic id (from rutracker_search), read its info hash and " +
			"trackers, build the magnet and stage it as a short t: token. The magnet itself never appears here: pass the " +
			"token to ds_add (Synology) as the uri.",
		Params: tools.Obj("topic_id",
			tools.Int("topic_id", "Topic id of the torrent, as listed by rutracker_search."),
			tools.Str("name", "Display name, when the .torrent file carries none."),
		),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[fetchArgs](raw)
			if err != nil {
				return "", err
			}
			return s.runFetch(ctx, a)
		},
	})
}

// runSearch is the search tool body: validate, search, render.
func (s *Service) runSearch(ctx context.Context, a searchArgs) (string, error) {
	query := strings.TrimSpace(a.Query)
	if query == "" {
		return "", errors.New("query is required")
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}

	page, err := s.searchPage(ctx, SearchQuery{
		Query:      query,
		Limit:      limit,
		MinSeeders: a.MinSeeders,
		Sort:       sortKey(a.Sort),
	})
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	for i, r := range page.Results {
		fmt.Fprintf(&sb, "%d. %d seeders, %s — %s", i+1, r.Seeders, humanSize(r.Size), r.Title)
		if r.Category != "" {
			sb.WriteString(" (" + r.Category + ")")
		}
		fmt.Fprintf(&sb, " [topic %d]\n", r.TopicID)
	}
	if len(page.Results) == 0 {
		sb.WriteString("No results.\n")
	}
	if page.HasTotal {
		fmt.Fprintf(&sb, "\n%d results on the site in total.\n", page.Total)
	}
	sb.WriteString("\nPass the topic id of the chosen torrent to rutracker_fetch.\n")
	return strings.TrimRight(sb.String(), "\n"), nil
}

// runFetch is the fetch tool body: download, parse, stage.
func (s *Service) runFetch(ctx context.Context, a fetchArgs) (string, error) {
	if s.Links == nil {
		// ext.go builds the service together with the shared link store; a
		// nil store means the wiring was skipped or hand-built wrong.
		return "", errors.New("internal wiring error: the rutracker service has no link store")
	}
	if a.TopicID <= 0 {
		return "", errors.New("topic_id is required")
	}

	body, err := s.fetch(ctx, a.TopicID)
	if err != nil {
		return "", err
	}
	meta, err := parseTorrent(body)
	if err != nil {
		return "", fmt.Errorf("the download of topic %d is not a bencoded .torrent file: %w", a.TopicID, err)
	}

	// The name in the file wins; the optional argument is the fallback for
	// files that carry none, and the topic id is the last resort.
	name := meta.Name
	if name == "" {
		name = strings.TrimSpace(a.Name)
	}
	if name == "" {
		name = fmt.Sprintf("rutracker topic %d", a.TopicID)
	}

	magnet := BuildMagnet(meta.InfoHash, name, meta.Trackers)
	token := s.Links.Stage(magnet, name)
	return fmt.Sprintf("Staged %s [%s].\n%s", name, token, trailer), nil
}

// humanSize renders a byte count in binary units, e.g. "2.1 GiB". The
// jackett package keeps an identical unexported helper; the two integrations
// stay independent of each other, so the few lines are repeated rather than
// shared through a new package for one formatting function.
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
