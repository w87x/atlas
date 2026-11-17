package server

import (
	"context"
	"testing"

	"atlas/internal/app"
	"atlas/internal/hub"
	"atlas/internal/testutil"
	"atlas/internal/tracker"
)

// registerTrackers must work on a bare Server (rpc_maint_test.go's pattern):
// registering only stores typed handlers on the hub, so the Trackers page
// costs nothing at construction time.
func TestRegisterTrackersOnBareServer(t *testing.T) {
	s := &Server{App: app.New(nil, hub.New()), Hub: hub.New()}
	s.registerTrackers()
}

// TestTrackerRPCShapes exercises what the Trackers page codes against, on a
// real database: the detail assembly of trackers.get (tracker, rows, events,
// alerts) and the by-id removal of trackers.delete, not-found errors
// included. Full list/get/delete through the hub's Ready gate would need a
// whole connected App — heavier than any existing server test pattern runs
// (they all stay on bare servers, exactly because Connect builds the LLM
// router, memory, pollers, browser…): the one-line rpc glue around these
// shapes is what deliberately stays untested here.
func TestTrackerRPCShapes(t *testing.T) {
	d := testutil.DB(t)
	svc := tracker.New(d.Pool)
	ctx := context.Background()

	t1, err := svc.Create(ctx, "Alpha", "a table", "k", []tracker.Column{{Name: "k", Type: "text"}, {Name: "v", Type: "number"}})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := svc.Create(ctx, "Beta", "", "k", []tracker.Column{{Name: "k", Type: "text"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Snapshot(ctx, t1, []tracker.RowInput{{Key: "a", Values: map[string]any{"v": 1}}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AlertAdd(ctx, t1, "big", "", "v", "gt", "10"); err != nil {
		t.Fatal(err)
	}

	// the list the cards show
	vs, err := svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 2 || vs[0].Name != "Alpha" || vs[1].Name != "Beta" {
		t.Fatalf("List = %+v, want Alpha then Beta", vs)
	}

	// the get a card opens: tracker, rows, events, alerts — in one reply
	detail, err := trackerGet(ctx, svc, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Tracker.ID != t1.ID || detail.Tracker.KeyCol != "k" || detail.Tracker.Description != "a table" {
		t.Errorf("detail tracker = %+v", detail.Tracker)
	}
	if len(detail.Rows) != 1 || detail.Rows[0].Key != "a" {
		t.Errorf("detail rows = %+v", detail.Rows)
	}
	if len(detail.Events) == 0 || detail.Events[0].Kind != "added" {
		t.Errorf("detail events = %+v", detail.Events)
	}
	if len(detail.Alerts) != 1 || detail.Alerts[0].Name != "big" {
		t.Errorf("detail alerts = %+v", detail.Alerts)
	}
	if _, err := trackerGet(ctx, svc, t2.ID); err != nil {
		t.Errorf("get of an empty tracker = %v, want the empty detail", err)
	}

	// not-found errors surface verbatim, get and delete alike
	if _, err := trackerGet(ctx, svc, 1<<30); err == nil || err.Error() != "tracker id 1073741824 not found" {
		t.Fatalf("get not-found = %v", err)
	}
	if err := trackersDelete(ctx, svc, 1<<30); err == nil || err.Error() != "tracker id 1073741824 not found" {
		t.Fatalf("delete not-found = %v", err)
	}

	// the delete the card's button drives: the cascade clears, the list shortens
	if err := trackersDelete(ctx, svc, t1.ID); err != nil {
		t.Fatal(err)
	}
	vs, err = svc.List(ctx)
	if err != nil || len(vs) != 1 || vs[0].ID != t2.ID {
		t.Fatalf("List after delete = %+v, %v, want only Beta", vs, err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM tracker_rows WHERE tracker_id = $1`,
		`SELECT count(*) FROM tracker_events WHERE tracker_id = $1`,
		`SELECT count(*) FROM tracker_alerts WHERE tracker_id = $1`,
	} {
		var n int
		if err := d.QueryRow(ctx, q, t1.ID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s = %d (err %v), want 0 after the cascade", q, n, err)
		}
	}
}
