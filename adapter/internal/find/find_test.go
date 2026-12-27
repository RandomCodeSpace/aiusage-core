package find

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestWalkSymlinkRootAndCancellation(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(real, "sub", "a.jsonl")
	if err := os.WriteFile(file, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	var found []string
	if err := Walk(context.Background(), link, func(name string) bool { return name == "a.jsonl" }, func(path string, _ fs.DirEntry) {
		found = append(found, path)
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0] != filepath.Join(link, "sub", "a.jsonl") {
		t.Fatalf("found %v, want [%s]", found, filepath.Join(link, "sub", "a.jsonl"))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Walk(ctx, filepath.Join(dir, "missing"), func(string) bool { return true }, func(string, fs.DirEntry) {}); err == nil {
		t.Fatal("cancelled Walk on missing root returned nil")
	}
}

func TestSourcesAddDeduplicatesCleanPaths(t *testing.T) {
	var s Sources
	s.Add("/tmp/a/b.jsonl", "1", nil)
	s.Add("/tmp/a/./b.jsonl", "2", nil)
	if len(s.List) != 1 {
		t.Fatalf("got %d sources, want 1", len(s.List))
	}
}
