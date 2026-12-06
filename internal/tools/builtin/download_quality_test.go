package builtin

import (
	"context"
	"path/filepath"
	"reflect"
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

func startMedia(t *testing.T, dl *Downloader, quality string, subs bool) {
	t.Helper()
	x, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, false, quality, subs)
	if err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, x.ID)
}

func TestDownloadQualityMapsOntoYtDlpArgv(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})

	argv := stubYtdlp(t, "{}")
	startMedia(t, dl, "audio", false)
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "-x") || !strings.Contains(got, "--audio-format\nm4a") {
		t.Errorf("quality=audio must extract audio as m4a, argv:\n%s", got)
	}

	argv = stubYtdlp(t, "{}")
	startMedia(t, dl, "1080", false)
	if got := strings.Join(argvOf(t, argv), "\n"); !strings.Contains(got, "-f\nbv*[height<=1080]+ba/b") || !strings.Contains(got, "--merge-output-format\nmp4") {
		t.Errorf("quality=1080 must cap the height and merge to mp4, argv:\n%s", got)
	}
}

func TestDownloadSubtitlesAddSubFlags(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	argv := stubYtdlp(t, "{}")
	startMedia(t, dl, "720", true)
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
		startMedia(t, dl, q, false)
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
	if _, err := dl.StartOpts(context.Background(), "https://example.com/v/abc", "", "Scout", true, false, "4k", false); err == nil ||
		!strings.Contains(err.Error(), "2160") || !strings.Contains(err.Error(), "audio") {
		t.Fatalf("err = %v, want a message listing the valid values", err)
	}
	// the same rejection through the tool call itself
	if _, err := run(t, reg, "download_start", map[string]any{"url": "https://example.com/v/abc", "media": true, "quality": "hd"}); err == nil ||
		!strings.Contains(err.Error(), "1080") {
		t.Fatalf("tool err = %v, want a message listing the valid values", err)
	}
}

// The tool path end to end: media_info-shaped knowledge (pick 480) becomes a capped yt-dlp call.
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
