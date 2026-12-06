package macos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"atlas/internal/tools"
)

// Music is driven through AppleScript with positional argv only. Telling Music to do anything
// launches it (that is fine on the home Mac mini); a Mac without Music.app is caught by a bundle
// check before any script runs, because osascript's "app not found" errors are locale-specific.
// `st` is not a legal AppleScript variable (it abbreviates "street"), hence pstate.

// miniStatus is shared by the transport tools: it reports state, track and artist after the
// action has settled.
const appleMiniStatus = `on miniStatus()
	set SEP to character id 31
	tell application "Music"
		set pstate to player state as text
		if pstate is equal to "stopped" then
			return pstate & SEP & SEP & SEP
		end if
		set t to current track
		set nm to ""
		set ar to ""
		try
			set nm to name of t
		end try
		try
			set ar to artist of t
		end try
		return pstate & SEP & nm & SEP & ar
	end tell
end miniStatus`

const musicStatusScript = `on run argv
	set SEP to character id 31
	tell application "Music"
		set pstate to player state as text
		if pstate is equal to "stopped" then
			return pstate & SEP & SEP & SEP & SEP & SEP & (sound volume as text) & SEP & "false"
		end if
		set t to current track
		set nm to ""
		set ar to ""
		set al to ""
		set pos to player position as text
		set dur to "0"
		set lv to "false"
		try
			set nm to name of t
		end try
		try
			set ar to artist of t
		end try
		try
			set al to album of t
		end try
		try
			set dur to duration of t as text
		end try
		try
			set lv to (loved of t) as text
		end try
		return pstate & SEP & nm & SEP & ar & SEP & al & SEP & pos & SEP & dur & SEP & (sound volume as text) & SEP & lv
	end tell
end run`

// `notfound` travels back as a sentinel so the no-match case stays a Go-side friendly error.
const musicSearchScript = `on run argv
	set q to item 1 of argv
	set lim to (item 2 of argv) as integer
	set RS to character id 30
	set SEP to character id 31
	set out to {}
	set n to 0
	tell application "Music"
		repeat with t in (every track of library playlist 1 whose name contains q or artist contains q)
			if n >= lim then exit repeat
			set nm to ""
			set ar to ""
			set al to ""
			try
				set nm to name of t
			end try
			try
				set ar to artist of t
			end try
			try
				set al to album of t
			end try
			copy (nm & SEP & ar & SEP & al) to end of out
			set n to n + 1
		end repeat
	end tell
	set {tid, AppleScript's text item delimiters} to {AppleScript's text item delimiters, RS}
	set res to out as text
	set AppleScript's text item delimiters to tid
	return res
end run`

const musicPlaypauseScript = appleMiniStatus + `

on run argv
	tell application "Music"
		playpause
	end tell
	return miniStatus()
end run`

const musicNextScript = appleMiniStatus + `

on run argv
	tell application "Music"
		next track
	end tell
	return miniStatus()
end run`

const musicPrevScript = appleMiniStatus + `

on run argv
	tell application "Music"
		back track
	end tell
	return miniStatus()
end run`

const musicPlayScript = appleMiniStatus + `

on run argv
	tell application "Music"
		if (count of argv) is 0 then
			play
		else
			set q to item 1 of argv
			set res to (every track of library playlist 1 whose name contains q or artist contains q)
			if (count of res) is 0 then return "notfound"
			play (item 1 of res)
		end if
		delay 0.3
	end tell
	return miniStatus()
end run`

const musicVolumeScript = `on run argv
	tell application "Music"
		if (count of argv) is 0 then
			return sound volume as text
		end if
		set v to (item 1 of argv) as integer
		if v < 0 then set v to 0
		if v > 100 then set v to 100
		set sound volume to v
		return v as text
	end tell
end run`

const musicLoveScript = `on run argv
	set SEP to character id 31
	tell application "Music"
		if (player state as text) is equal to "stopped" then
			return "stopped"
		end if
		set t to current track
		set cur to false
		try
			set cur to loved of t
		end try
		set loved of t to (not cur)
		set nm to ""
		try
			set nm to name of t
		end try
		return ((not cur) as text) & SEP & nm
	end tell
end run`

type musicState struct {
	State               string
	Name, Artist, Album string
	Pos, Dur            float64
	Volume              int
	Loved               bool
}

func parseMusicState(out string) musicState {
	f := strings.SplitN(strings.TrimSpace(out), fldSep, 8)
	s := musicState{State: "stopped"}
	for len(f) < 8 {
		f = append(f, "")
	}
	s.State = strings.TrimSpace(f[0])
	s.Name = cleanTitle(f[1])
	s.Artist = cleanTitle(f[2])
	s.Album = cleanTitle(f[3])
	s.Pos, _ = strconv.ParseFloat(strings.TrimSpace(f[4]), 64)
	s.Dur, _ = strconv.ParseFloat(strings.TrimSpace(f[5]), 64)
	s.Volume, _ = strconv.Atoi(strings.TrimSpace(f[6]))
	s.Loved = strings.TrimSpace(f[7]) == "true"
	if s.State == "" {
		s.State = "stopped"
	}
	return s
}

func fmtMusicTime(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	return fmt.Sprintf("%d:%02d", int(sec)/60, int(sec)%60)
}

func describeMusicState(s musicState) string {
	if s.State == "stopped" {
		return fmt.Sprintf("Nothing playing (stopped). Volume %d.", s.Volume)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s: %s", strings.ToUpper(s.State[:1])+s.State[1:], s.Name)
	if s.Artist != "" {
		sb.WriteString(" — " + s.Artist)
	}
	if s.Album != "" {
		fmt.Fprintf(&sb, " (%s)", s.Album)
	}
	if s.Dur > 0 {
		fmt.Fprintf(&sb, " [%s/%s]", fmtMusicTime(s.Pos), fmtMusicTime(s.Dur))
	}
	if s.Loved {
		sb.WriteString(" (loved)")
	}
	fmt.Fprintf(&sb, " Volume %d.", s.Volume)
	return sb.String()
}

// describeMiniState renders the short answer the transport tools give.
func describeMiniState(out string) string {
	s := parseMusicState(out)
	if s.State == "stopped" {
		return "Nothing playing (stopped)."
	}
	if s.Name == "" && s.Artist == "" {
		return fmt.Sprintf("%s (no track info).", strings.ToUpper(s.State[:1])+s.State[1:])
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s: %s", strings.ToUpper(s.State[:1])+s.State[1:], s.Name)
	if s.Artist != "" {
		sb.WriteString(" — " + s.Artist)
	}
	return sb.String()
}

// musicErr matches AppleScript's language-independent error numbers first, so a Mac set to any
// UI language still gets a readable message.
func musicErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "(-1743)"):
		return errors.New("automation permission for Music was not granted (allow it in System Settings → Privacy & Security → Automation, or run once from the terminal and click Allow)")
	case strings.Contains(msg, "(-2700)"):
		return errors.New("Music.app could not be launched")
	}
	return err
}

// registerMusic installs the music_* tools. AppleScript launches Music.app on demand (fine for a
// home Mac mini); transport, volume and love are RiskWrite, status and search RiskRead. The names
// are group_verb like everywhere else, with two accepted exceptions: music_next and music_prev —
// transport commands every player uses, clearer as-is than any verb pair could be.
func registerMusic(reg *tools.Registry) {
	installed := func() error {
		if !macAppExists("Music") {
			return errors.New("Music.app is not installed on this Mac")
		}
		return nil
	}
	transport := func(script string) func(context.Context, *tools.Env, json.RawMessage) (string, error) {
		return func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			if err := installed(); err != nil {
				return "", err
			}
			out, err := osascript(ctx, script)
			if err != nil {
				return "", musicErr(err)
			}
			return describeMiniState(out), nil
		}
	}
	reg.Register(
		&tools.Tool{
			Name: "music_status", Category: "music", Risk: tools.RiskRead,
			Description: "What is playing in Music.app: state (playing/paused/stopped), track, artist, album, position/duration, volume, and whether the current track is loved.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				out, err := osascript(ctx, musicStatusScript)
				if err != nil {
					return "", musicErr(err)
				}
				return describeMusicState(parseMusicState(out)), nil
			},
		},
		&tools.Tool{
			Name: "music_search", Category: "music", Risk: tools.RiskRead,
			Description: "Search the user's Music library (track name or artist). Lists name — artist (album).",
			Params:      tools.Obj("query", tools.Str("query", "part of a track name or artist"), tools.Int("limit", "max tracks (default 10, max 30)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				if err := tools.ConfirmIfTainted(ctx, env, "music_search", "your Music library"); err != nil { // a page must not be able to direct reads of the user's library
					return "", err
				}
				a, err := tools.Decode[struct {
					Query string
					Limit int
				}](raw)
				if err != nil {
					return "", err
				}
				if strings.TrimSpace(a.Query) == "" {
					return "", errors.New("query is required")
				}
				lim := clampLimit(a.Limit, 10, 30)
				out, err := osascript(ctx, musicSearchScript, a.Query, strconv.Itoa(lim))
				if err != nil {
					return "", musicErr(err)
				}
				var sb strings.Builder
				for _, rec := range strings.Split(out, recSep) {
					if rec == "" {
						continue
					}
					f := strings.SplitN(rec, fldSep, 3)
					if len(f) != 3 {
						continue
					}
					line := cleanTitle(f[0])
					if a := cleanTitle(f[1]); a != "" {
						line += " — " + a
					}
					if al := cleanTitle(f[2]); al != "" {
						fmt.Fprintf(&sb, "\n- %s (%s)", line, al)
					} else {
						sb.WriteString("\n- " + line)
					}
				}
				return strings.TrimSpace(sb.String()), nil
			},
		},
		&tools.Tool{
			Name: "music_toggle", Category: "music", Risk: tools.RiskWrite,
			Description: "Toggle play/pause in Music.app and report what is playing now.",
			Params:      tools.Obj(""),
			Run:         transport(musicPlaypauseScript),
		},
		&tools.Tool{
			Name: "music_next", Category: "music", Risk: tools.RiskWrite,
			Description: "Skip to the next track in Music.app and report what is playing.",
			Params:      tools.Obj(""),
			Run:         transport(musicNextScript),
		},
		&tools.Tool{
			Name: "music_prev", Category: "music", Risk: tools.RiskWrite,
			Description: "Go back to the previous track in Music.app and report what is playing.",
			Params:      tools.Obj(""),
			Run:         transport(musicPrevScript),
		},
		&tools.Tool{
			Name: "music_play", Category: "music", Risk: tools.RiskWrite,
			Description: "Play in Music.app: with query, the first library track whose name or artist contains it; without, resume what was playing. Reports what is playing now.",
			Params:      tools.Obj("", tools.Str("query", "track name or artist (omit to resume)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				a, err := tools.Decode[struct {
					Query string
				}](raw)
				if err != nil {
					return "", err
				}
				var out string
				if q := strings.TrimSpace(a.Query); q != "" {
					out, err = osascript(ctx, musicPlayScript, q)
				} else {
					out, err = osascript(ctx, musicPlayScript)
				}
				if err != nil {
					return "", musicErr(err)
				}
				if strings.TrimSpace(out) == "notfound" {
					return "", fmt.Errorf("no track in the Music library matches %q — try music_search", a.Query)
				}
				return describeMiniState(out), nil
			},
		},
		&tools.Tool{
			Name: "music_volume", Category: "music", Risk: tools.RiskWrite,
			Description: "Read Music.app's volume (0–100); with volume, set it first.",
			Params:      tools.Obj("", tools.Int("volume", "0–100 (omit to just read)")),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				a, err := tools.Decode[struct {
					Volume *int `json:"volume"`
				}](raw)
				if err != nil {
					return "", err
				}
				var out string
				if a.Volume != nil {
					if *a.Volume < 0 || *a.Volume > 100 {
						return "", errors.New("volume must be between 0 and 100")
					}
					out, err = osascript(ctx, musicVolumeScript, strconv.Itoa(*a.Volume))
				} else {
					out, err = osascript(ctx, musicVolumeScript)
				}
				if err != nil {
					return "", musicErr(err)
				}
				v := strings.TrimSpace(out)
				if _, perr := strconv.Atoi(v); perr != nil {
					return "", errors.New("could not read Music.app's volume")
				}
				return "Volume: " + v, nil
			},
		},
		&tools.Tool{
			Name: "music_love", Category: "music", Risk: tools.RiskWrite,
			Description: "Toggle the loved flag of the current track in Music.app (off if already loved) and report the new state.",
			Params:      tools.Obj(""),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				if err := installed(); err != nil {
					return "", err
				}
				out, err := osascript(ctx, musicLoveScript)
				if err != nil {
					return "", musicErr(err)
				}
				if strings.TrimSpace(out) == "stopped" {
					return "Nothing is playing.", nil
				}
				f := strings.SplitN(out, fldSep, 2)
				if len(f) != 2 {
					return "Toggled the loved flag of the current track.", nil
				}
				name := cleanTitle(f[1])
				if name == "" {
					name = "the current track"
				}
				if strings.TrimSpace(f[0]) == "true" {
					return fmt.Sprintf("Loved: %s.", name), nil
				}
				return fmt.Sprintf("Unloved: %s.", name), nil
			},
		},
	)
}
