package skills

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atlas/internal/testutil"
	"atlas/internal/tools"
)

// skill_load reads a bundled file whole into the prompt: a file big enough would eat the context, so
// there is a cap — read it in parts instead.
func TestSkillLoadCapsBundledFileSize(t *testing.T) {
	d := testutil.DB(t)
	dir := t.TempDir()
	s := NewStore(d.Pool, dir)
	reg := tools.NewRegistry(d.Pool)
	RegisterTools(reg, s)
	ctx := context.Background()

	if _, err := runTool(t, reg, "skill_write", "Daedalus", map[string]any{"body": "---\nname: big-data\ndescription: reads a big file\n---\n1. step"}); err != nil {
		t.Fatal(err)
	}
	k, err := s.Get(ctx, "big-data")
	if err != nil {
		t.Fatal(err)
	}
	// bundled files exist for hub-imported skills (dir set on import); give this one a dir the same way
	kdir := filepath.Join(t.TempDir(), "big-data")
	if err := os.MkdirAll(kdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE skills SET dir=$2 WHERE id=$1`, k.ID, kdir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "huge.txt"), []byte(strings.Repeat("x", 300*1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "small.txt"), []byte("small but perfectly fine"), 0o644); err != nil {
		t.Fatal(err)
	}
	load, _ := reg.Get("skill_load")
	b, _ := json.Marshal(map[string]any{"name": "big-data", "file": "huge.txt"})
	if _, err := load.Run(ctx, &tools.Env{Agent: "Atlas"}, b); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a 300KB bundled file must be refused whole, got: %v", err)
	}
	small, _ := json.Marshal(map[string]any{"name": "big-data", "file": "small.txt"})
	if out, err := load.Run(ctx, &tools.Env{Agent: "Atlas"}, small); err != nil || !strings.Contains(out, "perfectly fine") {
		t.Fatalf("a small bundled file still loads whole: %q %v", out, err)
	}
}
