package tvmaze

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"atlas/internal/tools"
)

// errEmptyWatchlist points the model at tv_add_show when nothing is tracked.
var errEmptyWatchlist = errors.New("no shows are tracked yet — add one with tv_add_show")

// tvSearchArgs, tvShowArgs and tvScheduleArgs are the tools' inputs.
type (
	tvSearchArgs struct {
		Query string `json:"query"`
	}
	tvShowArgs struct {
		Show string `json:"show"`
	}
	tvScheduleArgs struct {
		Days int `json:"days"`
	}
)

// RegisterTools installs the tv_* watchlist tools. Reads are RiskRead; the two
// watchlist edits only touch local state, so like memory's local writes they
// are RiskWrite armed by default. Tools whose output is text fetched from the
// API are Untrusted: that content sits outside the trust boundary.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "tv_search", Category: "tvmaze", Risk: tools.RiskRead, Untrusted: true,
			Description: "Search TVMaze for a TV show by name. Returns up to five fuzzy matches with ID, status, " +
				"network and premiere date; the first is the best match, and tv_add_show accepts that ID or the exact " +
				"name. Use it before adding when a title may be ambiguous, or when the automatic best match looks wrong.",
			Params: tools.Obj("query", tools.Str("query", "Show name to search for.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[tvSearchArgs](raw)
				if err != nil {
					return "", err
				}
				return s.searchShows(ctx, a.Query)
			},
		},

		&tools.Tool{
			Name: "tv_add_show", Category: "tvmaze", Risk: tools.RiskWrite, Auto: true, Untrusted: true,
			Description: "Add a TV show to the tracked watchlist, by name (TVMaze's best search match) or by " +
				"TVMaze ID. Persists immediately, keyed by the ID so the show survives renames. Use tv_search first " +
				"when a name may be ambiguous.",
			Params: tools.Obj("show", tools.Str("show", "Show name or TVMaze ID to add.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[tvShowArgs](raw)
				if err != nil {
					return "", err
				}
				return s.addShow(ctx, a.Show)
			},
		},

		&tools.Tool{
			Name: "tv_remove_show", Category: "tvmaze", Risk: tools.RiskWrite, Auto: true,
			Description: "Remove a show from the tracked watchlist by TVMaze ID or by name (substring, " +
				"case-insensitive). Use tv_list_shows to see the current shows.",
			Params: tools.Obj("show", tools.Str("show", "TVMaze ID or show name to remove.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[tvShowArgs](raw)
				if err != nil {
					return "", err
				}
				return s.removeShow(ctx, a.Show)
			},
		},

		&tools.Tool{
			Name: "tv_list_shows", Category: "tvmaze", Risk: tools.RiskRead, Untrusted: true,
			Description: "List the currently tracked shows with their TVMaze IDs.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				return s.listShows(ctx)
			},
		},

		&tools.Tool{
			Name: "tv_get_next_episode", Category: "tvmaze", Risk: tools.RiskRead, Untrusted: true,
			Description: "Next upcoming episode for the tracked shows — or for a single show (tracked or not) " +
				"given by name or TVMaze ID: \"show, SxxEyy code, air date and a short summary\". Shows with nothing " +
				"upcoming say so. tv_list_shows shows what is currently tracked.",
			Params: tools.Obj("",
				tools.Str("show", "Optional: a single show, by TVMaze ID or name. Default: every tracked show."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[tvShowArgs](raw)
				if err != nil {
					return "", err
				}
				return s.nextEpisodeTool(ctx, a.Show)
			},
		},

		&tools.Tool{
			Name: "tv_get_schedule", Category: "tvmaze", Risk: tools.RiskRead, Untrusted: true,
			Description: "Episodes of the tracked shows airing in the next N days (default 30, max 365), " +
				"sorted by air date. tv_list_shows shows what is currently tracked.",
			Params: tools.Obj("",
				tools.Int("days", "Days ahead to look (default 30, max 365)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[tvScheduleArgs](raw)
				if err != nil {
					return "", err
				}
				days := 30
				if a.Days > 0 {
					days = min(a.Days, 365)
				}
				return s.schedule(ctx, days)
			},
		},
	)
}

// searchShows runs a name search and renders the matches, the first one marked
// as the best match (the one tv_add_show resolves to).
func (s *Service) searchShows(ctx context.Context, query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is required")
	}
	var results []searchResult
	if err := s.get(ctx, "/search/shows?q="+url.QueryEscape(query), &results); err != nil {
		return "", err
	}
	if len(results) == 0 {
		return fmt.Sprintf("No shows found for %q.", query), nil
	}
	if len(results) > 5 {
		results = results[:5]
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "TVMaze search results for %q:\n\n", query)
	for i, r := range results {
		sh := r.Show
		if i == 0 {
			fmt.Fprintf(&sb, "• %s  (ID %d) — best match\n", sh.Name, sh.ID)
		} else {
			fmt.Fprintf(&sb, "• %s  (ID %d)\n", sh.Name, sh.ID)
		}
		fmt.Fprintf(&sb, "  Status: %-12s Network: %s\n", sh.Status, networkName(sh))
		if sh.Premiered != "" {
			fmt.Fprintf(&sb, "  Premiered: %s\n", sh.Premiered)
		}
		if sh.Summary != "" {
			fmt.Fprintf(&sb, "  %s\n", truncate(stripHTML(sh.Summary), 160))
		}
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// addShow resolves a name or ID and records the show in the watchlist.
func (s *Service) addShow(ctx context.Context, show string) (string, error) {
	show = strings.TrimSpace(show)
	if show == "" {
		return "", errors.New("show name or ID is required")
	}
	sh, err := s.resolveOneShow(ctx, show)
	if err != nil {
		return "", err
	}
	added, err := s.addTracked(ctx, sh.ID, sh.Name)
	if err != nil {
		return "", err
	}
	if !added {
		return fmt.Sprintf("%s (ID %d) is already in the tracked list.", sh.Name, sh.ID), nil
	}
	return fmt.Sprintf("Added %s (ID %d) to tracked shows.", sh.Name, sh.ID), nil
}

// removeShow drops a show from the watchlist by ID or by name substring,
// matching the first tracked show either way.
func (s *Service) removeShow(ctx context.Context, show string) (string, error) {
	show = strings.TrimSpace(show)
	if show == "" {
		return "", errors.New("show name or ID is required")
	}
	tracked, err := s.listTracked(ctx)
	if err != nil {
		return "", err
	}
	id, _ := strconv.Atoi(show)
	for _, t := range tracked {
		if (id != 0 && t.ID == id) || strings.Contains(strings.ToLower(t.Name), strings.ToLower(show)) {
			removed, err := s.removeTracked(ctx, t.ID)
			if err != nil {
				return "", err
			}
			if !removed { // a concurrent removal won the race
				break
			}
			return fmt.Sprintf("Removed %s (ID %d) from tracked shows.", t.Name, t.ID), nil
		}
	}
	return "", fmt.Errorf("No tracked show matched %q. Use tv_list_shows to see current shows.", show)
}

// listShows renders the tracked shows, in the order they were added.
func (s *Service) listShows(ctx context.Context) (string, error) {
	tracked, err := s.listTracked(ctx)
	if err != nil {
		return "", err
	}
	if len(tracked) == 0 {
		return "No shows are currently tracked.", nil
	}
	var sb strings.Builder
	sb.WriteString("Currently tracked shows:\n\n")
	for i, t := range tracked {
		fmt.Fprintf(&sb, "  %d. %s  (ID %d)\n", i+1, t.Name, t.ID)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// nextEpisodeTool handles tv_get_next_episode: one named show, or the whole
// watchlist when no show is passed.
func (s *Service) nextEpisodeTool(ctx context.Context, show string) (string, error) {
	if show = strings.TrimSpace(show); show != "" {
		sh, err := s.resolveOneShow(ctx, show)
		if err != nil {
			return "", err
		}
		text, _ := s.nextEpisodeText(ctx, []trackedShow{{ID: sh.ID, Name: sh.Name}})
		return text, nil
	}
	tracked, err := s.listTracked(ctx)
	if err != nil {
		return "", err
	}
	if len(tracked) == 0 {
		return "", errEmptyWatchlist
	}
	text, anyFound := s.nextEpisodeText(ctx, tracked)
	if !anyFound {
		return "No upcoming episodes found for any of the tracked shows.", nil
	}
	return text, nil
}

// nextEpisodeText renders one text block per show — "• name / code airs date /
// summary" — or an explanatory line when a show fails to fetch or has nothing
// upcoming. It reports whether any show had an upcoming episode at all.
func (s *Service) nextEpisodeText(ctx context.Context, shows []trackedShow) (string, bool) {
	var sb strings.Builder
	anyFound := false
	for _, show := range shows {
		var sh tvShow
		if err := s.get(ctx, fmt.Sprintf("/shows/%d?embed=nextepisode", show.ID), &sh); err != nil {
			fmt.Fprintf(&sb, "• %s: could not fetch data (%v)\n\n", show.Name, err)
			continue
		}
		ep := sh.Embedded.NextEpisode
		if ep == nil {
			fmt.Fprintf(&sb, "• %s — no upcoming episodes (status: %s)\n\n", show.Name, sh.Status)
			continue
		}
		anyFound = true
		fmt.Fprintf(&sb, "• %s\n", show.Name)
		fmt.Fprintf(&sb, "  %s  airs %s\n", episodeCode(ep), ep.Airdate)
		if ep.Summary != "" {
			fmt.Fprintf(&sb, "  %s\n", truncate(stripHTML(ep.Summary), 200))
		}
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n"), anyFound
}

// schedule renders the tracked shows' episodes airing within the next days,
// grouped by date. Shows whose episode list cannot be fetched are skipped with
// a trailing warning line instead of dropping their episodes silently.
func (s *Service) schedule(ctx context.Context, days int) (string, error) {
	tracked, err := s.listTracked(ctx)
	if err != nil {
		return "", err
	}
	if len(tracked) == 0 {
		return "", errEmptyWatchlist
	}
	today := time.Now().Truncate(24 * time.Hour)
	cutoff := today.AddDate(0, 0, days)

	type entry struct {
		name string
		ep   tvEpisode
		date time.Time
	}
	var entries []entry
	var skipped []string
	for _, show := range tracked {
		var episodes []tvEpisode
		if err := s.get(ctx, fmt.Sprintf("/shows/%d/episodes", show.ID), &episodes); err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: %v", show.Name, err))
			continue
		}
		for _, ep := range episodes {
			if ep.Airdate == "" {
				continue
			}
			t, err := time.Parse("2006-01-02", ep.Airdate)
			if err != nil {
				continue
			}
			if !t.Before(today) && !t.After(cutoff) {
				entries = append(entries, entry{name: show.Name, ep: ep, date: t})
			}
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].date.Equal(entries[j].date) {
			return entries[i].name < entries[j].name
		}
		return entries[i].date.Before(entries[j].date)
	})

	var sb strings.Builder
	if len(entries) == 0 {
		fmt.Fprintf(&sb, "No episodes scheduled in the next %d days for tracked shows.\n", days)
	} else {
		fmt.Fprintf(&sb, "Upcoming episodes — next %d days:\n", days)
		var lastDate string
		for _, e := range entries {
			dateStr := e.date.Format("Mon Jan 02, 2006")
			if dateStr != lastDate {
				fmt.Fprintf(&sb, "\n%s\n", dateStr)
				lastDate = dateStr
			}
			fmt.Fprintf(&sb, "  • %-28s %s\n", e.name, episodeCode(&e.ep))
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintf(&sb, "\nWarnings:\n")
		for _, w := range skipped {
			fmt.Fprintf(&sb, "- %s\n", w)
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}
