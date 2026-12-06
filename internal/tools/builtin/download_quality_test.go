package builtin

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"atlas/internal/settings"
)

// The stub (see mediainfo_test.go) records exactly what atlas told yt-dlp to do, so these tests
// assert on the real flags: quality and subtitles must land as yt-dlp arguments, the default must
// land as the same argv as before the knobs existed, and an unknown quality must never start a
// download at all.

// defaultArgv is the argv the plain media download always produced: any new knob left unset must
// reproduce it line for line, or the default behavior silently changed.
func defaultArgv(deps Deps) []string {
	return []string{
		"--newline", "--no-colors", "--no-warnings", "-o",
		filepath.Join(deps.DataDir, "downloads", "%(title).150B [%(id)s].%(ext)s"),
		"--no-playlist", "https://example.com/v/abc",
	}
}

func startMedia(t *testing.T, dl *Downloader, quality string, subs bool, playlistItems string) {
	t.Helper()
	x, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, false, quality, subs, playlistItems)
	if err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, x.ID)
}

func TestDownloadQualityMapsOntoYtDlpArgv(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})

	argv := stubYtdlp(t, "{}")
	startMedia(t, dl, "audio", false, "")
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "-x") || !strings.Contains(got, "--audio-format\nm4a") {
		t.Errorf("quality=audio must extract audio as m4a, argv:\n%s", got)
	}

	argv = stubYtdlp(t, "{}")
	startMedia(t, dl, "1080", false, "")
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "-f\nbv*[height<=1080]+ba/b") || !strings.Contains(got, "--merge-output-format\nmp4") {
		t.Errorf("quality=1080 must cap the height and merge to mp4, argv:\n%s", got)
	}
}

func TestDownloadSubtitlesAddSubFlags(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	startMedia(t, dl, "720", true, "")
	got := strings.Join(argvOf(t, argv), "\n")
	for _, want := range []string{"--write-subs", "--write-auto-subs", "--sub-langs\nen.*"} {
		if !strings.Contains(got, want) {
			t.Errorf("subtitles=true must add %q to the argv:\n%s", want, got)
		}
	}
}

// No quality, no subtitles (and explicit best, which means the same thing): byte-identical argv.
func TestDownloadDefaultArgvUnchanged(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	want := defaultArgv(deps)
	for _, q := range []string{"", "best"} {
		argv := stubYtdlp(t, "{}")
		startMedia(t, dl, q, false, "")
		if got := argvOf(t, argv); !reflect.DeepEqual(got, want) {
			t.Errorf("quality=%q changed the default argv:\ngot  %v\nwant %v", q, got, want)
		}
	}
}

// An unknown quality fails the call before anything is queued — yt-dlp would treat a bad selector
// as a format string and download something surprising, so atlas rejects it up front.
func TestDownloadInvalidQualityRejected(t *testing.T) {
	reg, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	stubYtdlp(t, "{}")
	if _, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, false, "4k", false, ""); err == nil ||
		!strings.Contains(err.Error(), "2160") || !strings.Contains(err.Error(), "audio") {
		t.Fatalf("err = %v, want a message listing the valid values", err)
	}
	// the same rejection through the tool call itself
	if _, err := run(t, reg, "download_start", map[string]any{"url": "https://example.com/v/abc", "media": true, "quality": "hd"}); err == nil ||
		!strings.Contains(err.Error(), "1080") {
		t.Fatalf("tool err = %v, want a message listing the valid values", err)
	}
}

// The tool path end to end: media_probe-shaped knowledge (pick 480) becomes a capped yt-dlp call.
func TestDownloadStartToolAcceptsQuality(t *testing.T) {
	reg, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	out, err := run(t, reg, "download_start", map[string]any{"url": "https://example.com/v/abc", "media": true, "quality": "480"})
	if err != nil || !strings.Contains(out, "started") {
		t.Fatalf("download_start: %q %v", out, err)
	}
	var id int64
	if err := deps.DB.QueryRow(context.Background(), `SELECT id FROM downloads ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, id)
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "-f\nbv*[height<=480]+ba/b") {
		t.Errorf("quality=480 must cap the height, argv:\n%s", got)
	}
}

// playlist_items lands as ["--playlist-items", value] immediately after --yes-playlist: adjacency
// in the joined argv proves both the flag and its position, so a future refactor cannot quietly
// move it somewhere yt-dlp reads differently.
func TestDownloadPlaylistItemsArgv(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	x, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, true, "", false, "3:7,10")
	if err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, x.ID)
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "--yes-playlist\n--playlist-items\n3:7,10") {
		t.Errorf("playlist_items must follow --yes-playlist as its own flag pair, argv:\n%s", got)
	}
}

// An empty playlist_items on a playlist run: --yes-playlist still appears, but no --playlist-items
// — the whole list, exactly as before the knob existed.
func TestDownloadPlaylistWithoutItemsArgvUnchanged(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	x, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, true, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, x.ID)
	got := argvOf(t, argv)
	if !slices.Contains(got, "--yes-playlist") || slices.Contains(got, "--playlist-items") {
		t.Errorf("empty playlist_items must leave the playlist argv untouched:\n%v", got)
	}
}

// Garbage playlist_items fails before anything is queued — no download row, no yt-dlp call — and
// the error shows the valid shapes so the agent can fix the call in one hop. The same rejection
// applies when the range arrives without playlist=true: silently dropping it would download the
// wrong thing (the whole list, or a single video) instead of the slice that was asked for.
func TestDownloadInvalidPlaylistItemsRejected(t *testing.T) {
	reg, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	for _, bad := range []string{"all", "1:2:3", "1;5", "1 5", "1,,2", "-3", ":5"} {
		if _, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, true, "", false, bad); err == nil ||
			!strings.Contains(err.Error(), "1:5") || !strings.Contains(err.Error(), "2:") {
			t.Fatalf("playlist_items %q: err = %v, want a message showing the valid shapes", bad, err)
		}
	}
	if _, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, false, "", false, "1:5"); err == nil ||
		!strings.Contains(err.Error(), "playlist=true") {
		t.Fatalf("err = %v, want a refusal teaching playlist=true", err)
	}
	// the same rejections through the tool call itself
	if _, err := run(t, reg, "download_start", map[string]any{"url": "https://example.com/v/abc", "media": true, "playlist": true, "playlist_items": "first three"}); err == nil ||
		!strings.Contains(err.Error(), "1:5") {
		t.Fatalf("tool err = %v, want a message showing the valid shapes", err)
	}
	var n int
	if err := deps.DB.QueryRow(context.Background(), `SELECT count(*) FROM downloads`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("rejected calls must not queue anything, found %d rows", n)
	}
	if _, e := os.Stat(argv); e == nil {
		t.Fatal("the download must not have run for a rejected playlist_items")
	}
}

// The tool path end to end: a playlist slice chosen with knowledge of the list becomes
// --playlist-items on the real argv.
func TestDownloadStartToolAcceptsPlaylistItems(t *testing.T) {
	reg, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	out, err := run(t, reg, "download_start", map[string]any{"url": "https://example.com/v/abc", "media": true, "playlist": true, "playlist_items": "2:"})
	if err != nil || !strings.Contains(out, "started") {
		t.Fatalf("download_start: %q %v", out, err)
	}
	var id int64
	if err := deps.DB.QueryRow(context.Background(), `SELECT id FROM downloads ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, id)
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "--yes-playlist\n--playlist-items\n2:") {
		t.Errorf("playlist_items=2: must pass an open range to yt-dlp, argv:\n%s", got)
	}
}
