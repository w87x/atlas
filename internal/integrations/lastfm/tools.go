package lastfm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"atlas/internal/tools"
)

// lastfmSimilarArgs, lastfmArtistArgs, lastfmArtistAlbumArgs and
// lastfmAlbumArgs are the tools' inputs.
type (
	lastfmSimilarArgs struct {
		Tracks []string `json:"tracks"`
		Count  int      `json:"count"`
	}
	lastfmArtistArgs struct {
		Artist string `json:"artist"`
		Count  int    `json:"count"`
	}
	lastfmArtistAlbumArgs struct {
		Artist string `json:"artist"`
		Count  int    `json:"count"`
	}
	lastfmAlbumArgs struct {
		Artist string `json:"artist"`
		Album  string `json:"album"`
	}
)

// RegisterTools installs the lastfm_* tools. All of them are reads whose
// output is text fetched from the API: RiskRead throughout, Untrusted so
// remote content taints the turn.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(
		&tools.Tool{
			Name: "lastfm_find_similar", Category: "lastfm", Risk: tools.RiskRead, Untrusted: true,
			Description: "Find tracks similar to given ones via Last.fm. Each entry must be in " +
				"\"Artist - Track\" format (e.g. \"Radiohead - Creep\"); every input is answered in order with " +
				"its similar tracks and a 0–100% similarity score, or an inline note when the format is off or " +
				"Last.fm does not know the track. count caps the similar tracks per input (default 10).",
			Params: tools.Obj("tracks",
				tools.StrList("tracks", `Tracks in "Artist - Track" format, e.g. "Radiohead - Creep".`),
				tools.Int("count", "Maximum similar tracks per input (default 10)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[lastfmSimilarArgs](raw)
				if err != nil {
					return "", err
				}
				return s.similarTracks(ctx, a.Tracks, a.Count)
			},
		},

		&tools.Tool{
			Name: "lastfm_list_artist_tracks", Category: "lastfm", Risk: tools.RiskRead, Untrusted: true,
			Description: "An artist's top tracks by play count via Last.fm, with listener counts. Use for " +
				"\"what's their biggest song\" and playlist seeds. count caps the list (default 20).",
			Params: tools.Obj("artist",
				tools.Str("artist", "Artist name (Last.fm autocorrects it)."),
				tools.Int("count", "Maximum results (default 20)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[lastfmArtistArgs](raw)
				if err != nil {
					return "", err
				}
				return s.artistTracks(ctx, a.Artist, a.Count)
			},
		},

		&tools.Tool{
			Name: "lastfm_list_artist_albums", Category: "lastfm", Risk: tools.RiskRead, Untrusted: true,
			Description: "An artist's top albums by play count via Last.fm — the discography to reach for. " +
				"count caps the list (default 20).",
			Params: tools.Obj("artist",
				tools.Str("artist", "Artist name (Last.fm autocorrects it)."),
				tools.Int("count", "Maximum results (default 20)."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[lastfmArtistAlbumArgs](raw)
				if err != nil {
					return "", err
				}
				return s.artistAlbums(ctx, a.Artist, a.Count)
			},
		},

		&tools.Tool{
			Name: "lastfm_list_album_tracks", Category: "lastfm", Risk: tools.RiskRead, Untrusted: true,
			Description: "The full tracklist of one album via Last.fm: track order and durations, " +
				"artist and album resolved with autocorrect.",
			Params: tools.Obj("artist,album",
				tools.Str("artist", "Album's artist name."),
				tools.Str("album", "Album name."),
			),
			Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
				a, err := tools.Decode[lastfmAlbumArgs](raw)
				if err != nil {
					return "", err
				}
				return s.albumTracks(ctx, a.Artist, a.Album)
			},
		},
	)
}

// similarTracks answers each input track with its similar tracks (the
// module's tolerant flow: a bad or unknown input becomes an inline error
// line, never a failed call). One API request per input.
func (s *Service) similarTracks(ctx context.Context, tracks []string, count int) (string, error) {
	if len(tracks) == 0 {
		return "", errors.New("tracks is required and must not be empty")
	}
	if count <= 0 {
		count = 10
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return "", err
	}

	type similarTrack struct {
		Artist     string
		Track      string
		Similarity float64
	}
	type inputResult struct {
		Input   string
		Similar []similarTrack
		Error   string
	}

	var results []inputResult
	for _, trackStr := range tracks {
		artist, track := parseArtistTrack(trackStr)
		if artist == "" || track == "" {
			results = append(results, inputResult{
				Input: trackStr,
				Error: `use "Artist - Track" format`,
			})
			continue
		}

		var resp struct {
			SimilarTracks struct {
				Track []struct {
					Name   string  `json:"name"`
					Match  float64 `json:"match"`
					Artist struct {
						Name string `json:"name"`
					} `json:"artist"`
				} `json:"track"`
			} `json:"similartracks"`
			Error   int    `json:"error"`
			Message string `json:"message"`
		}
		err := s.call(ctx, cfg.APIKey, url.Values{
			"method":      {"track.getSimilar"},
			"artist":      {artist},
			"track":       {track},
			"limit":       {fmt.Sprint(count)},
			"autocorrect": {"1"},
		}, &resp)
		switch {
		case err != nil:
			results = append(results, inputResult{Input: trackStr, Error: err.Error()})
			continue
		case resp.Error != 0:
			results = append(results, inputResult{Input: trackStr, Error: apiErrorMessage(resp.Error, resp.Message)})
			continue
		}

		r := inputResult{Input: trackStr}
		for _, t := range resp.SimilarTracks.Track {
			r.Similar = append(r.Similar, similarTrack{
				Artist:     t.Artist.Name,
				Track:      t.Name,
				Similarity: roundPct(t.Match),
			})
		}
		results = append(results, r)
	}

	var sb strings.Builder
	for _, r := range results {
		fmt.Fprintf(&sb, "Input: %s\n", r.Input)
		if r.Error != "" {
			fmt.Fprintf(&sb, "  Error: %s\n", r.Error)
		} else if len(r.Similar) == 0 {
			fmt.Fprintf(&sb, "  No similar tracks found.\n")
		} else {
			for i, t := range r.Similar {
				fmt.Fprintf(&sb, "  %2d. %-6.1f%%  %s – %s\n", i+1, t.Similarity, t.Artist, t.Track)
			}
		}
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// artistTracks renders an artist's top tracks, plays and listeners after them.
func (s *Service) artistTracks(ctx context.Context, artist string, count int) (string, error) {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return "", errors.New("artist is required")
	}
	if count <= 0 {
		count = 20
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return "", err
	}

	var resp struct {
		TopTracks struct {
			Track []struct {
				Name      string `json:"name"`
				Playcount string `json:"playcount"`
				Listeners string `json:"listeners"`
			} `json:"track"`
		} `json:"toptracks"`
		Error   int    `json:"error"`
		Message string `json:"message"`
	}
	if err := s.call(ctx, cfg.APIKey, url.Values{
		"method":      {"artist.getTopTracks"},
		"artist":      {artist},
		"limit":       {fmt.Sprint(count)},
		"autocorrect": {"1"},
	}, &resp); err != nil {
		return "", err
	}
	if resp.Error != 0 {
		return "", errors.New(apiErrorMessage(resp.Error, resp.Message))
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Top tracks — %s:\n\n", artist)
	for i, t := range resp.TopTracks.Track {
		fmt.Fprintf(&sb, "  %2d. %s\n", i+1, t.Name)
		if t.Playcount != "" {
			fmt.Fprintf(&sb, "      plays: %s  listeners: %s\n", t.Playcount, t.Listeners)
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// artistAlbums renders an artist's top albums with their play counts.
func (s *Service) artistAlbums(ctx context.Context, artist string, count int) (string, error) {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return "", errors.New("artist is required")
	}
	if count <= 0 {
		count = 20
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return "", err
	}

	var resp struct {
		TopAlbums struct {
			Album []struct {
				Name      string `json:"name"`
				Playcount int    `json:"playcount"`
			} `json:"album"`
		} `json:"topalbums"`
		Error   int    `json:"error"`
		Message string `json:"message"`
	}
	if err := s.call(ctx, cfg.APIKey, url.Values{
		"method":      {"artist.getTopAlbums"},
		"artist":      {artist},
		"limit":       {fmt.Sprint(count)},
		"autocorrect": {"1"},
	}, &resp); err != nil {
		return "", err
	}
	if resp.Error != 0 {
		return "", errors.New(apiErrorMessage(resp.Error, resp.Message))
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Top albums — %s:\n\n", artist)
	for i, a := range resp.TopAlbums.Album {
		fmt.Fprintf(&sb, "  %2d. %s", i+1, a.Name)
		if a.Playcount > 0 {
			fmt.Fprintf(&sb, "  (%d plays)", a.Playcount)
		}
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// albumTracks renders one album's tracklist: rank, name, duration.
func (s *Service) albumTracks(ctx context.Context, artist, album string) (string, error) {
	artist = strings.TrimSpace(artist)
	album = strings.TrimSpace(album)
	if artist == "" || album == "" {
		return "", errors.New("artist and album are required")
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return "", err
	}

	var resp struct {
		Album struct {
			Name   string `json:"name"`
			Artist string `json:"artist"`
			Tracks struct {
				Track []struct {
					Name     string `json:"name"`
					Duration string `json:"duration"`
					Attr     struct {
						Rank string `json:"rank"`
					} `json:"@attr"`
				} `json:"track"`
			} `json:"tracks"`
		} `json:"album"`
		Error   int    `json:"error"`
		Message string `json:"message"`
	}
	if err := s.call(ctx, cfg.APIKey, url.Values{
		"method":      {"album.getInfo"},
		"artist":      {artist},
		"album":       {album},
		"autocorrect": {"1"},
	}, &resp); err != nil {
		return "", err
	}
	if resp.Error != 0 {
		return "", errors.New(apiErrorMessage(resp.Error, resp.Message))
	}

	a := resp.Album
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s — %s\n\n", a.Artist, a.Name)
	for _, t := range a.Tracks.Track {
		dur := formatDuration(t.Duration)
		fmt.Fprintf(&sb, "  %3s. %-40s %s\n", t.Attr.Rank, t.Name, dur)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// apiErrorMessage prefers Last.fm's own wording, falling back to the code.
func apiErrorMessage(code int, message string) string {
	if strings.TrimSpace(message) != "" {
		return message
	}
	return fmt.Sprintf("Last.fm error %d", code)
}
