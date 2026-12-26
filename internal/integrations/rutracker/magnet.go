package rutracker

import (
	"encoding/hex"
	"net/url"
	"strings"
)

// BuildMagnet renders the magnet URI of a torrent. The trackers keep their
// input order (announce first, then the announce-list) with duplicates
// dropped, so the tracker the file names first stays first.
func BuildMagnet(infoHash [20]byte, name string, trackers []string) string {
	var sb strings.Builder
	sb.WriteString("magnet:?xt=urn:btih:")
	sb.WriteString(hex.EncodeToString(infoHash[:]))
	if name != "" {
		sb.WriteString("&dn=")
		sb.WriteString(escapeParam(name))
	}
	seen := make(map[string]bool, len(trackers))
	for _, t := range trackers {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		sb.WriteString("&tr=")
		sb.WriteString(escapeParam(t))
	}
	return sb.String()
}

// escapeParam percent-encodes one magnet parameter. url.QueryEscape is close
// but renders spaces as "+", and magnet URIs are not form data — a consumer
// that reads the parameter verbatim would keep the plus. %20 is what every
// magnet handler understands.
func escapeParam(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}
