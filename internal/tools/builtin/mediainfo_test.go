package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas/internal/settings"
)

// yt-dlp is not installed in this sandbox, and asserting on the flags atlas passes matters more
// than asserting on what a real site returns anyway. So the tests run a stub script through the
// YTDLP_BIN seam (see ytDlpBin in ytdlp.go): the stub records its argv to a log the test reads
// back, prints a canned -J dump when probed, and otherwise replays realistic --newline progress
// lines so the progress parser sees the same shape production sees.

// stubYtdlp installs the fake yt-dlp and points YTDLP_BIN at it. dump is the JSON the stub
// answers a -J probe with. It returns the path of the argv log.
func stubYtdlp(t *testing.T, dump string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "yt-dlp")
	argv := filepath.Join(dir, "argv.log")
	dumpPath := filepath.Join(dir, "info.json")
	if err := os.WriteFile(dumpPath, []byte(dump), 0o644); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\n" +
		"printf \"%s\\n\" \"$@\" >> " + argv + "\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"-J\" ]; then cat " + dumpPath + "; exit 0; fi\n" +
		"done\n" +
		"echo \"[download] Destination: /tmp/clip [abc].mp4\"\n" +
		"echo \"[download]  12.3% of  10.00MiB at    1.00MiB/s ETA 00:05\"\n" +
		"echo \"[Merger] Merging formats into \\\"/tmp/clip [abc].mp4\\\"\"\n" +
		"exit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YTDLP_BIN", script)
	return argv
}

// argvOf reads the stub argv log back as a list of flags, one per line.
func argvOf(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// waitDownload polls until the background download settles, failing the test on anything but done.
func waitDownload(t *testing.T, dl *Downloader, id int64) Download {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		x, err := dl.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if x.Status == "failed" {
			t.Fatalf("download #%d failed: %s", id, x.Error)
		}
		if x.Status == "done" {
			return x
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("download #%d did not finish in time", id)
	return Download{}
}

// One video with a realistic format set: an audio-only stream, two video heights, one
// filesize_approx (marked ~), a duplicate row yt-dlp is known to repeat, and a storyboard the
// condensed output must drop. The subtitle maps carry three real tracks and twelve auto-generated
// languages — enough to prove both counts, the sorting, and the 10-code cap in one fixture.
const mediaProbeDump = `{
  "_type": "video",
  "id": "abc123",
  "title": "Atlas Test Lecture",
  "uploader": "Atlas Labs",
  "channel": "Atlas Labs Channel",
  "duration": 3720,
  "upload_date": "20260131",
  "view_count": 1234567,
  "like_count": 8910,
  "webpage_url": "https://example.com/watch?v=abc123",
  "subtitles": {
    "en": [{"ext": "vtt", "url": "https://example.com/sub/en.vtt"}],
    "es": [{"ext": "vtt", "url": "https://example.com/sub/es.vtt"}],
    "ru": [{"ext": "vtt", "url": "https://example.com/sub/ru.vtt"}]
  },
  "automatic_captions": {
    "en": [{"ext": "vtt", "url": "https://example.com/cap/en.vtt"}],
    "ru": [{"ext": "vtt", "url": "https://example.com/cap/ru.vtt"}],
    "fr": [{"ext": "vtt"}],
    "de": [{"ext": "vtt"}],
    "es": [{"ext": "vtt"}],
    "ja": [{"ext": "vtt"}],
    "zh-Hans": [{"ext": "vtt"}],
    "pt": [{"ext": "vtt"}],
    "it": [{"ext": "vtt"}],
    "ko": [{"ext": "vtt"}],
    "ar": [{"ext": "vtt"}],
    "hi": [{"ext": "vtt"}]
  },
  "formats": [
    {"format_id": "sb0", "ext": "mhtml", "vcodec": "none", "acodec": "none", "format_note": "storyboard", "resolution": "100x50"},
    {"format_id": "140", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2", "filesize": 3345000, "format_note": "audio only"},
    {"format_id": "137", "ext": "mp4", "vcodec": "avc1.640028", "acodec": "none", "resolution": "1920x1080", "fps": 30, "filesize": 432100000, "format_note": "1080p"},
    {"format_id": "136", "ext": "mp4", "vcodec": "avc1.4d401f", "acodec": "none", "resolution": "1280x720", "fps": 30, "filesize_approx": 123000000, "format_note": "720p"},
    {"format_id": "137", "ext": "mp4", "vcodec": "avc1.640028", "acodec": "none", "resolution": "1920x1080", "fps": 30, "filesize": 432100000, "format_note": "1080p"}
  ]
}`

func TestMediaInfoCondensesTheProbe(t *testing.T) {
	reg, deps, _, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	stubYtdlp(t, mediaProbeDump)
	out, err := run(t, reg, "media_probe", map[string]any{"url": "https://example.com/watch?v=abc123"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Atlas Test Lecture", // title
		"by Atlas Labs",      // uploader
		"1h02m",              // humanized duration
		"2026-01-31",         // upload date
		"1,234,567 views",    // view count
		"8,910 likes",        // like count
		"https://example.com/watch?v=abc123",
		"1920x1080", // a video format line
		"1280x720",
		"1080p", // format note
		"audio", // the audio-only stream labelled as such
		"~",     // filesize_approx is marked as an estimate
		"140",   // the audio format id
	} {
		if !strings.Contains(out, want) {
			t.Errorf("media_probe output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "storyboard") || strings.Contains(out, "sb0") {
		t.Errorf("storyboard format leaked into the condensed output:\n%s", out)
	}
	if strings.Contains(out, "{") {
		t.Errorf("raw JSON leaked into the condensed output:\n%s", out)
	}
	if n := strings.Count(out, "137"); n != 1 {
		t.Errorf("duplicate format rows not collapsed (137 appears %d times):\n%s", n, out)
	}
	// The subtitle block: both counts, sorted codes, and the 10-code cap on the auto list.
	for _, want := range []string{
		"real: 3 languages (en, es, ru)",
		"auto-generated: 12 languages (ar, de, en, es, fr, hi, it, ja, ko, pt) +2 more",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("media_probe output missing subtitle block %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "zh-Hans") {
		t.Errorf("an auto code past the 10-language cap leaked into the output:\n%s", out)
	}
}

// A page whose dump carries no subtitle maps at all (or empty ones): the block must say so in a
// single line, so the agent knows subtitles=true on download_start would get nothing before it
// spends the download finding out.
func TestMediaInfoReportsNoSubtitles(t *testing.T) {
	reg, deps, _, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	stubYtdlp(t, `{"_type": "video", "title": "Silent Clip", "formats": [
		{"format_id": "140", "ext": "m4a", "vcodec": "none", "acodec": "mp4a.40.2", "format_note": "audio only"}]}`)
	out, err := run(t, reg, "media_probe", map[string]any{"url": "https://example.com/watch?v=quiet"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "subtitles: none") {
		t.Errorf("a page without subtitles must say so in one line:\n%s", out)
	}
	if strings.Contains(out, "real:") || strings.Contains(out, "auto-generated:") {
		t.Errorf("subtitle language lists rendered for a page with no subtitles:\n%s", out)
	}
}

func TestMediaInfoDetectsPlaylists(t *testing.T) {
	reg, deps, _, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	var sb strings.Builder
	sb.WriteString(`{"_type": "playlist", "playlist_count": 12, "title": "Weekend Builds", "entries": [`)
	for i := 1; i <= 12; i++ {
		if i > 1 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"title": "Episode %d"}`, i)
	}
	sb.WriteString(`]}`)
	stubYtdlp(t, sb.String())
	out, err := run(t, reg, "media_probe", map[string]any{"url": "https://example.com/playlist?list=xyz"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"playlist", "12", "Weekend Builds", "Episode 1", "Episode 10", "download_start", "playlist=true"} {
		if !strings.Contains(out, want) {
			t.Errorf("playlist summary missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Episode 11") || strings.Contains(out, "Episode 12") {
		t.Errorf("only the first 10 entries should be listed:\n%s", out)
	}
}

// No yt-dlp anywhere (YTDLP_BIN empty, PATH a dir without it): the tool must say how to install it,
// not surface an exec error.
func TestMediaInfoWithoutYtDlpExplainsTheInstall(t *testing.T) {
	reg, deps, _, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	t.Setenv("YTDLP_BIN", "")
	t.Setenv("PATH", t.TempDir())
	_, err := run(t, reg, "media_probe", map[string]any{"url": "https://example.com/watch?v=x"})
	if err == nil || !strings.Contains(err.Error(), "brew install yt-dlp") || !strings.Contains(err.Error(), "pip install yt-dlp") {
		t.Fatalf("err = %v, want an install hint", err)
	}
}

// media_probe goes through the same netguard door as download_start: with private addresses off, a
// LAN URL must be refused before any yt-dlp probe runs.
func TestMediaInfoRefusesPrivateAddresses(t *testing.T) {
	reg, _, _, _ := setup(t)
	argv := stubYtdlp(t, mediaProbeDump)
	_, err := run(t, reg, "media_probe", map[string]any{"url": "http://192.168.1.10/video"})
	if err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("err = %v, want a netguard refusal", err)
	}
	if _, e := os.Stat(argv); e == nil {
		t.Fatal("the probe must not have run for a refused URL")
	}
}
