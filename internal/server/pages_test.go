package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/app"
	"atlas/internal/hub"
)

// The static connect pages speak the assistant's name — with nothing configured yet they must
// fall back to the fixed Atlas (the display-name substitution itself is covered by the app's
// DisplayName tests; the pages read it from there).
func TestOAuthCallbackPageFallsBackToAtlas(t *testing.T) {
	s := &Server{App: app.New(nil, hub.New())}
	w := httptest.NewRecorder()
	s.oauthCallback(w, httptest.NewRequest(http.MethodGet, "/oauth/callback?error=denied", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 before setup", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "<title>Atlas</title>") || !strings.Contains(body, "Atlas is not ready") {
		t.Fatalf("the pre-setup page must say Atlas, got: %s", body)
	}
}
