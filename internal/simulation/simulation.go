// Package simulation is the runtime sim lane: started with ATLAS_SIMULATION=true,
// atlas answers its integrations from fixtures instead of contacting real
// services — the whole tool surface can be exercised without a NAS, bot tokens,
// tracker accounts or API spend, and nothing a simulated run does escapes the
// lane. Each integration keeps its fixtures beside itself (a sim.go); this
// package holds the mode itself: the switch, the database split, and the record
// that keeps a simulated instance from reusing the live database and back.
package simulation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Env is the switch, read once at boot.
const Env = "ATLAS_SIMULATION"

// Enabled reports whether this process runs in the sim lane.
func Enabled() bool { return os.Getenv(Env) == "true" }

var dbnameRE = regexp.MustCompile(`dbname=(\S+)`)

// SuffixDSN points a connection string at the simulation database: the database
// name gains a "_sim" suffix. It understands the two shapes atlas sees — a
// postgres URL and a keyword string — and returns anything unrecognised
// unchanged; the mode record is the safety net, not the string surgery.
func SuffixDSN(dsn string) string {
	if dsn == "" {
		return dsn
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil || u.Path == "" || u.Path == "/" {
			return dsn
		}
		name := strings.Trim(u.Path, "/")
		if name == "" || strings.HasSuffix(name, "_sim") {
			return dsn
		}
		u.Path = "/" + name + "_sim"
		return u.String()
	}
	m := dbnameRE.FindStringSubmatch(dsn)
	if m == nil || strings.HasSuffix(m[1], "_sim") || strings.ContainsAny(m[1], "'\"") {
		return dsn
	}
	return strings.Replace(dsn, "dbname="+m[1], "dbname="+m[1]+"_sim", 1)
}

// EnsureMode records which world a database belongs to, the first time one of
// them boots: runtime_mode is written once and a mismatch with the running
// configuration is fatal, so a simulated instance cannot pick up the live
// database (its runs would land in the real chat history) and the live one
// cannot pick up a simulated one. A simulation start on an unclassified
// database that already holds chats is refused too — that one might be the
// live instance's.
func EnsureMode(ctx context.Context, db *pgxpool.Pool, enabled bool) error {
	want := "normal"
	if enabled {
		want = "simulation"
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var got string
	err = tx.QueryRow(ctx, `SELECT value FROM meta WHERE key='runtime_mode'`).Scan(&got)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// The main chat (topic '') is seeded by every fresh database; what a
		// live instance accumulates are the chats with a topic of their own.
		var existing int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM chats WHERE topic <> ''`).Scan(&existing); err != nil {
			return err
		}
		if enabled && existing > 0 {
			return fmt.Errorf("cannot enable simulation on an existing unclassified database (%d chats in it)", existing)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO meta(key,value) VALUES('runtime_mode',$1)`, want); err != nil {
			return err
		}
	case err != nil:
		return err
	case got != want:
		return fmt.Errorf("database belongs to a %s instance but this one runs %s", got, want)
	}
	return tx.Commit(ctx)
}
