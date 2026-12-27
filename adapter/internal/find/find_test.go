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
	linkedFile := filepath.Join(real, "sub", "b.jsonl")
	if err := os.Symlink(file, linkedFile); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	// Symlinked roots are ignored, matching filepath.WalkDir.
	var found []string
	if err := Walk(context.Background(), link, func(name string) bool { return name == "a.jsonl" }, func(path string, _ fs.DirEntry) {
		found = append(found, path)
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("symlinked root found %v, want none", found)
	}
	// Symlinked regular files inside a real root are visited.
	if err := Walk(context.Background(), real, func(name string) bool { return name == "a.jsonl" || name == "b.jsonl" }, func(path string, _ fs.DirEntry) {
		found = append(found, path)
	}); err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || found[0] != file || found[1] != linkedFile {
		t.Fatalf("real root found %v, want [%s %s]", found, file, linkedFile)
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
