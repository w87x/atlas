package watchpage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"atlas/internal/tools"
)

// watchPageArgs and watchRefArgs are the tools' inputs.
type (
	watchPageArgs struct {
		URL             string `json:"url"`
		Extract         string `json:"extract"`
		Label           string `json:"label"`
		IntervalMinutes int    `json:"interval_minutes"`
	}
	watchRefArgs struct {
		Watch string `json:"watch"`
	}
)

// RegisterTools installs the watch_* tools. The reads are RiskRead;
// watch_read_page and watch_remove only write local state, so like memory's
// local writes they are RiskWrite armed by default. Tool output that can
// carry page content is Untrusted: watched pages sit outside the trust
// boundary.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "watch_read_page", Category: "watchpage", Risk: tools.RiskWrite, Auto: true, Untrusted: true,
			Description: "Watch a web page and get alerted when it changes — back in stock, price drops, new releases. " +
				"A deterministic checker re-fetches the page every interval_minutes (default 30, floor 5) and compares what it extracts; " +
				"the first check only records the baseline, after that every change of the watched value is reported as a one-line diff, " +
				"e.g. \"$649 → $589 (-$60) at sweetwater.com/store/x\", posted as a briefing and a notification. " +
				"extract is a regular expression matched against the page's plain text with tags and scripts removed — give it a capture group " +
				"and the first group is the watched value (recommended: \"In stock for (\\$[0-9,]+)\"); leave it out and the whole page text is " +
				"fingerprinted, so any edit of the page alerts. label names the watch in reports. " +
				"Re-watching the same URL edits the existing watch: omitted fields keep their values, and changing extract records a new baseline. " +
				"Never tell the user \"I'll keep an eye on it\" or \"I'll check back\" unless something that will really do it exists: for anything that takes " +
				"time, start this watch (or a tracker alert / cron if those fit better), and name the mechanism that now watches. If nothing can watch it, say so plainly instead of promising.",
			Params: tools.Obj("url",
				tools.Str("url", "Full URL of the page to watch."),
				tools.Str("extract", "Regex matched against the page's plain text (tags/scripts removed); first capture group if present, else the whole match. Default: watch the whole page."),
				tools.Str("label", "Optional name the watch is shown under instead of the page's address."),
				tools.Int("interval_minutes", "Re-check interval in minutes. Default 30, floor 5."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[watchPageArgs](raw)
				if err != nil {
					return "", err
				}
				a.URL = strings.TrimSpace(a.URL)
				if !strings.HasPrefix(a.URL, "http://") && !strings.HasPrefix(a.URL, "https://") {
					return "", errors.New("url must start with http:// or https://")
				}
				return s.watchPage(ctx, a.URL, strings.TrimSpace(a.Extract), strings.TrimSpace(a.Label), a.IntervalMinutes)
			},
		},

		&tools.Tool{
			Name: "watch_list", Category: "watchpage", Risk: tools.RiskRead, Untrusted: true,
			Description: "List the watched pages: label, URL, re-check interval, last observed value (or the error it got), " +
				"and when each was last checked.",
			Params: tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				return s.watchListTool(ctx)
			},
		},

		&tools.Tool{
			Name: "watch_remove", Category: "watchpage", Risk: tools.RiskWrite, Auto: true,
			Description: "Stop watching a page, by its URL or by the numeric ID from watch_list.",
			Params:      tools.Obj("watch", tools.Str("watch", "Watched page: its URL, or its numeric ID.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[watchRefArgs](raw)
				if err != nil {
					return "", err
				}
				w, err := s.removeWatch(ctx, a.Watch)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("Removed watch %d (%s).", w.ID, w.URL), nil
			},
		},

		&tools.Tool{
			Name: "watch_check", Category: "watchpage", Risk: tools.RiskRead, Untrusted: true,
			Description: "Check one watched page right now instead of waiting for its next scheduled check, and report the " +
				"result in the same one-line format the watcher alerts with: a diff when the value changed, the baseline when " +
				"it was never checked, or unchanged / why the page could not be read. Use it to answer \"is it back in stock?\" live.",
			Params: tools.Obj("watch", tools.Str("watch", "Watched page: its URL, or its numeric ID.")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[watchRefArgs](raw)
				if err != nil {
					return "", err
				}
				return s.watchCheckTool(ctx, a.Watch)
			},
		},
	)
}

// watchPage adds or updates a watch and records the baseline right away, so
// the first scheduled poll compares against a settled snapshot instead of
// announcing the state the page was in when it was added. A watch whose
// first check fails is still kept: its error state is recorded, and the
// schedule runs on regardless.
func (s *Service) watchPage(ctx context.Context, rawURL, extract, label string, intervalMinutes int) (string, error) {
	if extract != "" {
		if _, err := regexp.Compile(extract); err != nil {
			return "", fmt.Errorf("extract pattern does not compile: %w", err)
		}
	}
	w, created, err := s.addWatch(ctx, rawURL, label, extract, intervalMinutes)
	if err != nil {
		return "", err
	}

	if w.LastHash != "" { // an edit that kept its baseline
		return fmt.Sprintf("Updated %s (id %d, every %d min). Baseline stays: %s.",
			w.URL, w.ID, w.IntervalMinutes, storedValueText(w.LastValue)), nil
	}

	// A new watch, or one whose extract changed: record the baseline now.
	out, err := s.checkWatch(ctx, w)
	if err != nil {
		return "", err
	}
	verb := "Now watching"
	if !created {
		verb = "Updated"
	}
	suffix := fmt.Sprintf("Baseline value: %q — changes from here will be reported.", truncateRunes(out.value, diffMaxRunes))
	if isErrValue(out.value) {
		suffix = fmt.Sprintf("First check failed: %s — errors never alert, but value changes after it recovers do.", errText(out.value))
	}
	return fmt.Sprintf("%s %s (id %d, every %d min). %s", verb, w.URL, w.ID, w.IntervalMinutes, suffix), nil
}

// storedValueText renders a stored last_value for a "the baseline kept" note.
func storedValueText(v string) string {
	switch {
	case v == "":
		return "not recorded yet"
	case isErrValue(v):
		return "error: " + errText(v)
	}
	return fmt.Sprintf("%q", truncateRunes(v, diffMaxRunes))
}

// watchCheckTool runs one immediate check and reports it in the same
// one-line format the poller posts. The model is the messenger here, so the
// notification callbacks stay with the poller: its alerts are for changes
// nobody asked about.
func (s *Service) watchCheckTool(ctx context.Context, arg string) (string, error) {
	w, err := s.resolveWatch(ctx, arg)
	if err != nil {
		return "", err
	}
	out, err := s.checkWatch(ctx, w)
	if err != nil {
		return "", err
	}
	return checkLine(w, out), nil
}

// checkLine renders a completed check as one line for the model. A change
// uses the exact one-line report the poller posts (the goldens pin the two
// together); baselines, quiet checks and error checks say so plainly.
func checkLine(w watch, out outcome) string {
	ref := watchRef(w)
	switch {
	case out.changed:
		return out.body
	case out.baseline && isErrValue(out.value):
		return fmt.Sprintf("%s: first check failed: %s.", ref, errText(out.value))
	case out.baseline:
		return fmt.Sprintf("%s: baseline %q recorded — no alert on the first observation.",
			ref, truncateRunes(out.value, diffMaxRunes))
	case isErrValue(out.value):
		return fmt.Sprintf("%s: could not be checked: %s.", ref, errText(out.value))
	}
	return fmt.Sprintf("%s: unchanged (%q).", ref, truncateRunes(out.value, diffMaxRunes))
}

// watchListTool renders the tracked watches.
func (s *Service) watchListTool(ctx context.Context) (string, error) {
	ws, err := s.listWatches(ctx)
	if err != nil {
		return "", err
	}
	if len(ws) == 0 {
		return "No pages are being watched yet. Add one with watch_read_page(url).", nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Watched pages (%d):\n\n", len(ws))
	for i, w := range ws {
		display := w.Label
		if display == "" {
			display = watchRef(w)
		}
		fmt.Fprintf(&sb, "  %d. %s (id %d, every %d min)\n", i+1, display, w.ID, w.IntervalMinutes)
		fmt.Fprintf(&sb, "     URL: %s\n", w.URL)
		fmt.Fprintf(&sb, "     Last value: %s\n", storedValueText(w.LastValue))
		checked := "never"
		if w.LastChecked != nil {
			checked = w.LastChecked.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&sb, "     Last checked: %s\n", checked)
		if !w.Enabled {
			sb.WriteString("     (disabled)\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}
