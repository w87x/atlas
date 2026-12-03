package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/tools"
)

// rss_read sends the feed URL — query string and all — to the feed's owner: from a tainted run, a
// URL carrying a credential or a private address must ask first (same rule as web_fetch).
func TestRSSReadAsksWhenTheURLCarriesSecrets(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Feed</title><item><title>one</title></item></channel></rss>`)
	}))
	defer site.Close()
	reg, deps, _, _ := setup(t)
	if err := deps.Settings.Set(context.Background(), "web", map[string]any{"allow_private": true}); err != nil {
		t.Fatal(err)
	}
	rss, _ := reg.Get("rss_read")
	args, _ := json.Marshal(map[string]any{"url": site.URL + "/feed?token=abcdefghij1234567"})
	denied := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { return "deny", nil }}
	if _, err := rss.Run(context.Background(), denied, args); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("a tainted rss_read of a URL carrying a token must ask, got: %v", err)
	}
	allowed := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { return "allow", nil }}
	if out, err := rss.Run(context.Background(), allowed, args); err != nil || !strings.Contains(out, "Feed") {
		t.Fatalf("an allowed read goes through: %q %v", out, err)
	}
	clean := &tools.Env{Agent: "Atlas",
		Ask: func(_ context.Context, _ tools.Question) (string, error) {
			t.Fatal("a clean run must not be asked")
			return "", nil
		}}
	if out, err := rss.Run(context.Background(), clean, args); err != nil || !strings.Contains(out, "Feed") {
		t.Fatalf("a clean run reads without asking: %q %v", out, err)
	}
}
