package simulation

import (
	"context"
	"testing"

	"atlas/internal/testutil"
)

func TestSuffixDSN(t *testing.T) {
	cases := []struct{ in, want string }{
		// the two shapes atlas sees: a URL and a keyword string
		{"postgres://postgres@127.0.0.1:5433/atlas?sslmode=disable", "postgres://postgres@127.0.0.1:5433/atlas_sim?sslmode=disable"},
		{"host=127.0.0.1 port=5433 dbname=atlas sslmode=disable", "host=127.0.0.1 port=5433 dbname=atlas_sim sslmode=disable"},
		// idempotent: a database already named for the lane stays put
		{"postgres://h/atlas_sim", "postgres://h/atlas_sim"},
		{"dbname=atlas_sim sslmode=disable", "dbname=atlas_sim sslmode=disable"},
		// anything unrecognised or quoted is left to the mode record
		{"dbname='atlas db' user=x", "dbname='atlas db' user=x"},
		{"postgres://h", "postgres://h"}, // no path
		{"", ""},
		{"just a string", "just a string"},
	}
	for _, c := range cases {
		if got := SuffixDSN(c.in); got != c.want {
			t.Errorf("SuffixDSN(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestEnsureMode(t *testing.T) {
	ctx := context.Background()

	// A fresh database: the simulation start records the mode, and repeats.
	d := testutil.DB(t)
	if err := EnsureMode(ctx, d.Pool, true); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if err := EnsureMode(ctx, d.Pool, true); err != nil {
		t.Fatalf("repeat ensure: %v", err)
	}
	var mode string
	if err := d.Pool.QueryRow(ctx, `SELECT value FROM meta WHERE key='runtime_mode'`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "simulation" {
		t.Fatalf("runtime_mode = %q, want simulation", mode)
	}

	// A live start on the simulated database is refused.
	if err := EnsureMode(ctx, d.Pool, false); err == nil {
		t.Fatal("live start on a simulation database must be refused")
	}

	// An unclassified database that already holds chats refuses simulation
	// too — that one might be the live instance's. (The seeded Main chat
	// doesn't count: every fresh database has exactly that one.)
	d2 := testutil.DB(t)
	if _, err := d2.Pool.Exec(ctx, `INSERT INTO chats(topic,title,auto_title) VALUES('c9','Side',false)`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureMode(ctx, d2.Pool, true); err == nil {
		t.Fatal("simulation on an unclassified database with chats must be refused")
	}
	// A live start classifies it, and a live repeat is fine.
	if err := EnsureMode(ctx, d2.Pool, false); err != nil {
		t.Fatalf("live ensure: %v", err)
	}
	if err := EnsureMode(ctx, d2.Pool, false); err != nil {
		t.Fatalf("live repeat ensure: %v", err)
	}
}
