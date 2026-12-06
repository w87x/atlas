package builtin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"atlas/internal/textutil"
)

// Video and audio pages are not files: yt-dlp finds the real streams, merges them and names the result. The
// download manager runs it like it runs aria2c — same download record, same progress, same notification — so
// an agent never needs to babysit a code_shell yt-dlp with process_status.

var mediaHosts = []string{
	"youtube.com", "youtu.be", "rutube.ru", "vk.com", "vkvideo.ru", "vimeo.com", "dailymotion.com", "twitch.tv",
	"bilibili.com", "ok.ru", "tiktok.com", "instagram.com", "soundcloud.com", "facebook.com", "kinopoisk.ru", "ivi.ru",
}

func isMediaSite(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	for _, m := range mediaHosts {
		if h == m || strings.HasSuffix(h, "."+m) {
			return true
		}
	}
	return false
}

var (
	ytPctRe  = regexp.MustCompile(`\[download\]\s+(\d+(?:\.\d+)?)%`)
	ytItemRe = regexp.MustCompile(`\[download\] Downloading (?:item|video) (\d+) of (\d+)`)
	ytDestRe = regexp.MustCompile(`\[download\] Destination: (.+)$`)
	ytMergeR = regexp.MustCompile(`\[Merger\] Merging formats into "(.+)"`)
)

// ytProgress folds one yt-dlp output line into the overall percentage, tracking which playlist item it is on.
type ytProgress struct {
	item, items int
	pct         float64
	Dest        string
}

// feed consumes a line; it returns the overall percentage (0-100) and whether the line carried progress.
func (y *ytProgress) feed(line string) (float64, bool) {
	if m := ytItemRe.FindStringSubmatch(line); m != nil {
		y.item, _ = strconv.Atoi(m[1])
		y.items, _ = strconv.Atoi(m[2])
		y.pct = 0
		return y.overall(), true
	}
	if m := ytDestRe.FindStringSubmatch(line); m != nil {
		y.Dest = strings.TrimSpace(m[1])
	}
	if m := ytMergeR.FindStringSubmatch(line); m != nil {
		y.Dest = m[1]
	}
	if m := ytPctRe.FindStringSubmatch(line); m != nil {
		y.pct, _ = strconv.ParseFloat(m[1], 64)
		return y.overall(), true
	}
	return 0, false
}

func (y *ytProgress) overall() float64 {
	if y.items > 1 && y.item >= 1 {
		return (float64(y.item-1)*100 + y.pct) / float64(y.items)
	}
	return y.pct
}

// ytDlpBin resolves the yt-dlp executable. YTDLP_BIN is a deliberate seam for tests, checked
// before the PATH lookup: the sandbox (and CI) has no yt-dlp installed, and faking one by
// rewriting PATH would hide the real binary from everything else in the process. An explicit
// env override instead names exactly the binary the code under test runs — a stub script that
// records its argv and replays canned output — which is the honest way to assert on what the
// real yt-dlp would be told to do.
func ytDlpBin() (string, error) {
	if p := os.Getenv("YTDLP_BIN"); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("yt-dlp"); err == nil {
		return p, nil
	}
	return "", errors.New("yt-dlp not found on PATH")
}

func (dl *Downloader) runYtdlp(ctx context.Context, x Download, dir string) {
	bin, err := ytDlpBin()
	if err != nil {
		dl.finish(x, "failed", 0, 0, errors.New("video downloads need yt-dlp (brew install yt-dlp or pip install yt-dlp)"), x.Dest)
		return
	}
	// x.Dest: empty → the downloads folder; an existing dir or a name without extension → a folder;
	// otherwise the exact output file.
	out := filepath.Join(dir, "%(title).150B [%(id)s].%(ext)s")
	if x.Dest != "" {
		if st, err := os.Stat(x.Dest); (err == nil && st.IsDir()) || filepath.Ext(x.Dest) == "" {
			_ = os.MkdirAll(x.Dest, 0o755)
			out = filepath.Join(x.Dest, "%(title).150B [%(id)s].%(ext)s")
		} else {
			out = x.Dest
		}
	}
	args := []string{"--newline", "--no-colors", "--no-warnings", "-o", out}
	if x.playlist {
		args = append(args, "--yes-playlist")
		// --playlist-items narrows the run to chosen entries ("2:" = from the second through the
		// last). It rides the playlist branch only: on a single video there is nothing to range
		// over, and StartOpts already refuses playlist_items without playlist=true, so the two
		// knobs can never disagree here.
		if x.playlistItems != "" {
			args = append(args, "--playlist-items", x.playlistItems)
		}
	} else {
		args = append(args, "--no-playlist")
	}
	// Quality: "" and best stay on the plain yt-dlp default so the historical argv is untouched —
	// the default already picks the best combined stream. audio extracts the sound alone as m4a
	// (plays everywhere, keeps tags). A height cap takes the best video at or under it merged with
	// the best audio, falling back to a single pre-merged stream (/b), into an mp4 container —
	// mp4 needs no exotic muxer to be installed and is what every player expects.
	switch x.quality {
	case "", "best":
	case "audio":
		args = append(args, "-x", "--audio-format", "m4a")
	default:
		args = append(args, "-f", "bv*[height<="+x.quality+"]+ba/b", "--merge-output-format", "mp4")
	}
	if x.subs {
		// en.* covers real, forced and variant English tracks; auto subs catch the rest. Kept
		// deterministic on purpose: no language guessing, no interactive prompts.
		args = append(args, "--write-subs", "--write-auto-subs", "--sub-langs", "en.*")
	}
	args = append(args, x.URL)
	dl.set(x.ID, "running", 0, 100, "", "")
	cmd := exec.CommandContext(ctx, bin, args...)
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		dl.finish(x, "failed", 0, 0, err, x.Dest)
		return
	}
	var yp ytProgress
	var last int64
	tail := ""
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) != "" {
			tail = line
		}
		if p, ok := yp.feed(line); ok && int64(p) != last {
			last = int64(p)
			dl.set(x.ID, "running", last, 100, "", "")
		}
	}
	werr := cmd.Wait()
	dest := textutil.FirstNonEmpty(textutil.FirstNonEmpty(yp.Dest, x.Dest), dir)
	switch {
	case ctx.Err() != nil:
		dl.finish(x, "cancelled", last, 100, ctx.Err(), dest)
	case werr != nil:
		dl.finish(x, "failed", last, 100, fmt.Errorf("yt-dlp: %v (%s)", werr, tail), dest)
	default:
		dl.finish(x, "done", 100, 100, nil, dest)
	}
}
