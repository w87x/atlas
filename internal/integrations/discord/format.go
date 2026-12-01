package discord

import (
	"regexp"
	"strings"
)

var headRe = regexp.MustCompile(`(?m)^#{1,6}\s+(.+)$`)

// ToDiscord readies a Markdown reply for Discord. Discord renders Markdown
// itself (code fences, bold, italic, links, bullets), so the only rewrite is
// headings, which chat apps show badly: they become bold lines.
func ToDiscord(md string) string {
	return headRe.ReplaceAllString(md, "**$1**")
}

// Split breaks text into Discord-sized messages (≤ limit runes) at line boundaries.
func Split(s string, limit int) []string {
	r := []rune(s)
	if len(r) <= limit {
		return []string{s}
	}
	var out []string
	for len(r) > limit {
		cut := limit
		for i := limit; i > limit/2; i-- {
			if r[i-1] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimRight(string(r[:cut]), "\n"))
		r = []rune(strings.TrimLeft(string(r[cut:]), "\n"))
	}
	if len(r) > 0 {
		out = append(out, string(r))
	}
	return out
}
