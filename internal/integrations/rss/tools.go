package rss

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"assistant/internal/tools"
)

// RegisterTools installs the rss_* subscription tools (the one-shot rss_read
// preview tool stays in builtin and coexists). Reads are RiskRead; everything
// that changes subscriptions or read state is RiskWrite, with the routine
// dismissals (whats_new's own read-marking, mark_all_read) armed by default so
// reading the news never prompts. Feed content originates outside the trust
// boundary, so every tool that echoes any of it taints the turn.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "rss_add_feed", Category: "rss", Risk: tools.RiskWrite, Auto: true, Untrusted: true,
			Description: "Subscribe to an RSS or Atom feed. The feed is fetched immediately to validate the URL and " +
				"record its title; ALL items present at that moment are stored as already-read, so rss_whats_new " +
				"starts clean and reports only what the feed publishes from now on — subscribe first, ask what's new later. " +
				"name is an optional label the feed is shown under instead of its own title.",
			Params: tools.Obj("url",
				tools.Str("url", "Full URL of the RSS or Atom feed."),
				tools.Str("name", "Optional label to show the feed under (default: the feed's own title)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					URL  string `json:"url"`
					Name string `json:"name"`
				}](raw)
				if err != nil {
					return "", err
				}
				a.URL = strings.TrimSpace(a.URL)
				if !strings.HasPrefix(a.URL, "http://") && !strings.HasPrefix(a.URL, "https://") {
					return "", fmt.Errorf("url must start with http:// or https://")
				}
				return s.addFeed(ctx, a.URL, strings.TrimSpace(a.Name))
			},
		},

		&tools.Tool{
			Name: "rss_remove_feed", Category: "rss", Risk: tools.RiskWrite,
			Description: "Remove a tracked feed and all of its items (including read state — re-adding the feed starts its backlog over as read).",
			Params:      tools.Obj("feed", tools.Str("feed", "Feed URL or numeric feed ID.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Feed string `json:"feed"`
				}](raw)
				if err != nil {
					return "", err
				}
				return s.removeFeed(ctx, a.Feed)
			},
		},

		&tools.Tool{
			Name: "rss_list_feeds", Category: "rss", Risk: tools.RiskRead, Untrusted: true,
			Description: "List all tracked feeds with numeric ID, label, URL, total and unread item counts, and last-fetched time.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, _ json.RawMessage) (string, error) {
				return s.listFeeds(ctx)
			},
		},

		&tools.Tool{
			Name: "rss_whats_new", Category: "rss", Risk: tools.RiskWrite, Auto: true, Untrusted: true,
			Timeout: 5 * time.Minute,
			Description: "Refresh all feeds (or just one, with feed), then report unread items grouped by feed, newest first: " +
				"title, link, published date and a one-line summary. Unchanged feeds cost nothing (ETag / If-Modified-Since). " +
				"The reported items are marked read (mark_read=false leaves them unread), so each call moves on to the next batch — " +
				"this is how the user asks what happened since last time. Feeds that fail to refresh are listed at the end; the rest still report.",
			Params: tools.Obj("",
				tools.Int("limit", "Max items to return (default 30, max 100)."),
				tools.Str("feed", "Restrict to one feed: its URL or numeric ID. Omit to check all feeds."),
				tools.Bool("mark_read", "Mark the reported items read (default true)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Limit    int    `json:"limit"`
					Feed     string `json:"feed"`
					MarkRead *bool  `json:"mark_read"`
				}](raw)
				if err != nil {
					return "", err
				}
				markRead := true
				if a.MarkRead != nil {
					markRead = *a.MarkRead
				}
				return s.whatsNew(ctx, strings.TrimSpace(a.Feed), a.Limit, markRead)
			},
		},

		&tools.Tool{
			Name: "rss_mark_all_read", Category: "rss", Risk: tools.RiskWrite, Auto: true,
			Description: "Dismiss the unread backlog without reporting it: all items of one feed (URL or numeric ID), or of every feed when feed is omitted.",
			Params:      tools.Obj("", tools.Str("feed", "Feed URL or numeric ID. Omit for all feeds.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[struct {
					Feed string `json:"feed"`
				}](raw)
				if err != nil {
					return "", err
				}
				return s.markAllRead(ctx, strings.TrimSpace(a.Feed))
			},
		},
	)
}
