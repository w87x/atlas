package watchpage

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// diffMaxRunes clips each side of a change report to one line.
const diffMaxRunes = 120

// changeReport renders the one-line change report the poller posts and
// watch_check returns: the diff itself, then " at " the label or site the
// watch shows up under — "$649 → $589 (-$60) at sweetwater.com/store/x".
func changeReport(ref, oldVal, newVal string) string {
	return diffLine(oldVal, newVal) + " at " + ref
}

// diffLine renders the change between two observed values. When both carry
// a number (the first in each), the report is "old → new (±delta)" with the
// delta wearing the new value's currency sign; anything else is
// "changed: 'old' → 'new'". Both sides are clipped to one line.
func diffLine(oldVal, newVal string) string {
	oldPrefix, oldNum, oldOK := firstNumber(oldVal)
	_, newNum, newOK := firstNumber(newVal)
	if oldOK && newOK {
		line := fmt.Sprintf("%s → %s", truncateRunes(oldVal, diffMaxRunes), truncateRunes(newVal, diffMaxRunes))
		// Deltas are money more often than not: rounding to cents keeps
		// float artifacts ("60.98999999999998") out of the report.
		if d := math.Round((newNum-oldNum)*100) / 100; d != 0 {
			sign := "+"
			if d < 0 {
				sign, d = "-", -d
			}
			line += fmt.Sprintf(" (%s%s%s)", sign, currencySign(oldPrefix), strconv.FormatFloat(d, 'f', -1, 64))
		}
		return line
	}
	return fmt.Sprintf("changed: '%s' → '%s'",
		truncateRunes(oldVal, diffMaxRunes), truncateRunes(newVal, diffMaxRunes))
}

// firstNumber finds the first number in a value — "$649", "1,299.99",
// "Ships in 3 days" all qualify — and returns the text before it so the
// delta can wear the same currency sign as the value it came from.
var firstNumberRe = regexp.MustCompile(`[-+]?[0-9]+(?:\.[0-9]+)?`)

func firstNumber(v string) (prefix string, num float64, ok bool) {
	t := strings.ReplaceAll(v, ",", "")
	loc := firstNumberRe.FindStringIndex(t)
	if loc == nil {
		return "", 0, false
	}
	n, err := strconv.ParseFloat(t[loc[0]:loc[1]], 64)
	if err != nil {
		return "", 0, false
	}
	return t[:loc[0]], n, true
}

// currencySign picks the trailing currency sign of a value's numeric prefix,
// so the delta of "Price: $649" reports as "(-$60)", not "(-Price: $60)".
func currencySign(prefix string) string {
	prefix = strings.TrimRight(prefix, " \t")
	if prefix == "" {
		return ""
	}
	if r, _ := utf8.DecodeLastRuneInString(prefix); r == '$' || r == '€' || r == '£' || r == '¥' || r == '₹' {
		return string(r)
	}
	return ""
}

// watchRef names a watch in reports and notifications: the label when the
// user gave one, else the page's host and path.
func watchRef(w watch) string {
	if w.Label != "" {
		return w.Label
	}
	if u, err := url.Parse(w.URL); err == nil && u.Host != "" {
		return strings.TrimSuffix(u.Host+u.Path, "/")
	}
	return w.URL
}

// truncateRunes caps s at max runes, marking the cut with an ellipsis.
func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "…"
}
