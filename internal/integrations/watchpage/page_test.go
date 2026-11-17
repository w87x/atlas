package watchpage

import (
	"errors"
	"regexp"
	"testing"
)

func TestStripTags(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"plain text stays", "plain text stays"},
		{"<p>a &amp; b</p>", "a & b"},
		{"a\n\t b   c", "a b c"},
		{"<div>keep</div><script type=\"text/javascript\">\nvar x=1;</script><style>.a{color:red}</style>tail", "keep tail"},
		{"<p>Tom &amp; Jerry &#39;45</p>", "Tom & Jerry '45"},
	} {
		if got := stripTags(tt.in); got != tt.want {
			t.Errorf("stripTags(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestApplyExtract(t *testing.T) {
	for _, tt := range []struct {
		pattern, text, want string
		ok                  bool
	}{
		{"", "whole page text", "whole page text", true},                        // no regex: the whole text
		{`\$[0-9]+`, "In stock for $649 today", "$649", true},                   // no group: the whole match
		{`In stock for (\$[0-9,]+)`, "In stock for $1,299 now", "$1,299", true}, // first capture group
		{`(a)(b)`, "ab", "a", true},
		{`Sold out`, "In stock for $649", "", false},  // miss
		{`(\s*)stock`, "just plain stock", "", false}, // capture matched only whitespace: a miss
		{`Out of stock`, "The item is back in stock", "", false},
	} {
		var re *regexp.Regexp
		if tt.pattern != "" {
			re = regexp.MustCompile(tt.pattern)
		}
		got, ok := applyExtract(re, tt.text)
		if got != tt.want || ok != tt.ok {
			t.Errorf("applyExtract(%q) = (%q, %v), want (%q, %v)", tt.pattern, got, ok, tt.want, tt.ok)
		}
	}
}

func TestErrorObservationIsHashedDistinctly(t *testing.T) {
	e1 := errorObservation(errors.New("HTTP 500"))
	e2 := errorObservation(errors.New("HTTP 503"))
	if !e1.err || !e2.err {
		t.Fatal("error observations must be marked err")
	}
	if e1.value == e2.value || e1.hash == e2.hash {
		t.Error("different errors must land as different states so a change between them is recorded")
	}
	if !isErrValue(e1.value) || errText(e1.value) != "HTTP 500" {
		t.Errorf("error state %q should round-trip through isErrValue/errText", e1.value)
	}
}
