package rutracker

import (
	"crypto/sha1"
	"strings"
	"testing"
)

func TestParseTorrentFields(t *testing.T) {
	torrent, infoSpan := torrentFixture()
	meta, err := parseTorrent([]byte(torrent))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum([]byte(infoSpan))
	if meta.InfoHash != sum {
		t.Fatalf("info hash mismatch: want %x, got %x", sum, meta.InfoHash)
	}
	if meta.Name != "abc" {
		t.Fatalf("want name abc, got %q", meta.Name)
	}
	if meta.Announce != "http://tracker.example/announce" {
		t.Fatalf("announce not extracted: %q", meta.Announce)
	}
	// announce first, then the flattened announce-list
	want := []string{"http://tracker.example/announce", "http://t1.example/announce", "http://tracker.example/announce"}
	if strings.Join(meta.Trackers, "|") != strings.Join(want, "|") {
		t.Fatalf("trackers: want %v, got %v", want, meta.Trackers)
	}
}

// name.utf-8 fills the gap when the plain name key is absent.
func TestParseTorrentNameUTF8Fallback(t *testing.T) {
	info := "d" + bstr("name.utf-8") + bstr("имя") + bstr("length") + bint(1) + bstr("pieces") + bstr("XX") + "e"
	torrent := "d" + bstr("info") + info + bstr("announce") + bstr("http://t.example/a") + "e"
	meta, err := parseTorrent([]byte(torrent))
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "имя" {
		t.Fatalf("want the name.utf-8 value, got %q", meta.Name)
	}
}

// Every malformed input must come back as an error — never a panic, never a
// silent success.
func TestParseTorrentMalformed(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"truncated inside a key", "d4:info"},
		{"truncated right after the root", "d"},
		{"non-dict root", "5:abcde"},
		{"integer root", "i42e"},
		{"missing info dictionary", "d" + bstr("announce") + bstr("http://t.example/a") + "e"},
		{"info is not a dictionary", "d" + bstr("info") + "i5e" + "e"},
		{"truncated string body", "d" + bstr("info") + "d" + bstr("name") + "5:abc" + "e"},
		{"announce-list tier is not a list", "d" + bstr("info") + "d" + bstr("name") + bstr("a") + "e" +
			bstr("announce-list") + "l" + bstr("http://t.example/a") + "ee"},
		{"bad integer", "d" + bstr("info") + "d" + bstr("x") + "i1x2e" + "e" + "e"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("parseTorrent panicked on %q: %v", c.input, r)
				}
			}()
			if _, err := parseTorrent([]byte(c.input)); err == nil {
				t.Fatalf("want an error for %q", c.input)
			}
		})
	}
}

// ── magnet ──────────────────────────────────────────────────────────────────

func TestBuildMagnet(t *testing.T) {
	var h [20]byte
	for i := range h {
		h[i] = byte(i)
	}
	m := BuildMagnet(h, "a name", []string{
		"  http://t.example/announce  ", // trimmed
		"http://t.example/announce",     // duplicate, dropped
		"",                              // empty, dropped
		"http://t2.example/announce",
	})
	want := "magnet:?xt=urn:btih:" +
		"000102030405060708090a0b0c0d0e0f10111213" +
		"&dn=a%20name" +
		"&tr=http%3A%2F%2Ft.example%2Fannounce" +
		"&tr=http%3A%2F%2Ft2.example%2Fannounce"
	if m != want {
		t.Fatalf("magnet mismatch:\n got %s\nwant %s", m, want)
	}
}

func TestBuildMagnetWithoutNameAndTrackers(t *testing.T) {
	m := BuildMagnet([20]byte{}, "", nil)
	if m != "magnet:?xt=urn:btih:"+strings.Repeat("00", 20) {
		t.Fatalf("minimal magnet wrong: %s", m)
	}
}
