package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"atlas/internal/agent"
	"atlas/internal/config"
	"atlas/internal/llm"
	"atlas/internal/memory"
	"atlas/internal/tasks"
	"atlas/internal/testutil"
)

// doctorApp builds the same minimal fixture the other app tests use, plus a config with a real data
// directory so the disk check has something to stat. The extensions stay at their zero value: the
// doctor must cope with a half-built app by skipping what is not there, not by failing.
func doctorApp(t *testing.T) *App {
	t.Helper()
	d := testutil.DB(t)
	fake := testutil.NewFakeLLM(t)
	r, st := testutil.Setup(t, d, fake)
	mem := memory.New(d.Pool, r, st)
	a := &App{
		Cfg:      &config.Config{DataDir: t.TempDir()},
		DB:       d,
		LLM:      r,
		Memory:   mem,
		Settings: st,
		Sessions: agent.NewSessionStore(d.Pool),
		Tasks:    tasks.NewStore(d.Pool),
	}
	a.Engine = agent.NewEngine(agent.Deps{DB: d.Pool, LLM: r, Sessions: a.Sessions, Tasks: a.Tasks, Memory: mem, Settings: st})
	return a
}

func findCheck(rep DoctorReport, name string) *DoctorCheck {
	for i := range rep.Checks {
		if rep.Checks[i].Name == name {
			return &rep.Checks[i]
		}
	}
	return nil
}

// The report has the promised shape: every check named, ok-flagged and detailed, the local checks
// present and passing against a healthy fixture, and the provider probe finding the fixture's fake
// endpoint reachable.
func TestDoctorHealthyFixture(t *testing.T) {
	a := doctorApp(t)
	rep := a.Doctor(context.Background())
	if len(rep.Checks) == 0 {
		t.Fatal("no checks ran")
	}
	seen := map[string]bool{}
	for _, c := range rep.Checks {
		if strings.TrimSpace(c.Name) == "" {
			t.Fatalf("a check has no name: %+v", c)
		}
		if c.Detail == "" {
			t.Fatalf("check %q has no detail", c.Name)
		}
		seen[c.Name] = true
	}
	for _, name := range []string{"runtime", "database", "disk space", "models", "provider fake"} {
		if !seen[name] {
			t.Fatalf("check %q missing; got %+v", name, rep.Checks)
		}
	}
	for _, name := range []string{"database", "models", "provider fake"} {
		if c := findCheck(rep, name); !c.OK {
			t.Fatalf("check %q should pass on the healthy fixture, got %q", name, c.Detail)
		}
	}
	if c := findCheck(rep, "database"); !strings.Contains(c.Detail, "migrations applied") {
		t.Fatalf("database check does not report migrations: %q", c.Detail)
	}
}

// A provider whose endpoint is dead shows up as a not-ok finding — the call itself still returns
// the report, which is the whole point: a broken subsystem is a result, not an error.
func TestDoctorBrokenProviderIsAFindingNotAFailure(t *testing.T) {
	a := doctorApp(t)
	// port 1 on loopback: nothing listens there, so the connection is refused at once
	if _, err := a.LLM.Store().SaveProvider(context.Background(), llm.Provider{
		Name: "dead", Kind: "custom", BaseURL: "http://127.0.0.1:1/v1", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	rep := a.Doctor(context.Background())
	c := findCheck(rep, "provider dead")
	if c == nil {
		t.Fatalf("no check for the dead provider: %+v", rep.Checks)
	}
	if c.OK {
		t.Fatalf("the dead provider should be reported as not ok: %+v", c)
	}
	// the rest of the report survives it
	if db := findCheck(rep, "database"); db == nil || !db.OK {
		t.Fatalf("the database check should be unaffected: %+v", db)
	}
	if fake := findCheck(rep, "provider fake"); fake == nil || !fake.OK {
		t.Fatalf("the healthy provider should still pass: %+v", fake)
	}
}

// Doctor must not hang when the caller's context has no deadline of its own, and must respect a
// cancelled one promptly.
func TestDoctorRespectsContext(t *testing.T) {
	a := doctorApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep := a.Doctor(ctx) // must still return, not error or block
	if len(rep.Checks) == 0 {
		t.Fatal("a cancelled context must still yield the local checks")
	}
	done := make(chan DoctorReport, 1)
	go func() { done <- a.Doctor(context.Background()) }()
	select {
	case <-done:
	case <-time.After(doctorTimeout + 5*time.Second):
		t.Fatal("Doctor did not return within its own timeout")
	}
}
