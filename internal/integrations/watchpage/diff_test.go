package watchpage

import (
	"fmt"
	"strings"
	"testing"
)

func TestDiffLine(t *testing.T) {
	for _, tt := range []struct{ old, new, want string }{
		{"$649", "$589", "$649 → $589 (-$60)"},
		{"$589", "$649", "$589 → $649 (+$60)"},
		{"In stock for $1,299", "In stock for $1,149", "In stock for $1,299 → In stock for $1,149 (-$150)"},
		{"649", "589", "649 → 589 (-60)"},
		{"$649.99", "$589", "$649.99 → $589 (-$60.99)"},
		{"$649.00", "$649", "$649.00 → $649"}, // same number: no delta parenthetical
		{"€649", "€589", "€649 → €589 (-€60)"},
		{`Out of stock`, `In stock`, "changed: 'Out of stock' → 'In stock'"},
		{`Out of stock`, "$649", "changed: 'Out of stock' → '$649'"}, // numbers on one side only
	} {
		if got := diffLine(tt.old, tt.new); got != tt.want {
			t.Errorf("diffLine(%q, %q) = %q, want %q", tt.old, tt.new, got, tt.want)
		}
	}
}

func TestDiffLineClipsLongValues(t *testing.T) {
	old, new := strings.Repeat("a", 300), strings.Repeat("b", 300)
	want := fmt.Sprintf("changed: '%s' → '%s'", truncateRunes(old, diffMaxRunes), truncateRunes(new, diffMaxRunes))
	if want == fmt.Sprintf("changed: '%s' → '%s'", old, new) {
		t.Fatal("fixture values must be long enough to clip")
	}
	if got := diffLine(old, new); got != want {
		t.Errorf("clipped diff = %q, want %q", got, want)
	}
}

func TestChangeReport(t *testing.T) {
	if got := changeReport("Guitar price", "$649", "$589"); got != "$649 → $589 (-$60) at Guitar price" {
		t.Errorf("changeReport = %q", got)
	}
}

func TestWatchRef(t *testing.T) {
	for _, tt := range []struct {
		w    watch
		want string
	}{
		{watch{Label: "Guitar price", URL: "https://sweetwater.com/store/x"}, "Guitar price"},
		{watch{URL: "https://sweetwater.com/store/x"}, "sweetwater.com/store/x"},
		{watch{URL: "https://sweetwater.com/store/x/"}, "sweetwater.com/store/x"},
		{watch{URL: "https://example.org"}, "example.org"},
		{watch{URL: ":/not a url"}, ":/not a url"},
	} {
		if got := watchRef(tt.w); got != tt.want {
			t.Errorf("watchRef(%+v) = %q, want %q", tt.w, got, tt.want)
		}
	}
}

func TestFirstNumber(t *testing.T) {
	for _, tt := range []struct {
		v      string
		prefix string
		num    float64
		ok     bool
	}{
		{"$649", "$", 649, true},
		{"Price: $1,299.99", "Price: $", 1299.99, true},
		{"649", "", 649, true},
		{"only 3 left in stock", "only ", 3, true},
		{"In stock", "", 0, false},
		{"no digits here", "", 0, false},
		{"-12.5 dB threshold", "", -12.5, true},
	} {
		prefix, num, ok := firstNumber(tt.v)
		if prefix != tt.prefix || num != tt.num || ok != tt.ok {
			t.Errorf("firstNumber(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tt.v, prefix, num, ok, tt.prefix, tt.num, tt.ok)
		}
	}
}

func TestNormalizeInterval(t *testing.T) {
	for _, tt := range []struct{ in, want int }{
		{0, 30}, {-3, 30}, {3, 5}, {5, 5}, {45, 45}, {999999, maxIntervalMinutes},
	} {
		if got := normalizeInterval(tt.in); got != tt.want {
			t.Errorf("normalizeInterval(%d) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("short", 120); got != "short" {
		t.Errorf("short string = %q", got)
	}
	if got := truncateRunes(strings.Repeat("é", 130), 120); got != strings.Repeat("é", 120)+"…" {
		t.Errorf("clip should cut runes, not bytes: %q…", got[:20])
	}
}
