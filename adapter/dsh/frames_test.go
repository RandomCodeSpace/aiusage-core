package dsh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

func collectBytes(t *testing.T, content []byte) (adapter.Observation, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.v4.jsonl.zstd")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
}

// rawFrame stores the blocks without compression, so that a test can change one
// byte of the text and keep the frame structure and the original checksum.
func rawFrame(t *testing.T, blocks ...string) []byte {
	t.Helper()
	w, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	whole := w.EncodeAll([]byte(strings.Join(blocks, "")), nil)
	frame := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x04, 0x58} // checksum, 2 MiB window
	for i, block := range blocks {
		header := uint32(len(block)) << 3
		if i == len(blocks)-1 {
			header |= 1
		}
		frame = append(frame, byte(header), byte(header>>8), byte(header>>16))
		frame = append(frame, block...)
	}
	return append(frame, whole[len(whole)-4:]...)
}

// The adapter before this change stopped at the damaged frame, so it never read
// the later frames of that session.
func TestDamagedFrameKeepsLaterFrames(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	head := zstdFrames(t, [][]string{lines[:2]})
	middle := zstdFrames(t, [][]string{lines[2:4]})
	tail := zstdFrames(t, [][]string{lines[4:6], lines[6:]})
	good := bytes.Join([][]byte{head, middle, tail}, nil)
	var header zstd.Header
	if err := header.Decode(middle); err != nil {
		t.Fatal(err)
	}
	block := header.HeaderSize // three bytes: last flag, type, size
	for name, damage := range map[string]func([]byte){
		"checksum":                func(b []byte) { b[len(b)-1] ^= 1 },
		"signature":               func(b []byte) { b[0] ^= 1 },
		"reserved block type":     func(b []byte) { b[block] |= 6 },
		"block larger than file":  func(b []byte) { b[block+1], b[block+2] = 0xff, 0xff },
		"block ends in next part": func(b []byte) { b[block+1]++ },
	} {
		t.Run(name, func(t *testing.T) {
			bad := bytes.Clone(middle)
			damage(bad)
			obs, err := collectBytes(t, bytes.Join([][]byte{head, bad, tail}, nil))
			if err == nil || !strings.Contains(err.Error(), "partial read") || obs.Checkpoint != nil {
				t.Fatalf("damage was not reported: %+v, %v", obs.Checkpoint, err)
			}
			if len(obs.Events) != 2 || obs.Events[0].DedupKey != live030[1].key || obs.Events[1].DedupKey != live030[2].key {
				t.Fatalf("events = %+v", obs.Events)
			}
			ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			apply := func(obs adapter.Observation, events, calls int) {
				t.Helper()
				got, err := ledger.ApplyBatch(context.Background(), store.ObservationBatch{Events: obs.Events, Activity: obs.Activity, Checkpoint: obs.Checkpoint})
				if err != nil || got.Events != events || got.Activity != calls {
					t.Fatalf("apply = %+v, %v; want %d, %d", got, err, events, calls)
				}
			}
			apply(obs, 2, 0)
			repaired, err := collectBytes(t, good)
			if err != nil || repaired.Checkpoint == nil {
				t.Fatalf("repaired = %+v, %v", repaired.Checkpoint, err)
			}
			apply(repaired, 1, 1)
		})
	}
}

// Without the header frame no record has a session, a project or a version.
func TestDamagedFirstFrameReadsNothing(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	head := zstdFrames(t, [][]string{lines[:1]})
	head[len(head)-1] ^= 1
	obs, err := collectBytes(t, append(head, zstdFrames(t, [][]string{lines[1:]})...))
	if err == nil || obs.Checkpoint != nil || len(obs.Events) != 0 || len(obs.Activity) != 0 {
		t.Fatalf("observation = %+v, %v", obs, err)
	}
}

// The checksum is at the end of a frame, and a continued session is one large
// frame. The adapter before this change stored 9099 input tokens for the changed
// record, and a later repair could not correct the stored row.
func TestChangedCounterIsNotReadBeforeTheChecksum(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	head := zstdFrames(t, [][]string{lines[:2]})
	filler := strings.Repeat(" ", 100<<10) + "\n"
	records := lines[2] + "\n" + lines[3] + "\n"
	for name, blocks := range map[string][]string{
		"small frame": {records, filler},
		"large frame": append([]string{records}, strings.Split(strings.Repeat(filler, 20), "\n")...),
	} {
		t.Run(name, func(t *testing.T) {
			frame := rawFrame(t, blocks...)
			healthy, err := collectBytes(t, append(bytes.Clone(head), frame...))
			if err != nil || len(healthy.Events) != 1 || healthy.Events[0].InputTokens != 6099 {
				t.Fatalf("healthy = %+v, %v", healthy.Events, err)
			}
			frame = bytes.ReplaceAll(frame, []byte(`"inputTokens":6099`), []byte(`"inputTokens":9099`))
			changed, err := collectBytes(t, append(bytes.Clone(head), frame...))
			if err == nil || changed.Checkpoint != nil || len(changed.Events) != 0 {
				t.Fatalf("changed = %+v, %v", changed.Events, err)
			}
		})
	}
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

type endlessLine struct{}

func (endlessLine) Read(p []byte) (int, error) { return len(p), nil }

func TestReadLineBoundsTheBuffer(t *testing.T) {
	long := io.LimitReader(endlessLine{}, 4*maxLine)
	br := bufio.NewReaderSize(io.MultiReader(long, strings.NewReader("\nnext\n")), 64<<10)
	var line bytes.Buffer
	if tooLong, err := readLine(br, &line); !tooLong || err != nil {
		t.Fatalf("long line = %v, %v", tooLong, err)
	}
	if line.Cap() > 3*maxLine {
		t.Fatalf("buffer holds %d MiB", line.Cap()>>20)
	}
	if tooLong, err := readLine(br, &line); tooLong || err != nil || line.String() != "next\n" {
		t.Fatalf("next line = %q, %v, %v", line.String(), tooLong, err)
	}
}

// The checked bytes have one limit for the complete file.
func TestFrameReaderStopsAtTheDecodedLimit(t *testing.T) {
	frame := zstdFrames(t, [][]string{{strings.Repeat("x", 99)}})
	content := bytes.Repeat(frame, 3)
	r, err := newFrameReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.left = 250
	got, err := io.ReadAll(r)
	if len(got) != 200 || !errors.Is(err, errTooLarge) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
}

// A signature can lie across two search buffers.
func TestFindFrameAcrossBuffers(t *testing.T) {
	signature := binary.LittleEndian.AppendUint32(nil, 0xFD2FB528)
	for _, at := range []int{0, 1, 64<<10 - 3, 64<<10 - 1, 64 << 10, 200 << 10} {
		content := append(append(bytes.Repeat([]byte{0x28}, at), signature...), 0)
		r := &frameReader{f: bytes.NewReader(content), size: int64(len(content))}
		if got, err := r.findFrame(0); err != nil || got != int64(at) {
			t.Errorf("signature at %d found at %d, %v", at, got, err)
		}
	}
}
