package macos

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"assistant/internal/tools"
)

func TestMusicToolRegistration(t *testing.T) {
	reg := tools.NewRegistry(nil)
	registerMusic(reg)
	want := map[string]struct {
		risk     tools.Risk
		category string
	}{
		"music_status":    {tools.RiskRead, "music"},
		"music_search":    {tools.RiskRead, "music"},
		"music_playpause": {tools.RiskWrite, "music"},
		"music_next":      {tools.RiskWrite, "music"},
		"music_prev":      {tools.RiskWrite, "music"},
		"music_play":      {tools.RiskWrite, "music"},
		"music_volume":    {tools.RiskWrite, "music"},
		"music_love":      {tools.RiskWrite, "music"},
	}
	for name, w := range want {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if tool.Risk != w.risk {
			t.Errorf("%s: risk = %v, want %v", name, tool.Risk, w.risk)
		}
		if tool.Category != w.category {
			t.Errorf("%s: category = %q, want %q", name, tool.Category, w.category)
		}
		if tool.Params == nil || tool.Run == nil {
			t.Errorf("%s: params and Run must be set", name)
		}
	}
}

func TestMusicStateFormatting(t *testing.T) {
	s := parseMusicState("playing\x1fSong\x1fArtist\x1fAlbum\x1f61.5\x1f185\x1f65\x1ftrue")
	if s.State != "playing" || s.Name != "Song" || s.Artist != "Artist" || s.Album != "Album" || s.Pos != 61.5 || s.Dur != 185 || s.Volume != 65 || !s.Loved {
		t.Fatalf("%+v", s)
	}
	got := describeMusicState(s)
	if got != "Playing: Song — Artist (Album) [1:01/3:05] (loved) Volume 65." {
		t.Fatalf("%q", got)
	}
	if got := describeMusicState(parseMusicState("paused\x1fSong\x1f\x1f\x1f10\x1f200\x1f0\x1ffalse")); got != "Paused: Song [0:10/3:20] Volume 0." {
		t.Fatalf("paused: %q", got)
	}
	if got := describeMusicState(parseMusicState("stopped\x1f\x1f\x1f\x1f\x1f\x1f100\x1ffalse")); got != "Nothing playing (stopped). Volume 100." {
		t.Fatalf("stopped: %q", got)
	}
	if got := fmtMusicTime(-3); got != "0:00" {
		t.Fatalf("negative time: %q", got)
	}
	if got := describeMiniState("stopped\x1f\x1f"); got != "Nothing playing (stopped)." {
		t.Fatalf("mini stopped: %q", got)
	}
	if got := describeMiniState("playing\x1fTrack\x1fBand"); got != "Playing: Track — Band" {
		t.Fatalf("mini playing: %q", got)
	}
}

func TestMusicErrorTranslation(t *testing.T) {
	err := musicErr(fmt.Errorf("execution error: Not authorized to send Apple events. (-1743)"))
	if err == nil || !strings.Contains(err.Error(), "automation permission") {
		t.Fatalf("%v", err)
	}
	err = musicErr(fmt.Errorf(`execution error: Music got an error: Application "Music" could not be launched. (-2700)`))
	if err == nil || !strings.Contains(err.Error(), "could not be launched") {
		t.Fatalf("%v", err)
	}
	if musicErr(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	plain := fmt.Errorf("anything else")
	if musicErr(plain) != plain {
		t.Fatal("unknown errors must pass through unchanged")
	}
}

// ── read-only probing of a real Music.app ────────────────────────────────────

func musicStateNow(t *testing.T, ctx context.Context) (musicState, error) {
	t.Helper()
	out, err := osascript(ctx, musicStatusScript)
	if err != nil {
		return musicState{}, err
	}
	return parseMusicState(out), nil
}

func TestMusicReadOnlyOnThisMac(t *testing.T) {
	if runtime.GOOS != "darwin" || testing.Short() {
		t.Skip("macOS only, not in -short mode")
	}
	if !macAppExists("Music") {
		t.Skip("Music.app is not installed")
	}
	reg := tools.NewRegistry(nil)
	registerMusic(reg)

	out, err := runTool(t, reg, "music_status", map[string]any{}, nil)
	if err != nil {
		if isAppleEventDenied(err) {
			t.Skipf("automation permission for Music was not granted: %v", err)
		}
		t.Fatal(err)
	}
	if !strings.Contains(out, "Volume") {
		t.Fatalf("status must mention the volume:\n%s", out)
	}

	out, err = runTool(t, reg, "music_search", map[string]any{"query": "a", "limit": 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "- ") && !strings.HasPrefix(out, "No tracks") {
		t.Fatalf("search must list tracks or say there are none:\n%s", out)
	}

	out, err = runTool(t, reg, "music_volume", map[string]any{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v, perr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(out, "Volume: ")))
	if perr != nil || v < 0 || v > 100 {
		t.Fatalf("volume read: %q (%v)", out, perr)
	}

	if _, err = runTool(t, reg, "music_search", map[string]any{"query": ""}, nil); err == nil {
		t.Fatal("an empty query must be refused")
	}
}

// Transport changes playback, so it runs only on request (like the shortcut-sign test). Everything
// it does comes in restoring pairs: playpause twice, next then prev, love twice, volume restored.
func TestMusicTransportOnThisMac(t *testing.T) {
	if os.Getenv("ASSISTANT_TEST_TRANSPORT") == "" || runtime.GOOS != "darwin" {
		t.Skip("set ASSISTANT_TEST_TRANSPORT=1 on a Mac with Music to run")
	}
	if !macAppExists("Music") {
		t.Skip("Music.app is not installed")
	}
	reg := tools.NewRegistry(nil)
	registerMusic(reg)
	ctx := context.Background()
	initial, err := musicStateNow(t, ctx)
	if err != nil {
		if isAppleEventDenied(err) {
			t.Skipf("automation permission for Music was not granted: %v", err)
		}
		t.Fatal(err)
	}
	if initial.State != "playing" {
		defer func() { // never leave a track running that was not running before
			s, err := musicStateNow(t, ctx)
			if err != nil {
				return
			}
			switch {
			case s.State == "playing" && initial.State != "playing":
				_, _ = osascript(ctx, "tell application \"Music\" to pause")
			case s.State == "paused" && initial.State == "playing":
				_, _ = osascript(ctx, "tell application \"Music\" to play")
			case initial.State == "stopped" && s.State != "stopped":
				_, _ = osascript(ctx, "tell application \"Music\" to stop")
			}
		}()
	}

	out1, err := runTool(t, reg, "music_playpause", map[string]any{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s1, _ := musicStateNow(t, ctx)
	out2, err := runTool(t, reg, "music_playpause", map[string]any{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := musicStateNow(t, ctx)
	if out1 == out2 && s1.State == s2.State && initial.State != "stopped" {
		t.Fatalf("two playpauses should toggle back: %q / %q", out1, out2)
	}
	if s2.State == "stopped" && initial.State != "stopped" {
		t.Fatalf("playpause pair must not end stopped: initial=%s now=%s", initial.State, s2.State)
	}

	// queue jumps only when something is loaded: next track with an empty player is a no-op at best
	if s2.State != "stopped" {
		if _, err := runTool(t, reg, "music_next", map[string]any{}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := runTool(t, reg, "music_prev", map[string]any{}, nil); err != nil {
			t.Fatal(err)
		}
	}

	// play with no argument must resume, not error
	if _, err := runTool(t, reg, "music_play", map[string]any{}, nil); err != nil {
		t.Fatal(err)
	}

	// love toggles twice: the loved flag ends exactly where it started
	if s, err := musicStateNow(t, ctx); err == nil && s.State != "stopped" {
		lovedBefore := s.Loved
		a, err := runTool(t, reg, "music_love", map[string]any{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(a, "Loved") && !strings.HasPrefix(a, "Unloved") {
			t.Fatalf("love must report the new state: %q", a)
		}
		b, err := runTool(t, reg, "music_love", map[string]any{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(a, "Loved") != strings.HasPrefix(b, "Unloved") {
			t.Fatalf("the two love reports must disagree: %q / %q", a, b)
		}
		after, err := musicStateNow(t, ctx)
		if err != nil || after.Loved != lovedBefore {
			t.Fatalf("loved flag must be restored: before=%v after=%+v (%v)", lovedBefore, after, err)
		}
	}

	v0 := initial.Volume
	_, err = runTool(t, reg, "music_volume", map[string]any{"volume": 42}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runTool(t, reg, "music_volume", map[string]any{"volume": v0}, nil); err != nil || !strings.Contains(out, strconv.Itoa(v0)) {
		t.Fatalf("volume restore: %q %v", out, err)
	}
}
