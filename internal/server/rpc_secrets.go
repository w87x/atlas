package server

import (
	"context"
	"errors"
	"strings"

	"atlas/internal/secrets"
)

// registerSecrets exposes the card vault to Settings. The RPC is the user side; the model side
// is secret_list, which never returns a value. secret.list is masked by construction (Card
// carries no value), so a UI bug cannot leak one either.
func (s *Server) registerSecrets() {
	a := s.App
	rpc(s, "secret.save", func(ctx context.Context, r struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Secret      string `json:"secret"`
	}) (bool, error) {
		if strings.TrimSpace(r.Name) == "" {
			return false, errors.New("name is required")
		}
		if r.Secret == "" {
			return false, errors.New("the value cannot be empty")
		}
		return true, a.Secrets.Save(ctx, strings.TrimSpace(r.Name), strings.TrimSpace(r.Description), r.Secret)
	})
	rpc(s, "secret.list", func(ctx context.Context, _ none) ([]secrets.Card, error) {
		return a.Secrets.List(ctx)
	})
	rpc(s, "secret.delete", func(ctx context.Context, r struct {
		Name string `json:"name"`
	}) (bool, error) {
		if strings.TrimSpace(r.Name) == "" {
			return false, errors.New("name is required")
		}
		return true, a.Secrets.Delete(ctx, strings.TrimSpace(r.Name))
	})
}
