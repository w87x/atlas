package lastfm

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
)

// The sim lane: a simulated atlas still asks Last.fm what sounds like a given
// track — the answers come from these fixtures instead. They echo the query
// back through a small pool of names, so a tool's output reads the way the
// real one does (ranks, play counts, durations and all) without a key or a
// network behind it.

var simTrackNames = []string{
	"Midnight Signal", "Paper Lanterns", "Static Bloom", "Harbor Lights", "Glass Rivers",
	"Iron Winter", "Velvet Static", "Neon Orchard", "Salt and Smoke", "Falling into Place",
}

var simAlbumNames = []string{
	"Glass Rivers", "Iron Winter", "Neon Orchard", "Harbor Lights", "Paper Lanterns",
}

// simCall is the wire half of the sim lane: call() lands here, and the method
// answers with the same JSON envelope the real API would send, decoded into
// out the same way.
func (s *Service) simCall(params url.Values, out any) error {
	var raw []byte
	switch params.Get("method") {
	case "track.getSimilar":
		artist, track := params.Get("artist"), params.Get("track")
		limit := simLimit(params, 5)
		tracks := make([]map[string]any, 0, limit)
		for i := range limit {
			tracks = append(tracks, map[string]any{
				"name":   fmt.Sprintf("%s — %s", track, simTrackNames[i%len(simTrackNames)]),
				"match":  0.92 - 0.04*float64(i),
				"artist": map[string]any{"name": artist},
			})
		}
		raw, _ = json.Marshal(map[string]any{"similartracks": map[string]any{"track": tracks}})
	case "artist.getTopTracks":
		limit := simLimit(params, 20)
		tracks := make([]map[string]any, 0, limit)
		for i := range limit {
			tracks = append(tracks, map[string]any{
				"name":      simTrackNames[i%len(simTrackNames)],
				"playcount": strconv.Itoa(250_000 - i*17_000),
				"listeners": strconv.Itoa(40_000 - i*2_300),
			})
		}
		raw, _ = json.Marshal(map[string]any{"toptracks": map[string]any{"track": tracks}})
	case "artist.getTopAlbums":
		limit := simLimit(params, 20)
		if limit > len(simAlbumNames) {
			limit = len(simAlbumNames)
		}
		albums := make([]map[string]any, 0, limit)
		for i := range limit {
			albums = append(albums, map[string]any{
				"name":      simAlbumNames[i],
				"playcount": 180_000 - i*21_000,
			})
		}
		raw, _ = json.Marshal(map[string]any{"topalbums": map[string]any{"album": albums}})
	case "album.getInfo":
		artist, album := params.Get("artist"), params.Get("album")
		tracks := make([]map[string]any, 0, 10)
		for i := range 10 {
			tracks = append(tracks, map[string]any{
				"name":     simTrackNames[i%len(simTrackNames)],
				"duration": strconv.Itoa(180 + i*17),
				"@attr":    map[string]any{"rank": strconv.Itoa(i + 1)},
			})
		}
		raw, _ = json.Marshal(map[string]any{"album": map[string]any{
			"name":   album,
			"artist": artist,
			"tracks": map[string]any{"track": tracks},
		}})
	default:
		raw = []byte(`{}`)
	}
	return json.Unmarshal(raw, out)
}

// simLimit reads the limit parameter, clamped the way the tools clamp it.
func simLimit(params url.Values, def int) int {
	n, err := strconv.Atoi(params.Get("limit"))
	if err != nil || n <= 0 {
		n = def
	}
	return min(n, 50)
}
