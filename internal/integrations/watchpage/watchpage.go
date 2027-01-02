// Package watchpage gives atlas config-free URL watching: rows of
// watched pages in the database, a deterministic poller that re-fetches each
// one on its own interval, and one-line change reports ("$649 → $589
// (-$60) at sweetwater.com/store/x") posted as briefing and notification.
// Detection is a pure comparison — the fingerprint of what the watch
// extracts against the stored one — so no model runs in the detect loop, and
// the reports are one line of text because those read reliably while
// raw-HTML comparisons do not.
//
// A watch's first observation is its baseline and never alerts (the
// first-seen-settled discipline of the NAS watcher): alerts start with the
// second observation. Fetch failures, pages that come back too short to be
// real content (redirect stubs, SPA shells) and regex misses are recorded as
// "error: …" states, and errors never alert — a watch that comes out of an
// error re-baselines instead of announcing a change it cannot actually
// compare.
package watchpage

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// pollTick is how often the poller looks for due watches; each watch's own
// interval decides how often it is actually fetched.
const pollTick = 60 * time.Second

// Service wires the watch_* tools and the poller to the page_watch table. A
// single Service is safe for concurrent use: it holds no mutable state
// beyond the pool. Construct it with New, install the change callbacks,
// RegisterTools, and run the poller with go s.Run(ctx).
type Service struct {
	DB *pgxpool.Pool
	// Sim: the runtime sim lane — observations come from fixtures (see sim.go)
	// instead of the network, and the poller does not run.
	Sim bool
	// Notify and Brief each receive one call per detected change: title is
	// "Page watch: <label or site>" and body the one-line change report. Brief also
	// receives the watch's stable subject key, so the app can supersede the still-unread
	// briefing a previous change of the same watch filed.
	// Either may be nil; detection and persistence run on regardless.
	Notify func(title, body string)
	Brief  func(subject, title, body string)

	// client fetches pages; tests point it at private-address fixtures.
	client *http.Client
	// allowPrivate relaxes netguard for tests the way Settings → Web does.
	allowPrivate bool
	// now is the clock the due-scan and scheduling run on; tests move it.
	now func() time.Time
}

// New returns a page-watch service that keeps its watches in db.
func New(db *pgxpool.Pool) *Service {
	return &Service{DB: db, client: netguardClient(false)}
}

// clock is the poller's "now", injectable so tests can move time.
func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Run polls until ctx is cancelled: every pollTick it re-checks the pages
// whose next-due time (last check, or creation, plus their interval) has
// passed. There is no backoff — a failing page simply waits out its interval
// like any other, recorded as an error state meanwhile.
func (s *Service) Run(ctx context.Context) {
	if s.DB == nil {
		slog.Error("watchpage: poller is not wired up (needs a DB)")
		return
	}
	for {
		if err := s.poll(ctx); err != nil && ctx.Err() == nil {
			slog.Debug("watchpage: poller sweep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollTick):
		}
	}
}

// poll runs one due-scan: load every enabled watch past its next-due time
// and check it. One row's failure never stops the sweep.
func (s *Service) poll(ctx context.Context) error {
	due, err := s.loadDue(ctx, s.clock())
	if err != nil {
		return err
	}
	for _, w := range due {
		out, err := s.checkWatch(ctx, w)
		if err != nil {
			slog.Debug("watchpage: check failed", "id", w.ID, "url", w.URL, "err", err)
			continue
		}
		if out.changed {
			if n := s.Notify; n != nil {
				n(out.title, out.body)
			}
			if b := s.Brief; b != nil {
				b(watchSubject(w), out.title, out.body)
			}
		}
	}
	return nil
}

// outcome is one completed check: the observation to record, whether it is a
// baseline or a change, and — for a change — the one-line report the
// notification callbacks and watch_check share.
type outcome struct {
	value    string
	baseline bool
	changed  bool
	title    string
	body     string
}

// errPrefix marks an error state in a stored or fresh observation.
const errPrefix = "error: "

// watchSubject is the stable key a watch's briefings report on: one watch, one subject, so a
// change reported again supersedes the still-unread briefing the previous change filed.
func watchSubject(w watch) string {
	return "watch:" + strconv.FormatInt(w.ID, 10)
}

// checkWatch fetches one watch's page, extracts its current value, compares
// it with the stored snapshot, persists the new one, and classifies the
// result: a first observation is a baseline and never alerts; an error state
// never alerts; a value that differs from a stored value is the alert.
// Persistence is the arbiter: the snapshot is written only while the stored
// fingerprint is still the one this check diffed against, so overlapping
// checks of one watch (a poller tick racing a watch_check) produce at most
// one alert.
func (s *Service) checkWatch(ctx context.Context, w watch) (outcome, error) {
	obs, err := s.observe(ctx, w)
	if err != nil {
		return outcome{}, err
	}
	out := outcome{value: obs.value}
	switch {
	case w.LastHash == "":
		out.baseline = true
	case !isErrValue(w.LastValue) && !obs.err && w.LastHash != obs.hash:
		out.changed = true
	}
	saved, err := s.saveResult(ctx, w, obs, s.clock())
	if err != nil {
		return out, err
	}
	if out.changed && saved {
		ref := watchRef(w)
		out.title = "Page watch: " + ref
		out.body = changeReport(ref, w.LastValue, obs.value)
	} else {
		out.changed = false
	}
	return out, nil
}

// isErrValue reports whether a stored or fresh observation is an error state.
func isErrValue(v string) bool {
	return strings.HasPrefix(v, errPrefix)
}

// errText strips the error marker for rendering.
func errText(v string) string {
	return strings.TrimPrefix(v, errPrefix)
}
