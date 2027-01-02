package memory

import (
	"context"
	"slices"
	"testing"
)

// The engine-mediated half of repo orientation: facts filed the way memory_store would file them —
// the bank landed on, the tag applied, duplicates recognized on the second scan, and taint passed
// through when the repository itself was untrusted content.
func TestStoreRepoFacts(t *testing.T) {
	s, _ := newSvc(t)
	ctx := context.Background()
	facts := []string{
		`The repository "atlas" is at /home/danil/atlas; it is mainly Go (212 files).`,
		`In atlas, build with: go build ./... .`,
		`In atlas, run the tests with: go test ./... .`,
	}
	stored, known, err := s.StoreRepoFacts(ctx, "atlas", 7, "atlas", facts, false)
	if err != nil || stored != 3 || known != 0 {
		t.Fatalf("first scan: stored=%d known=%d err=%v", stored, known, err)
	}
	stored, known, err = s.StoreRepoFacts(ctx, "atlas", 7, "atlas", facts, false)
	if err != nil || stored != 0 || known != 3 {
		t.Fatalf("second scan of the same repo: stored=%d known=%d err=%v", stored, known, err)
	}
	bank, err := s.BankBySpec(ctx, "project:atlas", "atlas", false)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := s.Facts(ctx, bank.ID, "", false, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 3 {
		t.Fatalf("the bank holds %d facts, want 3", len(fs))
	}
	for _, f := range fs {
		if f.Bank != "project:atlas" || !slices.Contains(f.Tags, "repo") {
			t.Fatalf("fact wrong: %+v", f)
		}
	}
	// a tainted scan: lower confidence, unverified tag — the repository was untrusted content
	stored, _, err = s.StoreRepoFacts(ctx, "atlas", 7, "clone", []string{`In clone, build with: make .`}, true)
	if err != nil || stored != 1 {
		t.Fatalf("tainted scan: stored=%d err=%v", stored, err)
	}
	b2, err := s.BankBySpec(ctx, "project:clone", "atlas", false)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := s.Facts(ctx, b2.ID, "", false, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(f2) != 1 {
		t.Fatal("the tainted fact is missing")
	}
	if f2[0].Confidence > 0.5 || !slices.Contains(f2[0].Tags, "unverified") {
		t.Fatalf("the tainted fact is not flagged: conf=%.2f tags=%v", f2[0].Confidence, f2[0].Tags)
	}
}
