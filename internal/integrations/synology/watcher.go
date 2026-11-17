package synology

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"assistant/internal/settings"
)

// Watcher polls Download Station for tasks that finished downloading and turns
// each observed downloading→finished/seeding transition into a notification,
// optionally moving the finished files to the destination of the first rule
// whose pattern matches the task's title. It carries no subsystem of its own:
// notifications go through the injected Notify callback (the app wires that
// into its notification flow) and configuration — enable, interval, moves,
// rules — is the single "download_watch" settings key, editable in the UI
// without extra RPCs. The orchestrator starts it like the other background
// extensions: go w.Run(ctx).
//
// Completion detection survives restarts through a snapshot table (migration
// 103): a completion is an event only once, when the watcher observes the
// transition itself. A task already finished when first seen — the NAS had it
// done before the watcher's very first poll, or it completed while the watcher
// was off — is recorded as settled instead of being announced, and one that
// has been announced keeps its done flag across re-downloads (a finished task
// DSM puts back into hash-checking and finishes again must not notify twice).
//
// Moves are deliberately conservative. They never happen unless moves are
// enabled and a rule matches; destinations come only from rules (no path
// guessing); and the move itself is copy-then-delete — startCopyMove without
// remove_src, the copy's status confirmed finished, and only then the original
// deleted. A move interrupted at any point leaves both copies rather than
// neither, and an in-flight copy is picked up again by its DSM task id on the
// next poll rather than started twice.
type Watcher struct {
	Service *Service
	DB      *pgxpool.Pool
	// Notify receives one call per completed download (title, body); nil means
	// notifications are not wired and the watcher only records and moves.
	Notify func(title, body string)
	// CopyWait is how long one poll waits for the copy half of a move before
	// leaving it to be status-checked on later polls. Zero means the default.
	CopyWait time.Duration
}

const (
	// watcherDefaultInterval matches the settings default (300 s = 5 min).
	watcherDefaultInterval = 5 * time.Minute
	// watcherMinInterval is the floor applied to any configured interval:
	// Download Station serves the whole NAS, and a mistyped "3" for "300"
	// shouldn't turn the watcher into a hammer.
	watcherMinInterval = 30 * time.Second
	// watcherDefaultCopyWait balances "the notification told you where the
	// file ended up" against not blocking a poll tick on a multi-GB transfer.
	watcherDefaultCopyWait = 2 * time.Minute
)

func (w *Watcher) copyWait() time.Duration {
	if w.CopyWait > 0 {
		return w.CopyWait
	}
	return watcherDefaultCopyWait
}

// Run polls until ctx is cancelled. Settings are re-read every cycle, so
// enable/disable, interval and rules edits apply without a restart; each cycle
// sleeps the configured interval whether it polled or not.
func (w *Watcher) Run(ctx context.Context) {
	if w.Service == nil || w.DB == nil {
		slog.Error("synology: download watcher is not wired up (needs Service and DB)")
		return
	}
	for {
		cfg := settings.Load(ctx, w.Service.Settings, settings.KeyDownloadWatch, settings.DefaultDownloadWatch())
		if cfg.Enabled {
			if err := w.poll(ctx, cfg); err != nil && ctx.Err() == nil {
				slog.Debug("synology: watcher poll failed", "err", err)
			}
		}
		interval := time.Duration(cfg.IntervalSeconds) * time.Second
		if interval <= 0 {
			interval = watcherDefaultInterval
		}
		if interval < watcherMinInterval {
			interval = watcherMinInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// poll runs one detection pass: list Download Station, diff against the
// snapshot, persist new states, handle the completion events (move + notify),
// then advance any move an earlier tick left unchecked or unfinished.
func (w *Watcher) poll(ctx context.Context, cfg settings.DownloadWatch) error {
	_, err := w.Service.drive(ctx, func(ctx context.Context, c *dsmClient) (string, error) {
		tasks, err := c.listTasks(ctx)
		if err != nil {
			return "", err
		}
		prev, err := w.loadTasks(ctx)
		if err != nil {
			return "", err
		}
		rows, events := watchDiff(tasks, prev)
		for _, row := range rows {
			if err := w.saveTask(ctx, row); err != nil {
				return "", err
			}
		}

		current := make(map[string]watchRow, len(rows))
		for _, row := range rows {
			current[row.TaskID] = row
		}
		// Deterministic order for deterministic NAS traffic: sort by task id.
		sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
		touched := make(map[string]bool, len(events))
		for _, ev := range events {
			touched[ev.ID] = true
			row, out := w.moveStep(ctx, c, cfg, current[ev.ID], ev, w.copyWait())
			if err := w.saveTask(ctx, row); err != nil {
				return "", err
			}
			current[ev.ID] = row
			if n := w.Notify; n != nil {
				n("Download complete: "+ev.Title, completionBody(ev, out))
			}
		}

		// Pending moves: rows already done but not settled — a copy still in
		// flight (checked, not restarted), or a copy whose start failed last
		// tick. A single status check per poll (no waiting): large copies
		// take what they take, and each poll just looks in on them. Tasks the
		// event loop just handled are skipped: one move attempt per task per
		// poll — a failing start retries on the next tick, not within the
		// same one.
		for _, t := range tasks {
			row, ok := current[t.ID]
			if !ok || !row.Done || row.Moved || touched[t.ID] {
				continue
			}
			row, out := w.moveStep(ctx, c, cfg, row, t, 0)
			if !row.Moved && out.err != nil {
				slog.Debug("synology: watcher move attempt failed", "title", row.Title, "err", out.err)
			}
			if err := w.saveTask(ctx, row); err != nil {
				return "", err
			}
			current[t.ID] = row
		}
		return "", nil
	})
	return err
}

// ── snapshot store ─────────────────────────────────────────────────────────

// watchRow is one task in the snapshot table: everything the watcher must
// remember between polls to detect transitions and settle moves.
type watchRow struct {
	TaskID     string
	Title      string
	Status     string
	Size       int64
	Done       bool
	Moved      bool
	MoveTaskID string
}

func (w *Watcher) loadTasks(ctx context.Context) (map[string]watchRow, error) {
	rows, err := w.DB.Query(ctx,
		`SELECT task_id,title,status,size,done,moved,move_task_id FROM download_watch_tasks`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]watchRow)
	for rows.Next() {
		var r watchRow
		if err := rows.Scan(&r.TaskID, &r.Title, &r.Status, &r.Size, &r.Done, &r.Moved, &r.MoveTaskID); err != nil {
			return nil, err
		}
		out[r.TaskID] = r
	}
	return out, rows.Err()
}

func (w *Watcher) saveTask(ctx context.Context, r watchRow) error {
	_, err := w.DB.Exec(ctx, `
		INSERT INTO download_watch_tasks(task_id,title,status,size,done,moved,move_task_id)
		VALUES($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (task_id) DO UPDATE SET
			title=EXCLUDED.title, status=EXCLUDED.status, size=EXCLUDED.size,
			done=EXCLUDED.done, moved=EXCLUDED.moved, move_task_id=EXCLUDED.move_task_id,
			updated_at=now()`,
		r.TaskID, r.Title, r.Status, r.Size, r.Done, r.Moved, r.MoveTaskID)
	return err
}

// ── detection (pure) ──────────────────────────────────────────────────────

// isCompleteStatus reports whether a Download Station status means the data is
// all there. finished ("finished"/"downloaded") and seeding ("seeding"/
// "pre_seeding") both do: a torrent that graduates straight to seeding is as
// complete as one that lands on finished. Everything else — including errors
// and the transient states around downloading — does not.
func isCompleteStatus(s dsTaskStatus) bool {
	switch taskBucket(s) {
	case "finished", "seeding":
		return true
	}
	return false
}

// watchDiff compares one live task list with the stored snapshot and returns
// the new row for every task (always persisted, to keep status/size fresh) and
// the completion events among them: tasks known not-done that are now
// complete. The rows are persisted by the caller before any event is handled,
// which firewalls detection from move failures — a state that couldn't be
// saved can't fire twice either. Tasks no longer in the list leave their rows
// behind untouched: a copy still in flight for one of them is safe to keep
// checking by task id, and pruning is a vacuum problem, not a correctness one.
func watchDiff(tasks []dsTask, prev map[string]watchRow) (rows []watchRow, events []dsTask) {
	for _, t := range tasks {
		complete := isCompleteStatus(t.Status)
		old, known := prev[t.ID]
		row := watchRow{
			TaskID:     t.ID,
			Title:      t.Title,
			Status:     string(t.Status),
			Size:       t.Size,
			Done:       old.Done,
			Moved:      old.Moved,
			MoveTaskID: old.MoveTaskID,
		}
		switch {
		case !known:
			// First sight. A task already complete predates the watcher, so
			// record it settled: announcing or moving it retroactively would
			// be a surprise, not a service.
			row.Done, row.Moved = complete, complete
		case !old.Done && complete:
			// The transition this watcher exists for.
			row.Done = true
			row.Moved = false
			events = append(events, t)
		case old.Done && !complete:
			// A done task DSM put back to work (re-download, hash check). Its
			// done flag stays: if it completes again, that is the same
			// download, and it was already announced.
		}
		rows = append(rows, row)
	}
	return rows, events
}

// matchRule returns the canonical destination of the first rule that applies
// to title: an enabled rule with a non-empty pattern that occurs in the title
// (case-insensitive substring — predictable in the UI, and torrent titles
// churn too much for exact names to be worth typing). A rule whose
// destination does not canonicalize to a real shared-folder path is skipped:
// one bad rule must not take the working ones down with it.
func matchRule(cfg settings.DownloadWatch, volume, title string) string {
	if cfg.Rules == nil {
		return ""
	}
	lower := strings.ToLower(title)
	for _, rule := range cfg.Rules {
		pattern := strings.TrimSpace(rule.Pattern)
		if !rule.Enabled || pattern == "" {
			continue
		}
		if !strings.Contains(lower, strings.ToLower(pattern)) {
			continue
		}
		dest, err := sharePath(volume, strings.TrimSpace(rule.Destination))
		if err != nil || dest == "" || dest == "/" {
			slog.Warn("synology: watcher rule skipped: destination is not a valid shared-folder path",
				"pattern", rule.Pattern, "destination", rule.Destination, "err", err)
			continue
		}
		return dest
	}
	return ""
}

// taskSourcePath resolves where Download Station put a task's files: the
// task's own destination folder (falling back to Download Station's configured
// default when it reports none) plus the title, which names the file or
// folder the torrent downloaded as. Canonicalized and guarded, so a title that
// is not a bare name can never smuggle a path into the move.
func taskSourcePath(ctx context.Context, c *dsmClient, t dsTask) (string, error) {
	dir := strings.TrimSpace(t.Additional.Detail.Destination)
	if dir == "" {
		def, err := c.defaultDestination(ctx)
		if err != nil {
			return "", fmt.Errorf("the task reports no destination and Download Station's default is unavailable: %w", err)
		}
		dir = def
	}
	if t.Title == "" || strings.Contains(t.Title, "/") {
		return "", fmt.Errorf("task title %q does not name a file or folder", t.Title)
	}
	return sharePath(c.cfg.Volume, path.Join(dir, t.Title))
}

// ── moves ──────────────────────────────────────────────────────────────────

// moveOutcome describes what one moveStep did, for persistence and the
// notification body.
type moveOutcome struct {
	dest    string
	src     string
	copying bool // copy started but not confirmed finished this poll
	copied  bool
	deleted bool // original removed (both halves done)
	err     error
}

// moveStep advances one settled-completion row toward "moved to dest" and
// reports what happened. Rows whose move cannot or should not run (moves
// disabled, no matching rule, already at the destination) are marked Moved so
// nothing re-attempts them; rows with real move work are only advanced. The
// copy half of the move never carries remove_src — the original is deleted
// separately, after the copy is confirmed finished, and an existing file at
// the destination (overwrite=false) always wins over one of these moves.
func (w *Watcher) moveStep(ctx context.Context, c *dsmClient, cfg settings.DownloadWatch, row watchRow, t dsTask, wait time.Duration) (watchRow, moveOutcome) {
	dest := matchRule(cfg, c.cfg.Volume, t.Title)
	if !cfg.MovesEnabled || dest == "" {
		// No consent or no rule: settle without moving, ever. Retrying later
		// against rules that are long gone would move files by surprise.
		row.Moved = true
		return row, moveOutcome{}
	}
	out := moveOutcome{dest: dest}

	if row.MoveTaskID == "" {
		src, err := taskSourcePath(ctx, c, t)
		if err != nil {
			out.err = err
			return row, out // row.Moved stays false: retried next poll
		}
		out.src = src
		if path.Dir(src) == dest {
			// The download already sits where the rule wants it; a copy
			// onto itself would only collide with itself.
			row.Moved = true
			return row, moveOutcome{}
		}
		taskID, err := startCopyMove(ctx, c, []string{src}, dest, "false", false)
		if err != nil {
			out.err = err
			return row, out
		}
		row.MoveTaskID = taskID
	}

	if row.MoveTaskID != "" {
		finished, err := pollCopyMoveStatus(ctx, c, row.MoveTaskID, wait)
		if err != nil {
			// The copy's status can't be checked — most plausibly DSM
			// forgot the task on a restart. Start over next poll; with
			// overwrite=false a re-copy of what already landed collides
			// harmlessly instead of duplicating files.
			row.MoveTaskID = ""
			out.err = err
			return row, out
		}
		if !finished {
			out.copying = true
			return row, out
		}
	}

	if out.src == "" {
		src, err := taskSourcePath(ctx, c, t)
		if err != nil {
			// The copy is confirmed done but the original can't be resolved
			// for deleting; keep it and stop here rather than move in
			// circles. The notification says what was copied.
			out.copied = true
			out.err = err
			row.Moved = true
			row.MoveTaskID = ""
			return row, out
		}
		out.src = src
	}

	// Copy confirmed. Removing the original is the delete half of the move —
	// the same thing fs_move would have done — and at worst leaves a
	// duplicate; it is settled either way, since a stuck original-only retry
	// loop would just re-copy everything.
	out.copied = true
	if _, err := fsDelete(ctx, c, []string{out.src}); err != nil {
		out.err = err
	} else {
		out.deleted = true
	}
	row.Moved = true
	row.MoveTaskID = ""
	return row, out
}

// completionBody renders a completion notification: what finished, how big,
// and what its move came to — the brief wants "moved to /media/tv", so the
// move runs before the notification, and a copy that outran the wait says so
// instead of staying silent about a destination it is heading for.
func completionBody(t dsTask, out moveOutcome) string {
	var note string
	switch {
	case out.copying:
		note = fmt.Sprintf(" Its files are being copied to %s.", out.dest)
	case out.copied && out.deleted:
		note = fmt.Sprintf(" Moved to %s.", out.dest)
	case out.copied:
		note = fmt.Sprintf(" Copied to %s, but removing the original (%s) failed: %v.", out.dest, out.src, out.err)
	case out.dest != "" && out.err != nil:
		note = fmt.Sprintf(" Moving to %s failed: %v.", out.dest, out.err)
	}
	return fmt.Sprintf("%s (%s) finished downloading.%s", t.Title, humanBytes(t.Size), note)
}
