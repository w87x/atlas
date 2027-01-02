package watchpage

import (
	"context"
	"testing"
)

func TestSimObserve(t *testing.T) {
	svc := &Service{Sim: true}
	ctx := context.Background()
	w := watch{URL: "https://example.com/price", Extract: `Price: ([\d.]+)`}

	o, err := svc.observe(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	if o.value == "" || o.err {
		t.Fatalf("observation = %+v", o)
	}
	if o.hash != hashOf(o.value) {
		t.Fatal("hash does not match the value")
	}

	// Stable across checks: the baseline never moves, so the poller would
	// keep saying unchanged — the way a quiet real page would.
	o2, err := svc.observe(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	if o2.value != o.value || o2.hash != o.hash {
		t.Fatal("observation drifted between checks")
	}

	// A different watch reads a different value.
	o3, err := svc.observe(ctx, watch{URL: "https://example.com/other"})
	if err != nil {
		t.Fatal(err)
	}
	if o3.value == o.value {
		t.Fatal("two watches read the same value")
	}
}
