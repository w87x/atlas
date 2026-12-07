package builtin

// ydl.go: the native download path. github.com/w87x/ydl is a Go reimplementation of the
// youtube-dl core — extraction, HLS/DASH engines, format selection, MP4 remux — so for the
// sites it understands atlas needs no yt-dlp process at all: the download runs in-process,
// progress arrives as a callback instead of parsed stdout, and no Python has to be installed.
// yt-dlp stays as the fallback for everything else (VK, Twitch, Bilibili and the long tail),
// and — this round — for the features ydl does not have natively yet: subtitle track fetching
// and playlist entry narrowing. The seam is deliberately one boolean: runYdl answers whether
// it handled the download, and on any refusal or failure the caller runs yt-dlp instead, so a
// site both engines cover (youtube, where ydl cannot decipher ciphered URLs yet) still
// downloads through the wider net.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"

	"github.com/w87x/ydl"
)

// ydlWorkers is the segment download concurrency for the native engine. Four is the same
// default the ydl CLI ships; more would hammer a CDN for no visible gain on single files.
const ydlWorkers = 4

// runYdl downloads x through the native engine when it supports the URL and the options.
// It reports whether the download was handled (finished, cancelled or hard-failed on its
// own terms); false means "not mine, or retry me another way" and the caller falls back to
// yt-dlp. A user cancellation is handled — it must not be retried by anything. A mid-run
// engine failure falls back to yt-dlp: the native engine leaves at most a .part file, and a
// clean restart through the wider engine beats a failed download.
func (dl *Downloader) runYdl(ctx context.Context, x Download, dir string) bool {
	// Features ydl does not carry natively stay on the yt-dlp path, so the two knobs never
	// silently disagree with what the download actually produces.
	if x.subs || x.playlist || x.playlistItems != "" {
		return false
	}
	var quality int
	audio := false
	switch x.quality {
	case "", "best": // the default already picks the best combined stream
	case "audio":
		audio = true
	default:
		n, err := strconv.Atoi(x.quality)
		if err != nil {
			return false // a selector expression yt-dlp syntax, not a height — let yt-dlp parse it
		}
		quality = n
	}

	// Destination semantics mirror the yt-dlp branch: empty → the downloads folder; a
	// directory or extension-less name → a folder (created); otherwise the exact output file.
	// The native engine names files itself, so an explicit file is downloaded first and
	// renamed into place.
	out := dir
	explicitFile := ""
	if x.Dest != "" {
		if st, err := os.Stat(x.Dest); (err == nil && st.IsDir()) || filepath.Ext(x.Dest) == "" {
			_ = os.MkdirAll(x.Dest, 0o755)
			out = x.Dest
		} else {
			explicitFile = x.Dest
			out = filepath.Dir(x.Dest)
		}
	}
	dl.set(x.ID, "running", 0, 0, "", "")
	res, err := ydl.Download(ctx, x.URL, ydl.Options{
		Quality:    quality,
		AudioOnly:  audio,
		Out:        out + string(os.PathSeparator),
		Concurrent: ydlWorkers,
	}, func(done, total int64) {
		dl.set(x.ID, "running", done, total, "", "")
	})
	if err != nil {
		if ctx.Err() != nil {
			dl.finish(x, "cancelled", 0, 0, ctx.Err(), x.Dest)
			return true
		}
		return false // unsupported site, refused stream, or engine failure — yt-dlp gets the last word
	}

	dest := x.Dest
	if len(res.Files) > 0 {
		if explicitFile != "" {
			if rerr := os.Rename(res.Files[0], explicitFile); rerr == nil {
				res.Files[0] = explicitFile
			}
		}
		dest = res.Files[0]
	}
	var bytes int64
	if dest != "" {
		if st, serr := os.Stat(dest); serr == nil {
			bytes = st.Size()
		}
	}
	dl.finish(x, "done", bytes, bytes, nil, dest)
	return true
}

// probeYdl answers the media probe from the native engine when it knows the site, mapping its
// model onto the yt-dlp dump shape so the condensed output is byte-identical whichever engine
// answered — the agent should never have to care which path a probe took.
func probeYdl(ctx context.Context, rawURL string) (*ytInfo, bool) {
	v, err := ydl.Probe(ctx, rawURL)
	if err != nil || v == nil || v.IsLive {
		return nil, false // unknown site, refusal, or live content — the yt-dlp probe decides
	}
	info := &ytInfo{
		Type:       "video",
		Title:      v.Title,
		Uploader:   v.Uploader,
		Duration:   float64(v.DurationSec),
		WebpageURL: v.WebpageURL,
	}
	for _, f := range v.Formats {
		// ydl marks an absent codec with an empty string; yt-dlp says "none", and the
		// renderer speaks yt-dlp — translating keeps the audio/video labels correct.
		vc, ac := f.VCodec, f.ACodec
		if vc == "" {
			vc = "none"
		}
		if ac == "" {
			ac = "none"
		}
		info.Formats = append(info.Formats, ytFormat{
			FormatID: f.FormatID,
			Ext:      f.Ext,
			Height:   f.Height,
			FPS:      float64(f.FPS),
			Filesize: f.Filesize,
			VCodec:   vc,
			ACodec:   ac,
			Note:     f.Note,
		})
	}
	for _, lang := range v.Subtitles {
		if info.Subtitles == nil {
			info.Subtitles = map[string]json.RawMessage{}
		}
		info.Subtitles[lang] = json.RawMessage("null") // only the code is shown; the body is never parsed
	}
	return info, true
}
