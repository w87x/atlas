package builtin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atlas/internal/settings"
)

// The native path is tested with direct media URLs (an httptest server): the ydl generic
// extractor claims them, so the whole download runs in-process with no stub and no subprocess.
// The yt-dlp stub from mediainfo_test.go proves the two directions that matter: when the
// native engine handles a download, yt-dlp is never invoked; when the options exceed what the
// native engine covers this round (subtitles), the call falls through to yt-dlp unchanged.

func mediaServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	payload := strings.Repeat("clip!", 200) // 1000 bytes
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	return srv, payload
}

func TestRunYdlDownloadsNativeDirectMedia(t *testing.T) {
	_, deps, dl, _ := setup(t)
	// the httptest server lives on 127.0.0.1, which netguard treats as private
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	srv, payload := mediaServer(t)

	// if the native path misses, this stub records argv — the test fails on its existence
	argv := stubYtdlp(t, "{}")
	x, err := dl.StartOpts(context.Background(), srv.URL+"/clip.mp4", "", "Scout", true, false, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	got := waitDownload(t, dl, x.ID)

	// the native engine names the file after the URL basename, in the downloads dir
	want := filepath.Join(deps.DataDir, "downloads", "clip.mp4")
	if b, err := os.ReadFile(want); err != nil || string(b) != payload {
		t.Fatalf("native download wrong (err=%v, %d bytes, row dest=%q)", err, len(b), got.Dest)
	}
	if _, err := os.Stat(argv); !os.IsNotExist(err) {
		t.Fatal("yt-dlp must not run when the native engine handles the download")
	}
}

func TestRunYdlRenamesIntoExplicitFile(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	srv, payload := mediaServer(t)

	dest := filepath.Join(deps.DataDir, "target.mp4")
	x, err := dl.StartOpts(context.Background(), srv.URL+"/clip.mp4", dest, "Scout", true, false, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	got := waitDownload(t, dl, x.ID)
	if b, err := os.ReadFile(dest); err != nil || string(b) != payload {
		t.Fatalf("explicit dest wrong (err=%v, %d bytes)", err, len(b))
	}
	if got.Dest != dest {
		t.Fatalf("row must carry the requested dest, got %q", got.Dest)
	}
}

func TestRunYdlFallsBackToYtDlpForSubtitles(t *testing.T) {
	_, deps, dl, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	srv, _ := mediaServer(t)

	// subtitles ride the yt-dlp path this round: ydl lists caption languages but does not
	// fetch tracks, and a download that promised subs and delivered none would be a lie
	argv := stubYtdlp(t, "{}")
	x, err := dl.StartOpts(context.Background(), srv.URL+"/clip.mp4", "", "Scout", true, false, "", true, "")
	if err != nil {
		t.Fatal(err)
	}
	waitDownload(t, dl, x.ID)
	if _, err := os.Stat(argv); err != nil {
		t.Fatal("a subtitles request must fall through to yt-dlp")
	}
}

func TestProbeYdlAnswersDirectMediaAndRefusesPages(t *testing.T) {
	_, deps, _, _ := setup(t)
	_ = deps.Settings.Set(context.Background(), settings.KeyWeb, settings.Web{AllowPrivate: true})
	srv, _ := mediaServer(t)
	ctx := context.Background()

	info, ok := probeYdl(ctx, srv.URL+"/clip.mp4")
	if !ok {
		t.Fatal("a direct media URL must be probeable natively")
	}
	if len(info.Formats) == 0 || info.Formats[0].Ext != "mp4" || info.Formats[0].Filesize != 1000 {
		t.Fatalf("native probe mapped the format wrong: %+v", info.Formats)
	}
	// the mapped shape must render through the same condenser as a yt-dlp dump: the audio/video
	// translation and the formats header are the parts the mapping owns
	out := condenseMediaInfo(*info)
	if !strings.Contains(out, "formats (a height below is a valid quality= for download_start):") || !strings.Contains(out, "mp4") {
		t.Fatalf("condensed native probe wrong:\n%s", out)
	}

	if _, ok := probeYdl(ctx, "https://example.com/watch?v=abc123"); ok {
		t.Fatal("a page the native engine does not know must not be claimed")
	}
}
