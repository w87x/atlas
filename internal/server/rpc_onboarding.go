package server

import (
	"context"
)

// registersOnboarding exposes the Teach-the-assistant path: the same get-to-know-you
// interview the setup wizard queues once, re-runnable any time (see app/onboard.go).
func (s *Server) registerOnboarding() {
	a := s.App
	rpc(s, "onboarding.interview", func(ctx context.Context, _ none) (bool, error) {
		if _, err := a.QueueInterview(ctx); err != nil {
			return false, err
		}
		return true, nil
	})
}
