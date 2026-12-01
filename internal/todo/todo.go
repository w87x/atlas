// Package todo is the agent's durable step list: the steps an agent writes
// down while working so an interrupted job survives a restart — the list is
// memory that outlives the process. Add appends a step, Done finishes one,
// Remove deletes one for good, and List returns the working set in the order
// it should be attacked: open before done, oldest first.
//
// A step is scoped to the run that wrote it: steps added inside a task belong
// to that task (ListTask reads one task's own steps back), and steps written
// where there is no task — a chat turn — are global (task 0). List keeps the
// whole board, task rows included, for the Today page; Done and Remove work
// by row id regardless of scope, because the ids a run holds are the ids it
// read or wrote itself.
//
// Nothing here keeps history: no events, no completion log — a step exists
// to be continued, not to be audited, and once it is done or removed it has
// no story worth keeping. Tool output renders lists directly, so List never
// returns a nil slice: an empty list marshals as "[]", never null.
package todo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Todo is one step on the list. DoneAt is stamped once, by the first Done
// that flips it — later Done calls return the row untouched — and it is
// omitted from JSON while the step is open. Timestamps come from the
// database, not the app server, so every step shares one clock.
type Todo struct {
	ID        int64      `json:"id"`
	TaskID    int64      `json:"task_id,omitempty"` // the task this step advances; 0 (omitted) = global
	Text      string     `json:"text"`
	Note      string     `json:"note"`
	Done      bool       `json:"done"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Service stores todos. A single Service is safe for concurrent use: it
// holds no state beyond the pool.
type Service struct {
	DB *pgxpool.Pool
}

// New returns a todo service keeping its steps in db.
func New(db *pgxpool.Pool) *Service {
	return &Service{DB: db}
}

// The two freeform fields are clamped by bytes, not runes: the budget is
// storage and tool-output size, but the cut must still land between runes —
// a torn rune would garble the step in every renderer that ever shows it.
const (
	textCap = 512  // the step itself: short enough to scan the list at a glance
	noteCap = 2048 // the how/why under it: room for a paragraph, no more
)

// clamp keeps s within limit bytes, cutting only between runes: slicing to
// the cap can leave a partial rune at the end, which is trimmed off along
// with the trailing whitespace the cut can expose.
func clamp(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.TrimRight(s, " \t\n\r")
}

// ── schema ───────────────────────────────────────────────────────────────────

const todoCols = `id, coalesce(task_id, 0), text, note, done, done_at, created_at, updated_at`

// scanTodo reads a row from either a single-row query or a cursor position —
// every read of a todo in this package goes through it, so the column list
// lives in exactly one place. task_id is folded through coalesce so the
// struct can carry the guard the package uses everywhere: 0 means global.
func scanTodo(r interface{ Scan(dest ...any) error }) (Todo, error) {
	var t Todo
	err := r.Scan(&t.ID, &t.TaskID, &t.Text, &t.Note, &t.Done, &t.DoneAt, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

// Add appends one step and returns the stored row, timestamps and all. Both
// fields are trimmed and clamped; a text that trims to nothing is refused
// rather than stored, because a blank step cannot be read, worked, or
// finished — it would only ever be deleted. Task is the task this step
// advances; 0 means no task (a chat turn), which stores the global NULL.
func (s *Service) Add(ctx context.Context, task int64, text, note string) (Todo, error) {
	text = clamp(strings.TrimSpace(text), textCap)
	note = clamp(strings.TrimSpace(note), noteCap)
	if text == "" {
		return Todo{}, errors.New("todo text is empty")
	}
	return scanTodo(s.DB.QueryRow(ctx, `
		INSERT INTO todos (task_id, text, note) VALUES (nullif($1, 0), $2, $3)
		RETURNING `+todoCols, task, text, note))
}

// List returns the working set: open steps only, or everything with all
// true. The order is the order to attack: open first, then (in all mode)
// the done tail behind it — every section oldest first, so a step finished
// out of order does not jump the queue. The result is never nil; callers
// marshal it straight into tool output, and an empty list must read "[]",
// never null.
func (s *Service) List(ctx context.Context, all bool) ([]Todo, error) {
	query := `SELECT ` + todoCols + ` FROM todos`
	if !all {
		query += ` WHERE NOT done`
	}
	// id is the last tiebreak: a clock that ticked twice within one
	// microsecond must not shuffle the insertion order the caller sees.
	// 100 caps the list at the size a tool reply can honestly show.
	query += ` ORDER BY done, created_at, id LIMIT 100`
	rows, err := s.DB.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Todo{} // never nil: an empty list marshals as "[]", not null
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListTask returns one scope's working set: the steps of task, open only or
// everything with all true — the same attack order List gives the whole
// board, open before done, every section oldest first. A task of 0 is the
// global scope itself (the steps written by runs with no task), so one call
// site serves both a task run and a chat turn. Like List, the result is never
// nil and capped at 100 rows.
func (s *Service) ListTask(ctx context.Context, task int64, all bool) ([]Todo, error) {
	query := `SELECT ` + todoCols + ` FROM todos WHERE coalesce(task_id, 0) = $1`
	if !all {
		query += ` AND NOT done`
	}
	query += ` ORDER BY done, created_at, id LIMIT 100`
	rows, err := s.DB.Query(ctx, query, task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Todo{} // never nil: an empty list marshals as "[]", not null
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Done finishes a step and returns the row. It is idempotent: a step that is
// already done comes back exactly as stored — done_at keeps the first finish
// and updated_at does not move — so re-running an interrupted job that ends
// with the same Done cannot smear its own trail. An unknown id is an error,
// not a silent no-op: the caller named a step that never existed.
func (s *Service) Done(ctx context.Context, id int64) (Todo, error) {
	t, err := scanTodo(s.DB.QueryRow(ctx, `
		UPDATE todos SET done = true, done_at = now(), updated_at = now()
		WHERE id = $1 AND NOT done
		RETURNING `+todoCols, id))
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, err
	}
	// The update matched nothing: either the step is already done — return
	// it as it stands, untouched — or it never existed.
	t, err = scanTodo(s.DB.QueryRow(ctx, `SELECT `+todoCols+` FROM todos WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, fmt.Errorf("todo %d not found", id)
	}
	return t, err
}

// Remove deletes a step outright — open or done — and reports whether a row
// went. Todos keep no history, so there is nothing else to clean up and no
// error when the id is already gone: the caller wanted the step gone, and
// it is.
func (s *Service) Remove(ctx context.Context, id int64) (bool, error) {
	tag, err := s.DB.Exec(ctx, `DELETE FROM todos WHERE id = $1`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
