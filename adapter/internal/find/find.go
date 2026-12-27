// Package find locates sources: the roots a harness can use and the files
// below them. It only reads metadata.
package find

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// Sources collects the sources of one tool, each path once.
type Sources struct {
	Tool  string
	Class model.SourceClass
	List  []adapter.Source
	seen  map[string]bool
}

// Add appends a source unless its path is already known.
func (s *Sources) Add(path, label string, meta map[string]string) {
	key := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	if s.seen[key] {
		return
	}
	if s.seen == nil {
		s.seen = make(map[string]bool)
	}
	s.seen[key] = true
	s.List = append(s.List, adapter.Source{Tool: s.Tool, Class: s.Class, Path: path, Label: label, Meta: meta})
}

// Walk visits every usable file below root, in lexical order. A directory that
// cannot be read is skipped, and a missing or symlinked root has no files,
// matching filepath.WalkDir. Only a cancelled context is an error.
func Walk(ctx context.Context, root string, match func(name string) bool, visit func(path string, d fs.DirEntry)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() {
		return nil
	}
	return fs.WalkDir(os.DirFS(root), ".", func(rel string, d fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && d != nil && d.IsDir():
			return fs.SkipDir
		case err == nil && !d.IsDir() && match(d.Name()):
			full := filepath.Join(root, filepath.FromSlash(rel))
			if adapter.WalkEntryIsFile(d, full) {
				visit(full, d)
			}
		}
		return nil
	})
}

// Roots splits a comma-separated list and drops the empty parts.
func Roots(list string) (out []string) {
	for part := range strings.SplitSeq(list, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// IsFile reports whether path is a regular file or a link to one.
func IsFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// Sub returns dir/name when it is a directory, and dir otherwise.
func Sub(dir, name string) string {
	if sub := filepath.Join(dir, name); adapter.IsDir(sub) {
		return sub
	}
	return dir
}
