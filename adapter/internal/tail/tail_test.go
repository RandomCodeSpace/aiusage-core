package tail

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// old is the ReadSlice loop that codex and kimicode carry today.
func old(r *bufio.Reader, max int) (raw []byte, length int64, err error) {
	for {
		part, err := r.ReadSlice('\n')
		length += int64(len(part))
		if length <= int64(max) {
			raw = append(raw, part...)
		} else {
			raw = nil
		}
		if err != bufio.ErrBufferFull {
			return raw, length, err
		}
	}
}

func TestSameRecordsAsBufio(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for round := range 400 {
		var b strings.Builder
		for range rnd.Intn(12) {
			b.WriteString(strings.Repeat("x", []int{0, 1, 10, 65535, 65536, 65537, 90000, 200000, 400000}[rnd.Intn(9)]))
			if rnd.Intn(9) > 0 {
				b.WriteByte('\n')
			}
		}
		in, max := b.String(), []int{100, 70000, 1 << 20}[rnd.Intn(3)]
		var src io.Reader = strings.NewReader(in)
		if round%3 == 0 {
			src = iotest.HalfReader(src)
		}
		if round%5 == 0 {
			src = iotest.DataErrReader(src)
		}
		l, br, off := New(src, 7, max), bufio.NewReaderSize(strings.NewReader(in), 64<<10), int64(7)
		for {
			raw, n, err := old(br, max)
			if n == 0 {
				if l.Next(context.Background()) {
					t.Fatalf("round %d: extra record %d", round, l.Len)
				}
				break
			}
			if !l.Next(context.Background()) {
				t.Fatalf("round %d: missing record", round)
			}
			if l.Len != n || l.Off != off || l.Whole != (err == nil) || (n > int64(max)) != l.Long || !bytes.Equal(l.Raw, bytes.TrimSpace(raw)) {
				t.Fatalf("round %d: len %d want %d, off %d want %d, whole %v, raw %d want %d", round, l.Len, n, l.Off, off, l.Whole, len(l.Raw), len(raw))
			}
			if err == nil {
				off += n
			}
			if l.End() != off {
				t.Fatalf("end %d want %d", l.End(), off)
			}
		}
		if l.Err() != nil {
			t.Fatal(l.Err())
		}
		l.Close()
	}
}

type zeroReader struct{}

func (zeroReader) Read([]byte) (int, error) { return 0, nil }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestEdgeCases(t *testing.T) {
	// Bug 12: Next after Close and zero-progress reader terminate cleanly.
	l := New(strings.NewReader("hello\n"), 0, 1024)
	l.Close()
	if l.Next(context.Background()) {
		t.Fatal("Next after Close returned true")
	}

	lz := New(zeroReader{}, 0, 1024)
	defer lz.Close()
	if lz.Next(context.Background()) || !errors.Is(lz.Err(), io.ErrNoProgress) {
		t.Fatalf("zeroReader: err=%v, want ErrNoProgress", lz.Err())
	}

	// Bug 13: second Next preserves previous error.
	wantErr := errors.New("boom")
	le := New(errReader{wantErr}, 0, 1024)
	defer le.Close()
	if le.Next(context.Background()) || !errors.Is(le.Err(), wantErr) {
		t.Fatalf("first Next err=%v", le.Err())
	}
	if le.Next(context.Background()) || !errors.Is(le.Err(), wantErr) {
		t.Fatalf("second Next overwrote err=%v", le.Err())
	}

	// Bug 14: Grown rejects corrupted cp.Offset > cp.Size.
	p := filepath.Join(t.TempDir(), "f.jsonl")
	if err := os.WriteFile(p, make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if Grown(&model.SourceCheckpoint{Size: 100, Offset: 150}, fi) {
		t.Fatal("Grown accepted cp.Offset > cp.Size")
	}
	if !Grown(&model.SourceCheckpoint{Size: 100, Offset: 100}, fi) {
		t.Fatal("Grown rejected valid growth")
	}
}
