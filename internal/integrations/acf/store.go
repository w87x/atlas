// Package acf wires github.com/w87x/acf — the anti-cloud-flare challenge
// solver — into atlas.
//
// The acf client fetches a URL, detects the Cloudflare-style challenges in
// front of it and passes them with a chain of engines: embedded goja JS
// (in-process, needs nothing), a real Chrome over DevTools (cdp) and an
// OpenAI-compatible LLM (llm). Cookies, the UA-bound cf_clearance token and
// the solve attempts are kept in a store.
//
// Atlas brings its own store: PostgresStore implements the acf.Store interface
// over the main database (migration 127_acf.sql), so the clearance cache is
// migrated, backed up and inspected with everything else instead of living in
// a second SQLite file. The settings live under the "acf" key plus the browser
// panel (remote DevTools URL, Chrome binary); Service implements web.Solver,
// which is how the web fetch ladder reaches the solver — a wall in front of a
// web_fetch, web_crawl or web_extract page is handed to acf before FlareSolverr
// and the browser, and a host it cleared is reused by every web_* tool until
// the clearance expires. cf_cache exposes what the store holds.
package acf

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	cf "github.com/w87x/acf"
)

// PostgresStore is the acf.Store over atlas's main database. The schema mirrors
// acf's SQLite one — same columns, same unix seconds — so the store behaves
// the same wherever the acf library runs. Close is a no-op: the pool is owned
// by the app, not by the store.
type PostgresStore struct {
	pool *pgxpool.Pool
}

var _ cf.Store = (*PostgresStore)(nil)

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

func (s *PostgresStore) Cookies(ctx context.Context, host string) ([]*cf.Cookie, error) {
	rows, err := s.pool.Query(ctx, `SELECT name, value, path, domain, expires, secure, httponly, updated
		FROM acf_cookies WHERE host = $1`, strings.ToLower(host))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*cf.Cookie
	now := time.Now()
	for rows.Next() {
		var (
			c                cf.Cookie
			expires, updated int64
		)
		if err := rows.Scan(&c.Name, &c.Value, &c.Path, &c.Domain, &expires, &c.Secure, &c.HTTPOnly, &updated); err != nil {
			return nil, err
		}
		if expires > 0 {
			c.Expires = time.Unix(expires, 0).UTC()
			if c.Expires.Before(now) {
				continue // expired: acf's SQLite store drops it on read, this does the same
			}
		}
		c.Updated = time.Unix(updated, 0)
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) PutCookies(ctx context.Context, host string, cookies []*cf.Cookie) error {
	host = strings.ToLower(host)
	const up = `INSERT INTO acf_cookies(host,name,value,path,domain,expires,secure,httponly,updated)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (host,name,path) DO UPDATE SET
			value=excluded.value, domain=excluded.domain, expires=excluded.expires,
			secure=excluded.secure, httponly=excluded.httponly, updated=excluded.updated`
	now := time.Now().Unix()
	for _, c := range cookies {
		var exp int64
		if !c.Expires.IsZero() {
			exp = c.Expires.Unix()
		}
		dom := c.Domain
		if dom == "" {
			dom = host
		}
		if _, err := s.pool.Exec(ctx, up, host, c.Name, c.Value, c.Path, dom, exp, c.Secure, c.HTTPOnly, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) Clearance(ctx context.Context, host string) (*cf.Clearance, error) {
	var (
		c                       cf.Clearance
		obtained, expires, hits int64
	)
	err := s.pool.QueryRow(ctx, `SELECT host, value, user_agent, obtained, expires, hits
		FROM acf_clearance WHERE host = $1`, strings.ToLower(host)).
		Scan(&c.Host, &c.Value, &c.UserAgent, &obtained, &expires, &hits)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Obtained = time.Unix(obtained, 0)
	c.Expires = time.Unix(expires, 0)
	c.Hits = hits
	return &c, nil
}

func (s *PostgresStore) PutClearance(ctx context.Context, host, value, ua string, obtained, expires time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO acf_clearance(host,value,user_agent,obtained,expires,hits)
		VALUES($1,$2,$3,$4,$5,1)
		ON CONFLICT (host) DO UPDATE SET
			value=excluded.value, user_agent=excluded.user_agent,
			obtained=excluded.obtained, expires=excluded.expires, hits=acf_clearance.hits+1`,
		strings.ToLower(host), value, ua, obtained.Unix(), expires.Unix())
	return err
}

func (s *PostgresStore) BumpClearance(ctx context.Context, host string) error {
	_, err := s.pool.Exec(ctx, `UPDATE acf_clearance SET hits = hits + 1 WHERE host = $1`, strings.ToLower(host))
	return err
}

func (s *PostgresStore) InvalidateClearance(ctx context.Context, host string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM acf_clearance WHERE host = $1`, strings.ToLower(host))
	return err
}

func (s *PostgresStore) Sites(ctx context.Context) ([]*cf.SiteInfo, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.host, c.value, c.user_agent, c.obtained, c.expires, c.hits,
		(SELECT COUNT(*) FROM acf_cookies k WHERE k.host = c.host AND (k.expires = 0 OR k.expires > extract(epoch from now())::bigint))
		FROM acf_clearance c ORDER BY c.obtained DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*cf.SiteInfo
	for rows.Next() {
		var (
			si                      cf.SiteInfo
			obtained, expires, hits int64
		)
		if err := rows.Scan(&si.Host, &si.Clearance, &si.UserAgent, &obtained, &expires, &hits, &si.Cookies); err != nil {
			return nil, err
		}
		si.Obtained = time.Unix(obtained, 0)
		si.Expires = time.Unix(expires, 0)
		si.Hits = hits
		out = append(out, &si)
	}
	return out, rows.Err()
}

func (s *PostgresStore) ClearSite(ctx context.Context, host string) error {
	host = strings.ToLower(host)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM acf_cookies WHERE host = $1`, host); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM acf_clearance WHERE host = $1`, host); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresStore) KVGet(ctx context.Context, key string) (string, error) {
	var v string
	err := s.pool.QueryRow(ctx, `SELECT value FROM acf_kv WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *PostgresStore) KVPut(ctx context.Context, key, value string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO acf_kv(key,value) VALUES($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *PostgresStore) LogAttempt(ctx context.Context, a cf.Attempt) error {
	if a.At.IsZero() {
		a.At = time.Now()
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO acf_attempts(host,url,at,engine,status,ms,note)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, a.Host, a.URL, a.At.Unix(), a.Engine, a.Status, a.MS, a.Note)
	return err
}

func (s *PostgresStore) Attempts(ctx context.Context, host string, limit int) ([]cf.Attempt, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `SELECT id, host, url, at, engine, status, ms, note
		FROM acf_attempts WHERE host = $1 ORDER BY id DESC LIMIT $2`, strings.ToLower(host), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cf.Attempt
	for rows.Next() {
		var (
			a      cf.Attempt
			at, ms int64
		)
		if err := rows.Scan(&a.ID, &a.Host, &a.URL, &at, &a.Engine, &a.Status, &ms, &a.Note); err != nil {
			return nil, err
		}
		a.At = time.Unix(at, 0)
		a.MS = ms
		out = append(out, a)
	}
	return out, rows.Err()
}

// Close is a no-op: the pgx pool belongs to the app, not to the store.
func (s *PostgresStore) Close() error { return nil }
