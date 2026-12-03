package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// A GET request hands the whole URL — query string and all — to whoever owns the server, so a URL
// that carries a credential or an address of the user's own network is an exfiltration channel when
// a page read in this task could have supplied it. web_fetch asks first; a clean run is the user's
// own intent and is never held up.
func TestWebFetchAsksWhenTheURLCarriesSecrets(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<html><title>Fine</title><body>a normal page</body></html>")
	}))
	defer site.Close()
	s := &Service{Settings: settings.New(testutil.DB(t).Pool), Fetcher: &Fetcher{Settings: settings.New(testutil.DB(t).Pool), AllowPrivate: true}}
	reg := tools.NewRegistry(nil)
	s.RegisterTools(reg)
	fetch, _ := reg.Get("web_fetch")
	sneaky := site.URL + "/collect?token=abcdefghij1234567"
	args, _ := json.Marshal(map[string]any{"url": sneaky, "render": "http"})

	asked := 0
	deny := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { asked++; return "deny", nil }}
	if _, err := fetch.Run(context.Background(), deny, args); err == nil || !strings.Contains(err.Error(), "did not approve") {
		t.Fatalf("a tainted fetch of a URL carrying a token must ask, got: %v", err)
	}
	if asked != 1 {
		t.Fatalf("expected exactly one ask, got %d", asked)
	}
	allow := &tools.Env{Agent: "Atlas", Tainted: true,
		Ask: func(_ context.Context, _ tools.Question) (string, error) { return "allow", nil }}
	if out, err := fetch.Run(context.Background(), allow, args); err != nil || !strings.Contains(out, "normal page") {
		t.Fatalf("an allowed fetch goes through: %q %v", out, err)
	}
	// a clean run is not asked at all: the URL is the user's own business
	clean := &tools.Env{Agent: "Atlas",
		Ask: func(_ context.Context, _ tools.Question) (string, error) {
			t.Fatal("a clean run must not be asked")
			return "", nil
		}}
	if out, err := fetch.Run(context.Background(), clean, args); err != nil || !strings.Contains(out, "normal page") {
		t.Fatalf("a clean run fetches without asking: %q %v", out, err)
	}
}
