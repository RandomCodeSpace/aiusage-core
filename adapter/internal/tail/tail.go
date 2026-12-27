// Package tail reads append-only record files: one newline-terminated record
// at a time, with the offset that a checkpoint may cover.
package tail

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const initBufSize = 64 << 10

var bufPool = sync.Pool{New: func() any { b := make([]byte, initBufSize); return &b }}

// Lines yields the records of one file. Raw points into a reused buffer, so a
// caller copies what it keeps. Call Close when done to return the buffer.
type Lines struct {
	Raw   []byte // the record without surrounding space
	Long  bool   // it is longer than the limit, so Raw is empty
	Off   int64  // where this record starts
	Len   int64  // its length with the newline
	Whole bool   // it ends in a newline, so a checkpoint may cover it

	r        io.Reader
	max      int
	buf      []byte
	pooled   *[]byte
	from, to int
	next     int64
	eof      bool
	err      error
}

// New reads from offset start of the file that r is positioned at. A record of
// more than max bytes is measured and skipped, not kept.
func New(r io.Reader, start int64, max int) *Lines {
	p := bufPool.Get().(*[]byte)
	return &Lines{r: r, next: start, max: max, buf: *p, pooled: p}
}

// Close returns the line buffer to the pool if it stayed at base size.
func (l *Lines) Close() {
	if l.pooled != nil && cap(l.buf) == initBufSize {
		*l.pooled = l.buf[:initBufSize]
		bufPool.Put(l.pooled)
	}
	l.pooled, l.buf = nil, nil
}

// Next moves to the next record, blank ones included. It stops at the end of
// the input, at a read error and at a cancellation: see Err.
func (l *Lines) Next(ctx context.Context) bool {
	if l.err != nil || l.buf == nil {
		return false
	}
	if err := ctx.Err(); err != nil {
		l.err = err
		return false
	}
	l.Off, l.Len, l.Whole = l.next, 0, false
	emptyReads := 0
	for seen := 0; ; {
		if i := bytes.IndexByte(l.buf[l.from+seen:l.to], '\n'); i >= 0 {
			l.Whole = true
			l.take(seen + i + 1)
			l.next += l.Len
			return true
		}
		if seen = l.to - l.from; seen > l.max || l.Len > 0 {
			l.Len += int64(seen) // too long: drop what is buffered, keep the count
			l.from, l.to, seen = 0, 0, 0
		}
		if l.eof {
			long := l.Len > 0
			l.take(seen)
			return long || seen > 0
		}
		if err := ctx.Err(); err != nil {
			l.err = err
			return false
		}
		if l.from > 0 {
			l.from, l.to = 0, copy(l.buf, l.buf[l.from:l.to])
		}
		if l.to == len(l.buf) {
			grown := make([]byte, len(l.buf)*2)
			copy(grown, l.buf)
			l.buf = grown
		}
		n, err := l.r.Read(l.buf[l.to:])
		l.to += n
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads >= 100 {
				l.err = io.ErrNoProgress
				return false
			}
			continue
		}
		emptyReads = 0
		if l.eof = err == io.EOF; err != nil && !l.eof {
			l.err = err
			return false
		}
	}
}

func (l *Lines) take(n int) {
	l.Len += int64(n)
	if l.Raw, l.Long = nil, l.Len > int64(l.max); !l.Long {
		l.Raw = bytes.TrimSpace(l.buf[l.from : l.from+n])
	}
	l.from += n
}

// Err returns the read error or the cancellation that stopped Next.
func (l *Lines) Err() error { return l.err }

// End is the offset after the last whole record, which is what a checkpoint
// stores.
func (l *Lines) End() int64 { return l.next }

// Torn reports a last record that its writer has not finished.
func (l *Lines) Torn() bool { return !l.Whole && !jscan.Valid(l.Raw) }

// Open hands an opened source and its stamp to read. The stamp is taken before
// the read, so an append during it is seen again by the next pass.
func Open(tool, path string, read func(io.ReadSeeker, os.FileInfo) (adapter.Observation, error)) (adapter.Observation, error) {
	f, err := os.Open(path) // read-only; no lock, no write, no rotation
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: open %s: %w", tool, path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: stat %s: %w", tool, path, err)
	}
	return read(f, fi)
}

// Unchanged reports whether the file still has the stamp of the checkpoint.
func Unchanged(cp *model.SourceCheckpoint, fi os.FileInfo) bool {
	return cp != nil && cp.Size == fi.Size() && cp.MTimeNS == fi.ModTime().UnixNano()
}

// UnchangedPath stats path before opening and reports whether it matches cp.
func UnchangedPath(cp *model.SourceCheckpoint, path string) bool {
	if cp == nil {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && Unchanged(cp, fi)
}

// Grown reports whether the file only grew since the checkpoint, so that a
// read can continue at its offset.
func Grown(cp *model.SourceCheckpoint, fi os.FileInfo) bool {
	return cp != nil && fi.Size() > cp.Size && cp.Offset >= 0 && cp.Offset <= cp.Size
}

// Checkpoint is the new state of a source that was read up to offset.
func Checkpoint(tool, path string, fi os.FileInfo, offset int64, state string) *model.SourceCheckpoint {
	return &model.SourceCheckpoint{Tool: tool, SourcePath: path,
		Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano(), Offset: offset, State: state}
}
