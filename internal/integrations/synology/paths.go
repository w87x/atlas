package synology

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

var volumeName = regexp.MustCompile(`^volume[0-9]+$`)

// parseVolume normalizes the configured volume name, defaulting to volume1.
// It rejects names outside the volumeN shape so a misconfiguration fails
// once, loudly, instead of silently producing unreachable paths.
func parseVolume(raw string) (string, error) {
	v := strings.Trim(strings.TrimSpace(raw), "/")
	if v == "" {
		v = "volume1"
	}
	if !volumeName.MatchString(v) {
		return "", fmt.Errorf("volume must be a DSM volume name, e.g. volume1")
	}
	return v, nil
}

// sharePath canonicalizes user-supplied filesystem paths into the common
// tool namespace: /share/folder. Physical volume paths are aliases, not
// paths File Station accepts on the wire, so /volume1/share/folder,
// share/folder and /share/folder all mean the same thing. This assumes a
// single volume; it does not remap shares or constrain DSM permissions, but
// it does refuse to translate a path outside the configured volume and to
// climb out of it with "..".
func sharePath(volume, raw string) (string, error) {
	v, err := parseVolume(volume)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(raw)
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("path must not contain NUL")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("path must not contain '..' components")
		}
	}
	p = path.Clean("/" + p)
	first := strings.Split(strings.TrimPrefix(p, "/"), "/")[0]
	if volumeName.MatchString(first) {
		if first != v {
			return "", fmt.Errorf("path uses %s, but configured volume is %s", first, v)
		}
		p = strings.TrimPrefix(p, "/"+v)
		if p == "" {
			p = "/"
		}
	}
	return p, nil
}

// splitCommaList splits a comma-separated argument, dropping blanks. Task
// lists and multi-path arguments arrive this way.
func splitCommaList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
