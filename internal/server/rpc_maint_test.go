package server

import (
	"testing"

	"atlas/internal/app"
	"atlas/internal/hub"
	"atlas/internal/maint"
)

// registerMaint must work on a bare Server (pages_test.go's pattern): registering only stores
// handlers on the hub, so the Maintenance and Reset cards cost nothing at construction time.
func TestRegisterMaintOnBareServer(t *testing.T) {
	s := &Server{App: app.New(nil, hub.New()), Hub: hub.New()}
	s.registerMaint()
}

// The toast sentence leaves the zero counts out and pluralises the rest.
func TestCleanupSummary(t *testing.T) {
	for r, want := range map[maint.Result]string{
		{}:                               "Nothing past the retention yet",
		{Logs: 1, Tasks: 2}:              "Removed 1 log entry, 2 tasks",
		{Logs: 2, Tasks: 0}:              "Removed 2 log entries",
		{Sessions: 1}:                    "Removed 1 session",
		{Logs: 3, Tasks: 2, Sessions: 5}: "Removed 3 log entries, 2 tasks, 5 sessions",
	} {
		if got := cleanupSummary(r); got != want {
			t.Fatalf("cleanupSummary(%+v) = %q, want %q", r, got, want)
		}
	}
}

// The only moderation the server does on a reset is naming a scope maint knows.
func TestResetScope(t *testing.T) {
	for _, ok := range []string{"data", "all"} {
		if _, err := resetScope(ok); err != nil {
			t.Fatalf("scope %q: %v", ok, err)
		}
	}
	if _, err := resetScope("everything"); err == nil {
		t.Fatal("an unknown scope must be refused")
	}
}
