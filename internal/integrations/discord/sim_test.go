package discord

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"atlas/internal/agent"
)

func TestSimChannel(t *testing.T) {
	b := &Bot{Sim: true}

	// Test validates the token against the fixture.
	name, err := b.Test(context.Background(), "token")
	if err != nil || name != "atlas-sim" {
		t.Fatalf("Test = %q, %v; want atlas-sim", name, err)
	}

	// The sim lane's channel: the notice lands in the logs, not the wire.
	var logged []string
	b.Logf = func(level, source, format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	where, err := b.Deliver(context.Background(), agent.Notice{Agent: "atlas", Text: "hello from the sim"})
	if err != nil {
		t.Fatal(err)
	}
	if where != "discord (simulated)" {
		t.Fatalf("Deliver = %q", where)
	}
	if len(logged) == 0 || !strings.Contains(logged[0], "hello from the sim") {
		t.Fatalf("notice did not land in the logs: %v", logged)
	}
}
