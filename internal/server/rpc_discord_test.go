package server

import (
	"testing"

	"atlas/internal/app"
	"atlas/internal/hub"
)

// registerDiscord must work on a bare Server (rpc_maint_test.go's pattern):
// registering only stores typed handlers on the hub, so the Integrations tab
// costs nothing at construction time.
func TestRegisterDiscordOnBareServer(t *testing.T) {
	s := &Server{App: app.New(nil, hub.New()), Hub: hub.New()}
	s.registerDiscord()
}
