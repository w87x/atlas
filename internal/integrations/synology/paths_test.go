package synology

import "testing"

// TestSharePath ports the donor's canonicalization table: the three accepted
// spellings (share/folder, /share/folder, /volumeN/share/folder) must land
// on one canonical path, and traversal or foreign-volume paths must be
// refused before anything reaches the NAS.
func TestSharePath(t *testing.T) {
	for _, volume := range []string{"", "volume1", "volume3"} {
		v, _ := parseVolume(volume)
		for _, input := range []string{"downloads/movies", "/downloads/movies", "/" + v + "/downloads/movies", v + "/downloads//movies/"} {
			got, err := sharePath(volume, input)
			if err != nil || got != "/downloads/movies" {
				t.Errorf("sharePath(%q, %q) = %q, %v; want \"/downloads/movies\"", volume, input, got, err)
			}
		}
		for _, input := range []string{"/volume99/downloads", "/downloads/../media", "/" + v + "/../downloads", "foo\x00bar"} {
			if _, err := sharePath(volume, input); err == nil {
				t.Errorf("accepted %q", input)
			}
		}
	}
	for _, bad := range []string{"volume1/downloads", "../volume1", "volume", "media"} {
		if _, err := parseVolume(bad); err == nil {
			t.Errorf("accepted volume %q", bad)
		}
	}
}
