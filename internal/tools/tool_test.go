package tools

import (
	"fmt"
	"testing"
)

// The interview's fixed form asks five questions, so the cap must let a honest five-item form
// through; beyond that questions are dropped, and blanks never count.
func TestQItemsCapFive(t *testing.T) {
	var in []QRaw
	for i := 0; i < 7; i++ {
		text := fmt.Sprintf("question number %d?", i)
		if i == 2 {
			text = "   " // a blank question is skipped and does not consume the cap
		}
		in = append(in, QRaw{Header: fmt.Sprintf("Q%d", i), Question: text, Type: "text"})
	}
	items := QItems(in)
	if len(items) != 5 {
		t.Fatalf("a five-item form must survive intact, then cap: got %d", len(items))
	}
	for i, it := range items {
		if it.Header == "Q2" {
			t.Fatalf("a blank question must be skipped, item %d = %+v", i, it)
		}
	}
}
