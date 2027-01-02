// Package rss gives atlas persistent RSS/Atom subscriptions: tracked
// feeds and their items live in the app's database with per-item read state,
// so "what's new?" starts from the moment a feed was added — its existing
// backlog is inserted as already-read — and reports each item exactly once.
// Conditional fetching (ETag / If-Modified-Since) keeps refreshes cheap, and
// items without a GUID fall back to their link or a content hash so broken
// feeds cannot re-announce the same item forever.
package rss

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atlas/internal/settings"
)

// Limits for one whats_new report.
const (
	defaultWhatsNewLimit = 30
	maxWhatsNewLimit     = 100
)

// Service wires the rss_* tools to the app's database. The same web settings
// that govern the one-shot rss_read tool (Settings → Web → allow private)
// decide which feed URLs may be fetched.
type Service struct {
	DB       *pgxpool.Pool
	Settings *settings.Store
	// Sim: the runtime sim lane — feeds answer from fixtures (see sim.go).
	Sim bool
}

// New builds the service around the app's pool and settings store.
func New(db *pgxpool.Pool, st *settings.Store) *Service {
	return &Service{DB: db, Settings: st}
}

// allowPrivate reports whether web fetches may reach local/LAN addresses.
func (s *Service) allowPrivate(ctx context.Context) bool {
	if s.Settings == nil {
		return false
	}
	return settings.Load(ctx, s.Settings, settings.KeyWeb, settings.Web{}).AllowPrivate
}

// feedRef identifies one tracked feed for messages and per-feed operations.
type feedRef struct {
	id  int64
	url string
}

// addFeed subscribes to rawURL. The feed is fetched and parsed immediately,
// both to validate the URL and to record its title; all items present at that
// moment are stored as already-read, so whats_new reports only what the feed
// gains from here on instead of dumping its whole history. name, when given,
// is the label the feed is shown under (whats_new groups, list_feeds).
func (s *Service) addFeed(ctx context.Context, rawURL, name string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := s.fetchFeed(ctx, rawURL, "", "", s.allowPrivate(ctx))
	if err != nil {
		return "", fmt.Errorf("fetching %s: %w", rawURL, err)
	}

	var feedID int64
	err = s.DB.QueryRow(ctx, `
		INSERT INTO rss_feeds (url, title, name, etag, last_modified, last_fetched)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (url) DO UPDATE
		  SET title = EXCLUDED.title, name = EXCLUDED.name, etag = EXCLUDED.etag,
		      last_modified = EXCLUDED.last_modified, last_fetched = now()
		RETURNING id`,
		rawURL, parsed.Title, name, parsed.ETag, parsed.LastModified,
	).Scan(&feedID)
	if err != nil {
		return "", fmt.Errorf("rss: save feed: %w", err)
	}

	// The backlog starts read: re-adding an existing feed refills it too, so
	// a re-add after a break reports only what was published since.
	inserted, err := s.insertItems(ctx, feedID, parsed.Items, true)
	if err != nil {
		return "", fmt.Errorf("rss: save backlog: %w", err)
	}
	title := parsed.Title
	if title == "" {
		title = rawURL
	}
	return fmt.Sprintf("Added feed %q (id %d). Title: %q. %d existing items marked read; only items published after now will show up as new.",
		rawURL, feedID, title, inserted), nil
}

// removeFeed deletes a feed (by numeric ID or URL) and, via the cascade, all
// of its items.
func (s *Service) removeFeed(ctx context.Context, feedArg string) (string, error) {
	ref, err := s.resolveFeed(ctx, feedArg)
	if err != nil {
		return "", err
	}
	tag, err := s.DB.Exec(ctx, `DELETE FROM rss_feeds WHERE id = $1`, ref.id)
	if err != nil {
		return "", fmt.Errorf("rss: remove feed: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", fmt.Errorf("feed %q not found", feedArg)
	}
	return fmt.Sprintf("Removed feed %d (%s). Its items went with it.", ref.id, ref.url), nil
}

// listFeeds reports every tracked feed with its total and unread item counts.
func (s *Service) listFeeds(ctx context.Context) (string, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT f.id, COALESCE(NULLIF(f.name,''), NULLIF(f.title,''), f.url), f.url,
		       count(i.id) AS total,
		       count(i.id) FILTER (WHERE NOT i.read) AS unread,
		       f.last_fetched
		FROM rss_feeds f
		LEFT JOIN rss_items i ON i.feed_id = f.id
		GROUP BY f.id
		ORDER BY f.id`)
	if err != nil {
		return "", fmt.Errorf("rss: list feeds: %w", err)
	}
	defer rows.Close()

	type feedRow struct {
		id            int64
		display, url  string
		total, unread int64
		lastFetched   *time.Time
	}
	var feeds []feedRow
	for rows.Next() {
		var r feedRow
		if err := rows.Scan(&r.id, &r.display, &r.url, &r.total, &r.unread, &r.lastFetched); err != nil {
			return "", fmt.Errorf("rss: list feeds: %w", err)
		}
		feeds = append(feeds, r)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("rss: list feeds: %w", err)
	}
	if len(feeds) == 0 {
		return "No feeds tracked yet. Add one with rss_add_feed(url).", nil
	}

	var unreadTotal int64
	var sb strings.Builder
	for _, r := range feeds {
		unreadTotal += r.unread
		fetched := "never"
		if r.lastFetched != nil {
			fetched = r.lastFetched.Format(time.RFC3339)
		}
		fmt.Fprintf(&sb, "ID %d: %s\n  URL: %s\n  Items: %d total, %d unread\n  Last fetched: %s\n",
			r.id, r.display, r.url, r.total, r.unread, fetched)
	}
	if unreadTotal > 0 {
		fmt.Fprintf(&sb, "\n%d unread item(s) across your feeds — rss_summarize reports and dismisses them.", unreadTotal)
	} else {
		sb.WriteString("\nNo unread items — rss_summarize says so too, after refreshing every feed.")
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// feedForRefresh carries one feed's stored fetch state into a refresh.
type feedForRefresh struct {
	id                      int64
	url, etag, lastModified string
}

// refresh fetches one feed (feedArg: numeric ID or URL) or all of them, sends
// the stored validators, and inserts any new items as unread. Per-feed
// failures land in warnings and never abort the sweep — one dead feed must
// not hide the others' news.
func (s *Service) refresh(ctx context.Context, feedArg string) ([]string, error) {
	var feeds []feedForRefresh
	if feedArg != "" {
		ref, err := s.resolveFeed(ctx, feedArg)
		if err != nil {
			return nil, err
		}
		var f feedForRefresh
		if err := s.DB.QueryRow(ctx,
			`SELECT id, url, etag, last_modified FROM rss_feeds WHERE id = $1`, ref.id,
		).Scan(&f.id, &f.url, &f.etag, &f.lastModified); err != nil {
			return nil, fmt.Errorf("rss: load feed: %w", err)
		}
		feeds = append(feeds, f)
	} else {
		rows, err := s.DB.Query(ctx, `SELECT id, url, etag, last_modified FROM rss_feeds ORDER BY id`)
		if err != nil {
			return nil, fmt.Errorf("rss: list feeds for refresh: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var f feedForRefresh
			if err := rows.Scan(&f.id, &f.url, &f.etag, &f.lastModified); err != nil {
				return nil, fmt.Errorf("rss: list feeds for refresh: %w", err)
			}
			feeds = append(feeds, f)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("rss: list feeds for refresh: %w", err)
		}
	}

	allow := s.allowPrivate(ctx)
	var warnings []string
	for _, f := range feeds {
		if _, err := s.refreshOne(ctx, f, allow); err != nil {
			warnings = append(warnings, fmt.Sprintf("feed %d (%s): %v", f.id, f.url, err))
		}
	}
	return warnings, nil
}

// refreshOne fetches a single feed and inserts its new items. A 304 answer
// skips the insert entirely; stored validators are only replaced when the
// response actually carried new ones, so a 304 without headers cannot erode
// the ones we have.
func (s *Service) refreshOne(ctx context.Context, f feedForRefresh, allowPrivate bool) (int, error) {
	parsed, err := s.fetchFeed(ctx, f.url, f.etag, f.lastModified, allowPrivate)
	if err != nil {
		return 0, err
	}
	if _, err := s.DB.Exec(ctx, `
		UPDATE rss_feeds SET
			etag          = CASE WHEN $1 <> '' THEN $1 ELSE etag END,
			last_modified = CASE WHEN $2 <> '' THEN $2 ELSE last_modified END,
			title         = CASE WHEN $3 <> '' THEN $3 ELSE title END,
			last_fetched  = now()
		WHERE id = $4`,
		parsed.ETag, parsed.LastModified, parsed.Title, f.id); err != nil {
		return 0, fmt.Errorf("rss: update feed: %w", err)
	}
	if parsed.NotModified {
		return 0, nil
	}
	return s.insertItems(ctx, f.id, parsed.Items, false)
}

// insertItems stores new items in one statement (no per-item queries), leaving
// existing (feed_id, guid) rows untouched and returning how many it added.
func (s *Service) insertItems(ctx context.Context, feedID int64, items []parsedItem, read bool) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	guids := make([]string, len(items))
	titles := make([]string, len(items))
	urls := make([]string, len(items))
	published := make([]*time.Time, len(items))
	summaries := make([]string, len(items))
	for i, it := range items {
		guids[i], titles[i], urls[i], published[i], summaries[i] = it.GUID, it.Title, it.URL, it.Published, it.Summary
	}
	tag, err := s.DB.Exec(ctx, `
		INSERT INTO rss_items (feed_id, guid, title, url, published, summary, read)
		SELECT $1::bigint, t.guid, t.title, t.url, t.published, t.summary, $7::boolean
		FROM unnest($2::text[], $3::text[], $4::text[], $5::timestamptz[], $6::text[])
		  AS t(guid, title, url, published, summary)
		ON CONFLICT (feed_id, guid) DO NOTHING`,
		feedID, guids, titles, urls, published, summaries, read)
	if err != nil {
		return 0, fmt.Errorf("rss: insert items: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// itemRow is one reported item; feed is the feed's display name.
type itemRow struct {
	id                        int64
	feed, title, url, summary string
	published                 *time.Time
}

// whatsNew refreshes first (so the answer is current, not yesterday's), then
// reports unread items grouped by feed, newest first, and — unless markRead is
// false — marks exactly the reported items read, so the next call moves on to
// the next batch instead of repeating itself.
func (s *Service) whatsNew(ctx context.Context, feedArg string, limit int, markRead bool) (string, error) {
	if limit <= 0 {
		limit = defaultWhatsNewLimit
	}
	if limit > maxWhatsNewLimit {
		limit = maxWhatsNewLimit
	}

	warnings, err := s.refresh(ctx, feedArg)
	if err != nil {
		return "", err
	}

	query := `
		SELECT i.id, COALESCE(NULLIF(f.name,''), NULLIF(f.title,''), f.url), i.title, i.url, i.published, i.summary
		FROM rss_items i
		JOIN rss_feeds f ON f.id = i.feed_id
		WHERE NOT i.read`
	args := []any{limit}
	if feedArg != "" {
		ref, err := s.resolveFeed(ctx, feedArg)
		if err != nil {
			return "", err
		}
		query += ` AND i.feed_id = $2`
		args = append(args, ref.id)
	}
	query += `
		ORDER BY i.published DESC NULLS LAST, i.fetched_at DESC
		LIMIT $1`

	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return "", fmt.Errorf("rss: whats_new query: %w", err)
	}
	var items []itemRow
	for rows.Next() {
		var r itemRow
		if err := rows.Scan(&r.id, &r.feed, &r.title, &r.url, &r.published, &r.summary); err != nil {
			rows.Close()
			return "", fmt.Errorf("rss: whats_new query: %w", err)
		}
		items = append(items, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("rss: whats_new query: %w", err)
	}

	// Mark read before rendering, so even a large unread backlog drains in
	// successive calls rather than repeating.
	if markRead && len(items) > 0 {
		ids := make([]int64, len(items))
		for i, it := range items {
			ids[i] = it.id
		}
		if _, err := s.DB.Exec(ctx, `UPDATE rss_items SET read=true WHERE id = ANY($1)`, ids); err != nil {
			return "", fmt.Errorf("rss: mark items read: %w", err)
		}
	}

	if len(items) == 0 {
		out := "No unread items."
		if len(warnings) > 0 {
			out += "\n\nFeeds that could not be refreshed:\n" + warningLines(warnings)
		}
		return out, nil
	}

	var sb strings.Builder
	currentFeed := ""
	for _, it := range items {
		if it.feed != currentFeed {
			if currentFeed != "" {
				sb.WriteByte('\n')
			}
			fmt.Fprintf(&sb, "── %s ──\n", it.feed)
			currentFeed = it.feed
		}
		fmt.Fprintf(&sb, "  • %s\n", it.title)
		if it.url != "" {
			fmt.Fprintf(&sb, "    %s\n", it.url)
		}
		if it.published != nil {
			fmt.Fprintf(&sb, "    Published: %s\n", it.published.UTC().Format(time.RFC3339))
		}
		if it.summary != "" {
			fmt.Fprintf(&sb, "    %s\n", it.summary)
		}
	}
	if len(warnings) > 0 {
		sb.WriteString("\nFeeds that could not be refreshed:\n")
		sb.WriteString(warningLines(warnings))
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

func warningLines(warnings []string) string {
	var sb strings.Builder
	for _, w := range warnings {
		fmt.Fprintf(&sb, "  %s\n", w)
	}
	return sb.String()
}

// markAllRead dismisses the backlog of one feed (numeric ID or URL) or, with
// no argument, of every feed.
func (s *Service) markAllRead(ctx context.Context, feedArg string) (string, error) {
	if feedArg == "" {
		tag, err := s.DB.Exec(ctx, `UPDATE rss_items SET read=true WHERE NOT read`)
		if err != nil {
			return "", fmt.Errorf("rss: mark all read: %w", err)
		}
		return fmt.Sprintf("Marked %d items read across all feeds.", tag.RowsAffected()), nil
	}
	ref, err := s.resolveFeed(ctx, feedArg)
	if err != nil {
		return "", err
	}
	tag, err := s.DB.Exec(ctx, `UPDATE rss_items SET read=true WHERE feed_id=$1 AND NOT read`, ref.id)
	if err != nil {
		return "", fmt.Errorf("rss: mark all read: %w", err)
	}
	return fmt.Sprintf("Marked %d items read for feed %d (%s).", tag.RowsAffected(), ref.id, ref.url), nil
}

// resolveFeed turns a numeric ID or feed URL into the feed's row. Numeric
// arguments must reference a live feed; URLs must match exactly the URL the
// feed was added with.
func (s *Service) resolveFeed(ctx context.Context, feedArg string) (feedRef, error) {
	feedArg = strings.TrimSpace(feedArg)
	if feedArg == "" {
		return feedRef{}, fmt.Errorf("feed is required (numeric ID or URL)")
	}
	var ref feedRef
	if id, err := strconv.ParseInt(feedArg, 10, 64); err == nil && id > 0 {
		err := s.DB.QueryRow(ctx, `SELECT id, url FROM rss_feeds WHERE id = $1`, id).Scan(&ref.id, &ref.url)
		if errors.Is(err, pgx.ErrNoRows) {
			return ref, fmt.Errorf("feed id %d not found", id)
		}
		if err != nil {
			return ref, fmt.Errorf("rss: load feed: %w", err)
		}
		return ref, nil
	}
	err := s.DB.QueryRow(ctx, `SELECT id, url FROM rss_feeds WHERE url = $1`, feedArg).Scan(&ref.id, &ref.url)
	if errors.Is(err, pgx.ErrNoRows) {
		return ref, fmt.Errorf("feed %q not found", feedArg)
	}
	if err != nil {
		return ref, fmt.Errorf("rss: load feed: %w", err)
	}
	return ref, nil
}
