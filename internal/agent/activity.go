package agent

import (
	"sort"
	"time"
)

// RootActivity maps each top-level run to its latest sign of life (unix ms),
// and reports which of them are waiting for a user's answer.
func (e *Engine) RootActivity() (latest map[int64]int64, asking map[int64]bool, runs map[int64]ActiveRun) {
	list := e.ActiveRuns()
	runs = map[int64]ActiveRun{}
	for _, r := range list {
		runs[r.ID] = r
	}
	waiting := map[int64]bool{}
	e.mu.Lock()
	for _, pa := range e.asks {
		waiting[pa.Run.ID] = true
	}
	e.mu.Unlock()
	root := func(r ActiveRun) int64 {
		for i := 0; r.ParentRun != 0 && i < 16; i++ {
			p, ok := runs[r.ParentRun]
			if !ok {
				break
			}
			r = p
		}
		return r.ID
	}
	latest, asking = map[int64]int64{}, map[int64]bool{}
	for _, r := range list {
		id := root(r)
		if r.LastActive > latest[id] {
			latest[id] = r.LastActive
		}
		if waiting[r.ID] {
			asking[id] = true
		}
	}
	return latest, asking, runs
}

// StalledRuns lists top-level runs that have shown no sign of life for at least idle — no model call,
// tool call or tokens. A run waiting for the user's answer is not stalled.
func (e *Engine) StalledRuns(idle time.Duration) []ActiveRun {
	latest, asking, byID := e.RootActivity()
	var out []ActiveRun
	now := time.Now().UnixMilli()
	for id, at := range latest {
		r := byID[id]
		if r.IsChat || asking[id] || at == 0 || time.Duration(now-at)*time.Millisecond < idle {
			continue
		}
		r.LastActive = at
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
