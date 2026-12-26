package dsh

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

func collectBytes(t *testing.T, content []byte) (adapter.Observation, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.v4.jsonl.zstd")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
}

func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// This header asks for a window of 512 MiB. The adapter before this change
// allocated it for a file of ten bytes.
func TestDamagedWindowSizeIsNotAllocated(t *testing.T) {
	used := allocated(func() {
		if obs, err := collectBytes(t, []byte{0x28, 0xB5, 0x2F, 0xFD, 0x00, 0x98, 0x09, 0, 0, 'x'}); err == nil || obs.Checkpoint != nil {
			t.Fatalf("observation = %+v, %v", obs, err)
		}
	})
	if used > 16<<20 {
		t.Fatalf("allocated %d MiB", used>>20)
	}
}

// A small file can hold one very long line. It is skipped, and the next record is
// still read.
func TestOversizedLineIsSkipped(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	huge := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x00, 0x58}
	const block = 128 << 10
	for size := 0; size <= maxLine; size += block {
		header := uint32(block)<<3 | 1<<1 // one byte, repeated
		huge = append(huge, byte(header), byte(header>>8), byte(header>>16), 'x')
	}
	huge = append(huge, 1<<3|1, 0, 0, '\n')
	content := bytes.Join([][]byte{zstdFrames(t, [][]string{lines[:2]}), huge, zstdFrames(t, [][]string{lines[2:]})}, nil)
	obs, err := collectBytes(t, content)
	if err == nil || !strings.Contains(err.Error(), "skipped 1 unparseable") || len(obs.Events) != 3 || obs.Checkpoint == nil {
		t.Fatalf("observation = %d events, %+v, %v", len(obs.Events), obs.Checkpoint, err)
	}
}
