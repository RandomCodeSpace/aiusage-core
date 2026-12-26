package dsh

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	// maxWindow is the largest zstd window that DSH itself can read: the default
	// limit of its decoder. The window is allocated before any data is checked,
	// so a damaged header of a few bytes could otherwise ask for 512 MiB.
	maxWindow = 128 << 20
	// maxLine bounds the memory for one record. A longer line is skipped.
	maxLine = 64 << 20
	// maxBuffered is the part of a frame that is checked and read in one pass.
	maxBuffered = 1 << 20
)

var errDamagedFrame = errors.New("damaged zstd frame")

// frameReader joins the zstd frames of a transcript. It checks each complete
// frame before it returns any of its bytes, because a changed counter in a large
// frame is otherwise read before the checksum at the end of the frame.
//
// DSH appends one frame for each batch of complete lines. A damaged frame is
// therefore skipped, and the later frames are still read. The reader reports the
// damage at the end instead of io.EOF. Without the first frame there is no
// session header, so then nothing is read.
type frameReader struct {
	f    io.ReaderAt
	size int64
	pos  int64
	left int64 // decompressed bytes that may still be checked
	dec  *zstd.Decoder
	cur  io.Reader
	err  error // the first damage
}

func newFrameReader(f io.ReaderAt, size int64) (*frameReader, error) {
	// Concurrency 1: a decoder that spawns goroutines per frame would make a
	// per-cycle scan of many sessions unbounded in threads for no gain here.
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
	if err != nil {
		return nil, err
	}
	return &frameReader{f: f, size: size, left: maxDecoded, dec: dec}, nil
}

func (r *frameReader) Close() { r.dec.Close() }

func (r *frameReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			if err := r.next(); err != nil {
				return 0, err
			}
		}
		n, err := r.cur.Read(p)
		if err != nil {
			r.cur = nil
			if !errors.Is(err, io.EOF) {
				r.damage(err)
			}
		}
		if n > 0 {
			return n, nil
		}
	}
}

func (r *frameReader) damage(err error) {
	if r.err == nil {
		r.err = err
	}
}

// next makes the next good frame the current one.
func (r *frameReader) next() error {
	skipped := false
	for r.pos < r.size {
		start := r.pos
		end, err := r.frameEnd(start)
		if err == nil {
			if err = r.check(start, end); err == nil {
				r.pos = end
				if skipped {
					// Do not join a line across the gap.
					r.cur = io.MultiReader(strings.NewReader("\n"), r.cur)
				}
				return nil
			}
		}
		if errors.Is(err, errTooLarge) {
			r.pos = r.size
			r.damage(err)
			break
		}
		later, findErr := r.findFrame(start + 1)
		if findErr != nil {
			return findErr
		}
		if later == r.size && errors.Is(err, io.ErrUnexpectedEOF) {
			// The last frame is still being written. Its complete lines are good.
			r.pos = r.size
			if err := r.dec.Reset(io.NewSectionReader(r.f, start, r.size-start)); err != nil {
				r.damage(err)
				break
			}
			r.cur = &boundedReader{r: r.dec, left: r.left}
			return nil
		}
		r.damage(err)
		if start == 0 {
			r.pos = r.size
			break
		}
		r.pos, skipped = later, true
	}
	if r.err != nil {
		return r.err
	}
	return io.EOF
}

// check decodes the frame completely, and then makes it the current one.
func (r *frameReader) check(start, end int64) error {
	if err := r.dec.Reset(io.NewSectionReader(r.f, start, end-start)); err != nil {
		return err
	}
	var head bytes.Buffer
	n, err := io.CopyN(&head, r.dec, min(maxBuffered, r.left+1))
	whole := errors.Is(err, io.EOF)
	if err == nil {
		var more int64
		more, err = io.CopyN(io.Discard, r.dec, r.left+1-n)
		n += more
	}
	if n > r.left {
		return errTooLarge
	}
	r.left -= n
	if !errors.Is(err, io.EOF) {
		return errors.Join(errDamagedFrame, err)
	}
	if whole {
		r.cur = &head
		return nil
	}
	r.cur = r.dec
	return r.dec.Reset(io.NewSectionReader(r.f, start, end-start))
}

// frameEnd walks the block headers of the frame at pos. It returns
// io.ErrUnexpectedEOF when the file ends inside the frame.
func (r *frameReader) frameEnd(pos int64) (int64, error) {
	var buf [zstd.HeaderMaxSize]byte
	n, err := r.f.ReadAt(buf[:min(int64(len(buf)), r.size-pos)], pos)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	var h zstd.Header
	if err := h.Decode(buf[:n]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, err
		}
		return 0, errors.Join(errDamagedFrame, err)
	}
	pos += int64(h.HeaderSize)
	if h.Skippable {
		pos += int64(h.SkippableSize)
	}
	for last := h.Skippable; !last; {
		if pos+3 > r.size {
			return 0, io.ErrUnexpectedEOF
		}
		if _, err := r.f.ReadAt(buf[:3], pos); err != nil {
			return 0, err
		}
		block := int64(buf[0]) | int64(buf[1])<<8 | int64(buf[2])<<16
		size := block >> 3
		switch block >> 1 & 3 {
		case 1: // one byte, repeated size times
			size = 1
		case 3:
			return 0, errDamagedFrame
		}
		pos += 3 + size
		last = block&1 == 1
	}
	if h.HasCheckSum {
		pos += 4
	}
	if pos > r.size {
		return 0, io.ErrUnexpectedEOF
	}
	return pos, nil
}

// findFrame returns the position of the next frame signature, or the file size.
func (r *frameReader) findFrame(pos int64) (int64, error) {
	signature := []byte{0x28, 0xB5, 0x2F, 0xFD}
	buf := make([]byte, 64<<10)
	for pos < r.size {
		n, err := r.f.ReadAt(buf, pos)
		if i := bytes.Index(buf[:n], signature); i >= 0 {
			return pos + int64(i), nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if n < len(buf) {
			break
		}
		pos += int64(n - len(signature) + 1)
	}
	return r.size, nil
}

// readLine reads one line into line. It drops a line that is longer than maxLine
// and reports it, so that the later records are still read.
func readLine(br *bufio.Reader, line *bytes.Buffer) (tooLong bool, err error) {
	line.Reset()
	for {
		part, err := br.ReadSlice('\n')
		if tooLong = tooLong || line.Len()+len(part) > maxLine; tooLong {
			line.Reset()
		} else {
			line.Write(part)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return tooLong, err
		}
	}
}
