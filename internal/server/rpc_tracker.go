package server

import (
	"context"

	"atlas/internal/tracker"
)

// registerTrackers exposes the three calls the Trackers page drives: the
// cards (trackers.list), one opened card's detail (trackers.get) and the
// delete button (trackers.delete). They are read-only conclusions over the
// tracker tables; the agent tools (tracker.RegisterTools) and the snapshot
// runs that write the data live elsewhere. a.Ext.Tracker is the same service
// the tools use (with its Notify/Brief callbacks); a local handle over the
// same tables is the fallback while extensions are not wired yet.
func (s *Server) registerTrackers() {
	a := s.App
	svc := func() *tracker.Service {
		if a.Ext.Tracker != nil {
			return a.Ext.Tracker
		}
		return &tracker.Service{DB: a.DB.Pool}
	}

	rpc(s, "trackers.list", func(ctx context.Context, _ none) ([]tracker.View, error) {
		return svc().List(ctx)
	})
	rpc(s, "trackers.get", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (trackerDetail, error) {
		return trackerGet(ctx, svc(), r.ID)
	})
	rpc(s, "trackers.delete", func(ctx context.Context, r struct {
		ID int64 `json:"id"`
	}) (bool, error) {
		if err := trackersDelete(ctx, svc(), r.ID); err != nil {
			return false, err
		}
		return true, nil
	})
}

// trackerDetail is trackers.get's reply: everything one opened card shows.
type trackerDetail struct {
	Tracker tracker.Tracker `json:"tracker"`
	Rows    []tracker.Row   `json:"rows"`
	Events  []tracker.Event `json:"events"`
	Alerts  []tracker.Alert `json:"alerts"`
}

// trackerGet loads everything an opened card needs in one reply: the tracker
// itself, all its rows (live first, missing at the bottom — the service
// sorts), its newest 50 events and its alerts.
func trackerGet(ctx context.Context, st *tracker.Service, id int64) (trackerDetail, error) {
	t, err := st.ByID(ctx, id)
	if err != nil { // includes the not-found error, verbatim
		return trackerDetail{}, err
	}
	rows, err := st.Rows(ctx, t, 0)
	if err != nil {
		return trackerDetail{}, err
	}
	events, err := st.Events(ctx, t, 50)
	if err != nil {
		return trackerDetail{}, err
	}
	alerts, err := st.Alerts(ctx, t)
	if err != nil {
		return trackerDetail{}, err
	}
	return trackerDetail{Tracker: *t, Rows: rows, Events: events, Alerts: alerts}, nil
}

// trackersDelete removes a tracker by id; its rows, events and alerts
// cascade with it.
func trackersDelete(ctx context.Context, st *tracker.Service, id int64) error {
	t, err := st.ByID(ctx, id)
	if err != nil {
		return err
	}
	return st.RemoveTracker(ctx, t)
}
