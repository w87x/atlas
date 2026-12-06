package watchpage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Interval bounds: the default new watches poll at, the floor that keeps a
// mistyped "3" from turning a watch into a hammer, and the ceiling that
// keeps a garbage number a sane week-plus.
const (
	defaultIntervalMinutes = 30
	minIntervalMinutes     = 5
	maxIntervalMinutes     = 10080 // a week
)

// watch is one page_watch row: what is watched and the last snapshot the
// detector compared against.
type watch struct {
	ID              int64
	URL             string
	Label           string
	Extract         string
	IntervalMinutes int
	Enabled         bool
	LastHash        string
	LastValue       string
	LastChecked     *time.Time
	CreatedAt       time.Time
}

// watchCols is the canonical column list; every read and RETURNING uses it.
const watchCols = `id, url, label, extract, interval_minutes, enabled, last_hash, last_value, last_checked, created_at`

func watchDests(w *watch) []any {
	return []any{&w.ID, &w.URL, &w.Label, &w.Extract, &w.IntervalMinutes, &w.Enabled,
		&w.LastHash, &w.LastValue, &w.LastChecked, &w.CreatedAt}
}

// normalizeInterval applies the interval bounds to an explicit request.
func normalizeInterval(minutes int) int {
	switch {
	case minutes <= 0:
		return defaultIntervalMinutes
	case minutes < minIntervalMinutes:
		return minIntervalMinutes
	case minutes > maxIntervalMinutes:
		return maxIntervalMinutes
	}
	return minutes
}

// addWatch stores a watch by URL — a new row, or an update of the existing
// one. On update, an empty label, extract or zero interval keep their stored
// values (the watch_read_page tool's partial edit), and only a changed extract
// voids the baseline — what the watch observes changed, so the stored
// snapshot no longer describes it. It reports whether the row was created.
func (s *Service) addWatch(ctx context.Context, rawURL, label, extract string, intervalMinutes int) (watch, bool, error) {
	var cur watch
	err := s.DB.QueryRow(ctx, `SELECT `+watchCols+` FROM page_watch WHERE url = $1`, rawURL).
		Scan(watchDests(&cur)...)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		w, err := s.insertWatch(ctx, rawURL, label, extract, normalizeInterval(intervalMinutes))
		return w, err == nil, err
	case err != nil:
		return watch{}, false, fmt.Errorf("watchpage: load watch: %w", err)
	}

	if label == "" {
		label = cur.Label
	}
	if extract == "" {
		extract = cur.Extract
	}
	if intervalMinutes == 0 {
		intervalMinutes = cur.IntervalMinutes
	} else {
		intervalMinutes = normalizeInterval(intervalMinutes)
	}
	keepBaseline := cur.Extract == extract

	var w watch
	err = s.DB.QueryRow(ctx, `
		UPDATE page_watch SET
			label           = $2,
			extract         = $3,
			interval_minutes = $4,
			enabled         = true,
			last_hash       = CASE WHEN $5 THEN page_watch.last_hash ELSE '' END,
			last_value      = CASE WHEN $5 THEN page_watch.last_value ELSE '' END,
			last_checked    = CASE WHEN $5 THEN page_watch.last_checked ELSE NULL END
		WHERE id = $1
		RETURNING `+watchCols,
		cur.ID, label, extract, intervalMinutes, keepBaseline,
	).Scan(watchDests(&w)...)
	if err != nil {
		return watch{}, false, fmt.Errorf("watchpage: save watch: %w", err)
	}
	return w, false, nil
}

func (s *Service) insertWatch(ctx context.Context, rawURL, label, extract string, intervalMinutes int) (watch, error) {
	var w watch
	err := s.DB.QueryRow(ctx, `
		INSERT INTO page_watch (url, label, extract, interval_minutes)
		VALUES ($1, $2, $3, $4)
		RETURNING `+watchCols,
		rawURL, label, extract, intervalMinutes,
	).Scan(watchDests(&w)...)
	if err != nil {
		return watch{}, fmt.Errorf("watchpage: save watch: %w", err)
	}
	return w, nil
}

// resolveWatch turns a numeric ID or a URL into the watch row. Numeric
// arguments must reference a live watch; URLs must match exactly the URL
// the watch was added with.
func (s *Service) resolveWatch(ctx context.Context, arg string) (watch, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return watch{}, errors.New("watch is required (numeric ID or URL)")
	}
	var w watch
	if id, err := strconv.ParseInt(arg, 10, 64); err == nil && id > 0 {
		err := s.DB.QueryRow(ctx, `SELECT `+watchCols+` FROM page_watch WHERE id = $1`, id).
			Scan(watchDests(&w)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return watch{}, fmt.Errorf("watch id %d not found", id)
		}
		if err != nil {
			return watch{}, fmt.Errorf("watchpage: load watch: %w", err)
		}
		return w, nil
	}
	err := s.DB.QueryRow(ctx, `SELECT `+watchCols+` FROM page_watch WHERE url = $1`, arg).
		Scan(watchDests(&w)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return watch{}, fmt.Errorf("watch %q not found", arg)
	}
	if err != nil {
		return watch{}, fmt.Errorf("watchpage: load watch: %w", err)
	}
	return w, nil
}

// removeWatch deletes a watch by numeric ID or URL and returns the row it
// removed, so the tool can name what went.
func (s *Service) removeWatch(ctx context.Context, arg string) (watch, error) {
	w, err := s.resolveWatch(ctx, arg)
	if err != nil {
		return watch{}, err
	}
	tag, err := s.DB.Exec(ctx, `DELETE FROM page_watch WHERE id = $1`, w.ID)
	if err != nil {
		return watch{}, fmt.Errorf("watchpage: remove watch: %w", err)
	}
	if tag.RowsAffected() == 0 { // a concurrent removal won the race
		return watch{}, fmt.Errorf("watch id %d was just removed", w.ID)
	}
	return w, nil
}

// listWatches returns every watch, in the order they were added.
func (s *Service) listWatches(ctx context.Context) ([]watch, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+watchCols+` FROM page_watch ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("watchpage: list watches: %w", err)
	}
	defer rows.Close()
	var out []watch
	for rows.Next() {
		var w watch
		if err := rows.Scan(watchDests(&w)...); err != nil {
			return nil, fmt.Errorf("watchpage: list watches: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// loadDue returns the enabled watches whose next check time — last check or
// creation, plus their interval — has passed at. The expression is the
// immutable-UTC twin of the migration's index expression, so the due-scan
// compares wall clocks in the same space the index is written in.
func (s *Service) loadDue(ctx context.Context, at time.Time) ([]watch, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT `+watchCols+` FROM page_watch
		WHERE enabled
		  AND COALESCE(last_checked, created_at) AT TIME ZONE 'UTC'
		      + make_interval(mins => interval_minutes)
		      <= $1::timestamptz AT TIME ZONE 'UTC'
		ORDER BY id`, at)
	if err != nil {
		return nil, fmt.Errorf("watchpage: load due watches: %w", err)
	}
	defer rows.Close()
	var out []watch
	for rows.Next() {
		var w watch
		if err := rows.Scan(watchDests(&w)...); err != nil {
			return nil, fmt.Errorf("watchpage: load due watches: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// saveResult records one observation, but only while the stored fingerprint
// is still the previous one this check diffed against — the guard that makes
// an alert double-fire-proof when two checks of one watch race. It reports
// whether the row was actually written.
func (s *Service) saveResult(ctx context.Context, w watch, obs observation, at time.Time) (bool, error) {
	tag, err := s.DB.Exec(ctx, `
		UPDATE page_watch SET
			last_hash   = $1,
			last_value  = $2,
			last_checked = $3
		WHERE id = $4 AND last_hash = $5`,
		obs.hash, truncateRunes(obs.value, valueMaxRunes), at, w.ID, w.LastHash)
	if err != nil {
		return false, fmt.Errorf("watchpage: save snapshot: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
