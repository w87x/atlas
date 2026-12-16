// Package secrets is the card vault: named credentials the user keeps in Settings and the agent
// references without ever seeing the value. The model learns a card exists through secret_list
// (name and description only) and asks for it by name in the fields that accept it (browser_type
// text); the value is resolved inside the tool at execution time and scrubbed from everything the
// tool returns. Until now a credential the integrations did not cover could only reach a tool by
// being typed into the conversation, where it landed in chat text, tool previews and memory.
//
// Only the user creates cards (Settings or the secret.save RPC); the model has no write access to
// the vault. Storage is plaintext like every other credential in the settings store — same trust
// boundary (the machine the user already trusts with their NAS password); what changes is that
// the model context never holds the value.
package secrets

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Card is one named credential, as the UI and the model see it: never the value.
type Card struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type Store struct {
	db *pgxpool.Pool
}

func New(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Save creates or updates a card by name. Host-side only: called from Settings, never from a tool.
func (s *Store) Save(ctx context.Context, name, description, secret string) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO secrets (name, description, secret) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET description = $2, secret = $3, updated_at = now()`,
		name, description, secret)
	return err
}

// List returns every card without its value.
func (s *Store) List(ctx context.Context) ([]Card, error) {
	rows, err := s.db.Query(ctx, `SELECT name, description, updated_at FROM secrets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Card
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.Name, &c.Description, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Resolve returns the value of a card, for the tool edge that substitutes it at execution time.
// A missing card is an error naming what exists, so a run can recover by telling the user which
// card to create instead of guessing or asking for the raw credential.
func (s *Store) Resolve(ctx context.Context, name string) (string, error) {
	var secret string
	err := s.db.QueryRow(ctx, `SELECT secret FROM secrets WHERE name = $1`, name).Scan(&secret)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &UnknownError{Name: name, Known: s.names(ctx)}
	}
	return secret, err
}

func (s *Store) names(ctx context.Context) []string {
	rows, err := s.db.Query(ctx, `SELECT name FROM secrets ORDER BY name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// UnknownError names a card reference nothing in the vault matches.
type UnknownError struct {
	Name  string
	Known []string
}

func (u *UnknownError) Error() string {
	if len(u.Known) == 0 {
		return "the vault is empty: no secret cards exist yet (create one in Settings → Secrets)"
	}
	return "no secret card named " + u.Name + " exists (cards: " + strings.Join(u.Known, ", ") +
		"); ask the user to create it in Settings → Secrets"
}

// Delete removes a card.
func (s *Store) Delete(ctx context.Context, name string) error {
	ct, err := s.db.Exec(ctx, `DELETE FROM secrets WHERE name = $1`, name)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return &UnknownError{Name: name, Known: s.names(ctx)}
	}
	return nil
}
