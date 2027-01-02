package lastfm

import (
	"net/url"
	"strings"
	"testing"
)

func TestSimCall(t *testing.T) {
	svc := &Service{}

	// track.getSimilar echoes the artist and track, honouring the limit.
	var sim struct {
		SimilarTracks struct {
			Track []struct {
				Name   string `json:"name"`
				Artist struct {
					Name string `json:"name"`
				} `json:"artist"`
			} `json:"track"`
		} `json:"similartracks"`
	}
	p := url.Values{"method": {"track.getSimilar"}, "artist": {"Radiohead"}, "track": {"Creep"}, "limit": {"3"}}
	if err := svc.simCall(p, &sim); err != nil {
		t.Fatal(err)
	}
	if len(sim.SimilarTracks.Track) != 3 {
		t.Fatalf("similar answered %d tracks, want 3", len(sim.SimilarTracks.Track))
	}
	if sim.SimilarTracks.Track[0].Artist.Name != "Radiohead" {
		t.Fatalf("artist = %q, want the query echoed", sim.SimilarTracks.Track[0].Artist.Name)
	}
	if !strings.Contains(sim.SimilarTracks.Track[0].Name, "Creep") {
		t.Fatalf("track name %q does not echo the query", sim.SimilarTracks.Track[0].Name)
	}

	// artist.getTopTracks honours the limit.
	var top struct {
		TopTracks struct {
			Track []map[string]any `json:"track"`
		} `json:"toptracks"`
	}
	p2 := url.Values{"method": {"artist.getTopTracks"}, "artist": {"Radiohead"}, "limit": {"4"}}
	if err := svc.simCall(p2, &top); err != nil {
		t.Fatal(err)
	}
	if len(top.TopTracks.Track) != 4 {
		t.Fatalf("top tracks answered %d, want 4", len(top.TopTracks.Track))
	}

	// album.getInfo answers the album's own tracks.
	var album struct {
		Album struct {
			Name   string `json:"name"`
			Artist string `json:"artist"`
			Tracks struct {
				Track []map[string]any `json:"track"`
			} `json:"tracks"`
		} `json:"album"`
	}
	p3 := url.Values{"method": {"album.getInfo"}, "artist": {"Radiohead"}, "album": {"Pablo Honey"}}
	if err := svc.simCall(p3, &album); err != nil {
		t.Fatal(err)
	}
	if album.Album.Name != "Pablo Honey" || album.Album.Artist != "Radiohead" {
		t.Fatalf("album = %+v", album.Album)
	}
	if len(album.Album.Tracks.Track) != 10 {
		t.Fatalf("album answered %d tracks, want 10", len(album.Album.Tracks.Track))
	}

	// An unmodelled method answers an empty envelope rather than failing.
	var empty map[string]any
	if err := svc.simCall(url.Values{"method": {"artist.getPeers"}}, &empty); err != nil {
		t.Fatal(err)
	}
}
