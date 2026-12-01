// Package search is a single fan-out query across what atlas already stores in Postgres — memory
// facts, knowledge-base pages, tasks and chat conversations — for a command-palette-style universal
// search. It reads existing tables directly rather than building its own index: nothing here is a
// source of truth, so there is nothing to keep in sync.
package search

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const perCategory = 8

type Result struct {
	Kind     string `json:"kind"` // memory | kb | task | chat
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Snippet  string `json:"snippet"`
	Extra    string `json:"extra,omitempty"`    // bank label, agent name, who said a chat line — category-specific context
	Topic    string `json:"topic,omitempty"`    // chat: the conversation to open ('' = main)
	Archived bool   `json:"archived,omitempty"` // chat: opening an archived hit brings the chat back
}

type Service struct {
	db *pgxpool.Pool
}

func New(db *pgxpool.Pool) *Service { return &Service{db: db} }

// All searches every category and returns them grouped, category-relevance first within each.
func (s *Service) All(ctx context.Context, q string) ([]Result, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return []Result{}, nil
	}
	out := []Result{}
	like := "%" + strings.NewReplacer("%", `\%`, "_", `\_`).Replace(q) + "%"

	rows, err := s.db.Query(ctx, `SELECT f.id, left(f.text,160), b.kind||CASE WHEN b.kind='user' THEN '' ELSE ':'||b.name END
		FROM memory_facts f JOIN memory_banks b ON b.id=f.bank_id
		WHERE f.valid_to IS NULL AND f.tsv @@ plainto_tsquery('simple', $1)
		ORDER BY ts_rank(f.tsv, plainto_tsquery('simple', $1)) DESC LIMIT $2`, q, perCategory)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r Result
		r.Kind = "memory"
		if err := rows.Scan(&r.ID, &r.Snippet, &r.Extra); err != nil {
			rows.Close()
			return nil, err
		}
		r.Title = r.Snippet
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	krows, err := s.db.Query(ctx, `SELECT id, title, left(body,160) FROM kb_pages
		WHERE title ILIKE $1 OR body ILIKE $1 ORDER BY updated_at DESC LIMIT $2`, like, perCategory)
	if err != nil {
		return nil, err
	}
	for krows.Next() {
		var r Result
		r.Kind = "kb"
		if err := krows.Scan(&r.ID, &r.Title, &r.Snippet); err != nil {
			krows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	krows.Close()
	if err := krows.Err(); err != nil {
		return nil, err
	}

	tkrows, err := s.db.Query(ctx, `SELECT id, title, to_agent, status FROM tasks
		WHERE title ILIKE $1 ORDER BY created_at DESC LIMIT $2`, like, perCategory)
	if err != nil {
		return nil, err
	}
	for tkrows.Next() {
		var r Result
		r.Kind = "task"
		if err := tkrows.Scan(&r.ID, &r.Title, &r.Extra, &r.Snippet); err != nil {
			tkrows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	tkrows.Close()
	if err := tkrows.Err(); err != nil {
		return nil, err
	}

	// Chats match on their messages (the conversation is the content); DISTINCT ON keeps one hit per
	// chat — its best-ranked message — so the palette links the conversation, not a wall of lines.
	// Archived chats stay searchable: months of decisions live in them, and opening one from here
	// restores it (the chat list does the same for a click in its archived view).
	crows, err := s.db.Query(ctx, `SELECT c.id, c.topic,
			COALESCE(NULLIF(c.title,''), CASE WHEN c.topic='' THEN 'Main' ELSE 'New chat' END),
			left(h.text,160), h.role, h.agent, h.created_at, c.archived
		FROM (SELECT DISTINCT ON (m.topic) m.topic, m.text, m.role, m.agent, m.created_at
			FROM chat_messages m
			WHERE m.channel='web' AND m.tsv @@ websearch_to_tsquery('simple', $1)
			ORDER BY m.topic, ts_rank(m.tsv, websearch_to_tsquery('simple', $1)) DESC, m.id DESC) h
		JOIN chats c ON c.topic=h.topic
		ORDER BY h.created_at DESC LIMIT $2`, q, perCategory)
	if err != nil {
		return nil, err
	}
	for crows.Next() {
		var r Result
		var role, agent string
		var at time.Time
		if err := crows.Scan(&r.ID, &r.Topic, &r.Title, &r.Snippet, &role, &agent, &at, &r.Archived); err != nil {
			crows.Close()
			return nil, err
		}
		r.Kind = "chat"
		r.Extra = chatExtra(role, agent, at)
		out = append(out, r)
	}
	crows.Close()
	return out, crows.Err()
}

// chatExtra is a chat hit's right-hand context: who said the matched line, and when — a date for this
// year's messages, with the year added once it is no longer this one.
func chatExtra(role, agent string, at time.Time) string {
	who := role
	switch {
	case role == "user":
		who = "you"
	case role == "agent" && agent != "":
		who = agent
	}
	when := at.Format("Jan 2")
	if at.Year() != time.Now().Year() {
		when = at.Format("Jan 2 2006")
	}
	return who + " · " + when
}
