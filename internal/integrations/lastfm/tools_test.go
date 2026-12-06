package lastfm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"atlas/internal/netguard"
	"atlas/internal/settings"
	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// ── fixture ──────────────────────────────────────────────────────────────────

// lfmFixture is a canned Audioscrobbler plus the stack behind it: the
// settings store (API key configured), the service and the registry.
type lfmFixture struct {
	t   *testing.T
	srv *httptest.Server
	st  *settings.Store
	reg *tools.Registry

	mu         sync.Mutex
	lastQ      url.Values
	reply      func(q url.Values) (int, string)
	configured bool
	call       func(tool string, args any) (string, error)
}

func newFixture(t *testing.T, reply func(q url.Values) (int, string)) *lfmFixture {
	f := &lfmFixture{t: t, reply: reply, configured: reply != nil}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.lastQ = cloneValues(q)
		rep := f.reply
		f.mu.Unlock()
		status, body := 200, `{"error":6,"message":"fixture: unexpected request"}`
		if rep != nil {
			status, body = rep(q)
		}
		if status != 200 {
			w.WriteHeader(status)
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(f.srv.Close)

	d := testutil.DB(t)
	f.st = settings.New(d.Pool)
	svc := New(f.st)
	if f.configured {
		if err := f.st.Set(context.Background(), settings.KeyLastfm, settings.LastFM{APIKey: "testkey"}); err != nil {
			t.Fatal(err)
		}
	}
	svc.baseURL = f.srv.URL
	svc.client = netguard.Client(true, clientTimeout)
	f.reg = tools.NewRegistry(d.Pool)
	RegisterTools(f.reg, svc)
	f.call = func(tool string, args any) (string, error) {
		t.Helper()
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		tl, ok := f.reg.Get(tool)
		if !ok {
			t.Fatalf("tool %q was not registered", tool)
		}
		return tl.Run(context.Background(), &tools.Env{Agent: "t"}, b)
	}
	return f
}

func cloneValues(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (f *lfmFixture) query() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneValues(f.lastQ)
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestRegisterToolsFlags(t *testing.T) {
	d := testutil.DB(t)
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, New(settings.New(d.Pool)))

	for _, name := range []string{"lastfm_find_similar", "lastfm_list_artist_tracks", "lastfm_list_artist_albums", "lastfm_list_album_tracks"} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("tool %s is not registered", name)
			continue
		}
		if tool.Category != "lastfm" {
			t.Errorf("%s: category = %q, want lastfm", name, tool.Category)
		}
		if tool.Risk != tools.RiskRead {
			t.Errorf("%s: risk = %v, want RiskRead", name, tool.Risk)
		}
		if !tool.Untrusted {
			t.Errorf("%s: output is remote API text — it must be Untrusted", name)
		}
		if tool.Params == nil {
			t.Errorf("%s: params schema missing", name)
		}
	}
}

func TestSimilarTracksGolden(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		switch {
		case q.Get("artist") == "Unknown":
			return 200, `{"error":6,"message":"The artist you supplied could not be found"}`
		case q.Get("artist") == "Broken":
			return 500, `<html>gateway is down</html>`
		default:
			return 200, `{"similartracks":{"track":[
				{"name":"Song 2","match":0.45,"artist":{"name":"Blur"}},
				{"name":"Uprising","match":0.5678,"artist":{"name":"Muse"}}
			]}}`
		}
	})

	out, err := f.call("lastfm_find_similar", map[string]any{
		"tracks": []string{"Radiohead - Creep", "no separator here", "Unknown - Track", "Broken - One"},
	})
	if err != nil {
		t.Fatal(err)
	}

	want :=
		"Input: Radiohead - Creep\n" +
			fmt.Sprintf("  %2d. %-6.1f%%  %s – %s", 1, 45.0, "Blur", "Song 2") + "\n" +
			fmt.Sprintf("  %2d. %-6.1f%%  %s – %s", 2, 56.8, "Muse", "Uprising") + "\n" +
			"\n" +
			"Input: no separator here\n" +
			"  Error: use \"Artist - Track\" format\n" +
			"\n" +
			"Input: Unknown - Track\n" +
			"  Error: The artist you supplied could not be found\n" +
			"\n" +
			"Input: Broken - One\n" +
			"  Error: Last.fm API: HTTP 500"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}

	// The request carried the module's parameter scheme.
	req := f.query()
	for param, want := range map[string]string{
		"method":      "track.getSimilar",
		"artist":      "Broken",
		"track":       "One",
		"api_key":     "testkey",
		"format":      "json",
		"limit":       "10",
		"autocorrect": "1",
	} {
		if got := req.Get(param); got != want {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
}

func TestSimilarTracksEmptyAndRequired(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) { return 200, `{"similartracks":{"track":[]}}` })

	out, err := f.call("lastfm_find_similar", map[string]any{"tracks": []string{"Muse - Hysteria"}})
	if err != nil {
		t.Fatal(err)
	}
	if out != "Input: Muse - Hysteria\n  No similar tracks found." {
		t.Errorf("empty-similar output = %q", out)
	}
	if _, err := f.call("lastfm_find_similar", map[string]any{}); err == nil || !strings.Contains(err.Error(), "tracks is required") {
		t.Errorf("empty tracks err = %v, want the required error", err)
	}
}

func TestArtistTracksGolden(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		return 200, `{"toptracks":{"track":[
			{"name":"Creep","playcount":"123456","listeners":"7890"},
			{"name":"Karma Police","playcount":"987","listeners":"50"}
		]}}`
	})

	out, err := f.call("lastfm_list_artist_tracks", map[string]any{"artist": "Radiohead"})
	if err != nil {
		t.Fatal(err)
	}
	want := "Top tracks — Radiohead:\n\n" +
		"   1. Creep\n      plays: 123456  listeners: 7890\n" +
		"   2. Karma Police\n      plays: 987  listeners: 50"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}

	req := f.query()
	for param, want := range map[string]string{
		"method": "artist.getTopTracks", "artist": "Radiohead",
		"limit": "20", "autocorrect": "1", "api_key": "testkey", "format": "json",
	} {
		if got := req.Get(param); got != want {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
}

func TestArtistAlbumsGolden(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		return 200, `{"topalbums":{"album":[
			{"name":"OK Computer","playcount":123},
			{"name":"In Rainbows","playcount":0}
		]}}`
	})

	out, err := f.call("lastfm_list_artist_albums", map[string]any{"artist": "Radiohead", "count": 2})
	if err != nil {
		t.Fatal(err)
	}
	want := "Top albums — Radiohead:\n\n" +
		"   1. OK Computer  (123 plays)\n" +
		"   2. In Rainbows"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
	if got := f.query().Get("method"); got != "artist.getTopAlbums" {
		t.Errorf("method = %q", got)
	}
	if got := f.query().Get("limit"); got != "2" {
		t.Errorf("limit = %q, want the requested count", got)
	}
}

func TestAlbumTracksGolden(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		return 200, `{"album":{"artist":"Radiohead","name":"OK Computer","tracks":{"track":[
			{"name":"Airbag","duration":"264","@attr":{"rank":"1"}},
			{"name":"Paranoid Android","duration":"","@attr":{"rank":"2"}},
			{"name":"Climbing Up the Walls","duration":"156","@attr":{"rank":"12"}}
		]}}}`
	})

	out, err := f.call("lastfm_list_album_tracks", map[string]any{"artist": "Radiohead", "album": "OK Computer"})
	if err != nil {
		t.Fatal(err)
	}
	want := "Radiohead — OK Computer\n\n" +
		fmt.Sprintf("  %3s. %-40s %s", "1", "Airbag", "4:24") + "\n" +
		fmt.Sprintf("  %3s. %-40s %s", "2", "Paranoid Android", "") + "\n" +
		fmt.Sprintf("  %3s. %-40s %s", "12", "Climbing Up the Walls", "2:36")
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}

	req := f.query()
	if req.Get("method") != "album.getInfo" || req.Get("album") != "OK Computer" || req.Get("autocorrect") != "1" {
		t.Errorf("album request params = %v", req)
	}
}

func TestAPIErrorsAndValidation(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		return 200, `{"error":6,"message":"The artist you supplied could not be found"}`
	})

	_, err := f.call("lastfm_list_artist_tracks", map[string]any{"artist": "Missing"})
	if err == nil || !strings.Contains(err.Error(), "The artist you supplied could not be found") {
		t.Errorf("API error err = %v, want Last.fm's own message", err)
	}

	// A JSON error without a message still names the code.
	f.mu.Lock()
	f.reply = func(q url.Values) (int, string) { return 200, `{"error":29}` }
	f.mu.Unlock()
	if _, err := f.call("lastfm_list_artist_albums", map[string]any{"artist": "Missing"}); err == nil || !strings.Contains(err.Error(), "Last.fm error 29") {
		t.Errorf("messageless error err = %v, want the code fallback", err)
	}

	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"lastfm_list_artist_tracks", map[string]any{"artist": " "}, "artist is required"},
		{"lastfm_list_artist_albums", map[string]any{}, "artist is required"},
		{"lastfm_list_album_tracks", map[string]any{"artist": "x"}, "artist and album are required"},
	} {
		if _, err := f.call(c.tool, c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s err = %v, want %q", c.tool, err, c.want)
		}
	}
}

func TestNotConfigured(t *testing.T) {
	f := newFixture(t, nil) // fixture does not configure the API key

	for name, args := range map[string]map[string]any{
		"lastfm_find_similar":       {"tracks": []string{"x - y"}},
		"lastfm_list_artist_tracks": {"artist": "x"},
		"lastfm_list_artist_albums": {"artist": "x"},
		"lastfm_list_album_tracks":  {"artist": "x", "album": "y"},
	} {
		if _, err := f.call(name, args); err == nil || !strings.Contains(err.Error(), "Last.fm is not configured") {
			t.Errorf("%s err = %v, want the not-configured error", name, err)
		}
	}
}

func TestConcurrentToolCalls(t *testing.T) {
	f := newFixture(t, func(q url.Values) (int, string) {
		switch q.Get("method") {
		case "track.getSimilar":
			return 200, `{"similartracks":{"track":[{"name":"Song 2","match":0.45,"artist":{"name":"Blur"}}]}}`
		case "artist.getTopTracks":
			return 200, `{"toptracks":{"track":[{"name":"Creep","playcount":"1","listeners":"2"}]}}`
		case "artist.getTopAlbums":
			return 200, `{"topalbums":{"album":[{"name":"OK Computer","playcount":1}]}}`
		default:
			return 200, `{"album":{"artist":"a","name":"b","tracks":{"track":[]}}}`
		}
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				if _, err := f.call("lastfm_find_similar", map[string]any{"tracks": []string{"a - b"}}); err != nil {
					t.Error(err)
				}
			case 1:
				if _, err := f.call("lastfm_list_artist_tracks", map[string]any{"artist": "a"}); err != nil {
					t.Error(err)
				}
			case 2:
				if _, err := f.call("lastfm_list_artist_albums", map[string]any{"artist": "a"}); err != nil {
					t.Error(err)
				}
			case 3:
				if _, err := f.call("lastfm_list_album_tracks", map[string]any{"artist": "a", "album": "b"}); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()
}
