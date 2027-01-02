package config

import (
	"os"
	"strings"
	"testing"
)

func TestSimulationAdjustments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATLAS_HOME", home)

	// A plain load with a DSN in the file.
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDSN("postgres://u@h/atlas"); err != nil {
		t.Fatal(err)
	}

	// Simulation on: the file DSN gains the suffix and the data dir the
	// simulation segment — both runtime-only.
	t.Setenv("ATLAS_SIMULATION", "true")
	c2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c2.DSN != "postgres://u@h/atlas_sim" {
		t.Fatalf("DSN = %q, want the _sim suffix", c2.DSN)
	}
	if !strings.HasSuffix(c2.DataDir, "simulation") {
		t.Fatalf("DataDir = %q, want a simulation segment", c2.DataDir)
	}

	// Save persists the file's values, not the adjusted ones.
	if err := c2.Save(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(c2.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "_sim") {
		t.Fatalf("simulation adjustments must not persist:\n%s", b)
	}

	// Explicit env overrides win: no suffix, no segment.
	t.Setenv("ATLAS_DSN", "postgres://u@h/explicit")
	t.Setenv("ATLAS_DATA", t.TempDir())
	c3, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c3.DSN != "postgres://u@h/explicit" {
		t.Fatalf("DSN = %q, want the env value untouched", c3.DSN)
	}
	if strings.HasSuffix(c3.DataDir, "simulation") {
		t.Fatalf("DataDir = %q, want the env value untouched", c3.DataDir)
	}
}
