package server

import (
	"testing"

	"atlas/internal/app"
	"atlas/internal/hub"
)

// registerSecrets must work on a bare Server (the pages_test.go pattern): registering only stores
// handlers on the hub, so the Secrets card costs nothing at construction time.
func TestRegisterSecretsOnBareServer(t *testing.T) {
	s := &Server{App: app.New(nil, hub.New()), Hub: hub.New()}
	s.registerSecrets()
}
