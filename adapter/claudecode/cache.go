package claudecode

import (
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// cacheMaxBytes limits the blocks of one adapter, over all roots. A file that
// does not fit is parsed again in each changed pass. The others stay: a pass
// reads the files in a fixed order, so to replace the oldest would empty it.
const cacheMaxBytes = 64 << 20

// parseCache keeps one compressed block for each unchanged transcript. mu guards
// everything. The zero value keeps nothing.
type parseCache struct {
	mu    sync.Mutex
	roots map[string]map[string]cachedFile
	size  int // bytes of all blocks
	limit int
}

type cachedFile struct {
	stamp fileStamp
	block []byte
	err   error // the malformed records that the complete read reported
}

// parsedFile holds the records of one transcript before they are joined, so that
// a message in two files is still one turn.
type parsedFile struct {
	candidates []candidate
	hooks      []model.ActivityEvent
	err        error
}

func newParseCache() *parseCache {
	return &parseCache{roots: make(map[string]map[string]cachedFile), limit: cacheMaxBytes}
}

// root returns the entries of one root, without those of deleted files.
func (c *parseCache) root(path string, files []transcript) map[string]cachedFile {
	if c.roots == nil {
		return map[string]cachedFile{}
	}
	if c.roots[path] == nil {
		c.roots[path] = map[string]cachedFile{}
	}
	gone := maps.Clone(c.roots[path])
	for _, f := range files {
		delete(gone, f.path)
	}
	for file := range gone {
		c.drop(c.roots[path], file)
	}
	return c.roots[path]
}

func (c *parseCache) drop(files map[string]cachedFile, path string) {
	c.size -= len(files[path].block)
	delete(files, path)
}

// load returns the parsed file at path if it is cached for stamp. The caller
// reads the transcript again when its block is damaged.
func (c *parseCache) load(files map[string]cachedFile, path string, stamp fileStamp) (parsedFile, bool) {
	f, ok := files[path]
	if !ok || f.stamp != stamp {
		return parsedFile{}, false
	}
	p, err := unpack(f.block)
	p.err = f.err
	return p, err == nil
}

// store replaces the entry of path if the new block fits.
func (c *parseCache) store(files map[string]cachedFile, path string, stamp fileStamp, p parsedFile) {
	c.drop(files, path)
	if c.size >= c.limit {
		return
	}
	if block, err := pack(p); err == nil && c.size+len(block) <= c.limit {
		files[path] = cachedFile{stamp: stamp, block: block, err: p.err}
		c.size += len(block)
	}
}

// Both are safe for concurrent use. The options are constant and valid, so the
// constructors cannot fail. A frame has a checksum, and the decoder verifies it.
var (
	blockEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	blockDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	scratch         = sync.Pool{New: func() any { return new([]byte) }}
)

func pack(p parsedFile) ([]byte, error) {
	buf := scratch.Get().(*[]byte)
	defer scratch.Put(buf)
	c := codec{raw: (*buf)[:0], index: map[string]int64{}}
	c.file(&p)
	*buf = c.raw
	block := blockEncoder.EncodeAll(c.raw, nil)
	return append(make([]byte, 0, len(block)), block...), nil // the limit counts no spare capacity
}

func unpack(block []byte) (p parsedFile, err error) {
	buf := scratch.Get().(*[]byte)
	defer scratch.Put(buf)
	raw, err := blockDecoder.DecodeAll(block, (*buf)[:0])
	if err != nil {
		return p, err
	}
	*buf = raw
	c := codec{raw: raw, text: string(raw), reads: true}
	if c.file(&p); c.bad || c.pos != len(raw) {
		return parsedFile{}, errors.New("claude-code: damaged cache block")
	}
	return p, nil
}

// codec writes a block, or reads one. The same walk over the fields does both,
// so the directions cannot differ. A block has each string once, and then its
// number. A string that is read shares the memory of the block.
type codec struct {
	raw   []byte
	reads bool

	index map[string]int64 // number of each string that was written

	text string // raw, as the memory of the strings
	pos  int
	seen []string // the strings that were read, by number
	bad  bool
}

func (c *codec) num(n *int64) {
	if !c.reads {
		c.raw = binary.AppendVarint(c.raw, *n)
		return
	}
	v, size := binary.Varint(c.raw[c.pos:])
	if size <= 0 {
		c.bad, c.pos, v, size = true, len(c.raw), 0, 0
	}
	*n, c.pos = v, c.pos+size
}

func (c *codec) nums(all ...*int64) {
	for _, n := range all {
		c.num(n)
	}
}

func (c *codec) strs(all ...*string) {
	for _, s := range all {
		id, known := c.index[*s]
		if !known {
			id = int64(len(c.index))
		}
		c.num(&id)
		if c.reads {
			known = id >= 0 && id < int64(len(c.seen))
		}
		switch {
		case known && c.reads:
			*s = c.seen[id]
		case known:
		case c.reads:
			if size := c.count(); !c.bad {
				*s = c.text[c.pos : c.pos+size]
				c.pos += size
				c.seen = append(c.seen, *s)
			}
		default:
			c.index[*s] = id
			c.raw = append(binary.AppendVarint(c.raw, int64(len(*s))), *s...)
		}
	}
}

// count reads a length. Every counted item needs a byte or more.
func (c *codec) count() int {
	var n int64
	if c.num(&n); n < 0 || n > int64(len(c.raw)-c.pos) {
		c.bad, n = true, 0
	}
	return int(n)
}

func (c *codec) flag(b *bool) {
	n := int64(0)
	if *b {
		n = 1
	}
	c.num(&n)
	*b = n == 1
}

func (c *codec) time(t *time.Time) {
	sec, ns := t.Unix(), int64(t.Nanosecond())
	c.nums(&sec, &ns)
	*t = time.Unix(sec, ns).UTC()
}

func list[T any](c *codec, s *[]T, item func(*T)) {
	if c.reads {
		if n := c.count(); n > 0 {
			*s = make([]T, n)
		}
	} else {
		c.raw = binary.AppendVarint(c.raw, int64(len(*s)))
	}
	for i := range *s {
		item(&(*s)[i])
	}
}

func (c *codec) file(p *parsedFile) {
	list(c, &p.candidates, func(r *candidate) {
		c.event(&r.event)
		c.strs(&r.messageID, &r.requestID)
		c.flag(&r.isSidechain)
		c.flag(&r.hasSpeed)
		cost := int64(math.Float64bits(r.cost))
		c.nums(&cost, &r.total)
		r.cost = math.Float64frombits(uint64(cost))
		list(c, &r.calls, func(k *toolCall) { c.strs(&k.id, &k.fallback, (*string)(&k.kind), &k.name) })
		list(c, &r.contexts, func(x *turnContext) { c.strs((*string)(&x.dim), &x.value) })
	})
	list(c, &p.hooks, func(a *model.ActivityEvent) {
		c.strs(&a.Tool, (*string)(&a.Kind), &a.Name, &a.SessionID, &a.Project, &a.Model, &a.UsageDedupKey,
			&a.MessageID, &a.RequestID, &a.SourcePath, &a.DedupKey)
		seq, calls := int64(a.TurnSeq), int64(a.CallsInTurn)
		c.nums(&a.ID, &seq, &calls)
		a.TurnSeq, a.CallsInTurn = int(seq), int(calls)
		c.time(&a.EventTime)
		c.time(&a.ObservedTime)
	})
}

func (c *codec) event(e *model.UsageEvent) {
	c.strs(&e.Tool, &e.Model, &e.Provider, &e.ServiceTier, &e.SessionID, &e.Project, &e.PriceSource, &e.RequestID,
		&e.MessageID, &e.SourcePath, &e.DedupKey, (*string)(&e.Kind), &e.Raw)
	c.nums(&e.ID, &e.InputTokens, &e.OutputTokens, &e.CacheCreationTokens, &e.CacheReadTokens, &e.ReasoningTokens,
		&e.TotalTokens, &e.CacheTTL.Ephemeral5m, &e.CacheTTL.Ephemeral1h)
	c.time(&e.EventTime)
	c.time(&e.ObservedTime)
	priced := e.CostMicroUSD != nil
	if c.flag(&priced); priced {
		if c.reads {
			e.CostMicroUSD = new(int64)
		}
		c.num(e.CostMicroUSD)
	}
}
