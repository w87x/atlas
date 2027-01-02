package acf

import (
	"context"
	"fmt"

	"atlas/internal/integrations/rutracker"
	"atlas/internal/web"
)

// TrackerSolver adapts the acf solver to the rutracker client's ChallengeSolver:
// the tracker's session needs the clearance cookies and the user agent they are
// bound to — the pair it sends back on every request, because a clearance
// presented under another user agent re-triggers the challenge.
//
// acf already keeps both in the atlas database: a solve leaves the host's
// cookies and the UA-bound clearance row behind, so the adapter asks the store
// rather than guessing — the clearance row's user agent is the one acf actually
// fetched with (recomputing it from settings would drift the moment an engine
// defaults to a different agent).
type TrackerSolver struct{ svc *Service }

var _ rutracker.ChallengeSolver = (*TrackerSolver)(nil)

// NewTrackerSolver wraps the service for the rutracker wiring (app/ext.go):
// the tracker keeps its Solver knob, the knob takes the solver.
func NewTrackerSolver(svc *Service) *TrackerSolver { return &TrackerSolver{svc: svc} }

// Solve fetches rawURL through the solver chain — cached clearance first, then
// the engine chain — and hands back the tracker's half of the result: the
// host's stored cookies plus the user agent its clearance is bound to. The
// tracker retries its request with the pair; solves stay rare, one per
// challenge, because the clearance is domain-bound.
func (t *TrackerSolver) Solve(ctx context.Context, rawURL string) (rutracker.Solution, error) {
	solved, err := t.svc.Solve(ctx, rawURL)
	if err != nil {
		return rutracker.Solution{}, err
	}
	ua, cookies, err := t.svc.sessionFor(ctx, rawURL)
	if err != nil {
		return rutracker.Solution{}, err
	}
	if len(cookies) == 0 && !solved.Cleared && web.LooksLikeChallenge(string(solved.Body)) {
		// Nothing stored and nothing cleared: the challenge stood against the
		// whole engine chain. The tracker's own error would only say the site
		// demanded a challenge — this names what the solver met.
		return rutracker.Solution{}, fmt.Errorf("the solver came back with the challenge still standing (engine %q, HTTP %d)", solved.Engine, solved.Status)
	}
	out := rutracker.Solution{UA: ua}
	for _, c := range cookies {
		if c.Name != "" && c.Value != "" {
			out.Cookies = append(out.Cookies, rutracker.SolutionCookie{Name: c.Name, Value: c.Value})
		}
	}
	return out, nil
}
