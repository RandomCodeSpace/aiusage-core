package claudecode

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// cacheMaxBytes limits the compressed blocks that one adapter keeps, over all
// roots. A file that does not fit is parsed again in each pass that follows a
// change. The files already in the cache stay: each pass reads all files in the
// same order, so replacing the oldest entry would empty the cache every time.
const cacheMaxBytes = 64 << 20

// parseCache keeps one compressed block for each unchanged transcript. Most of
// the parsed text repeats inside a file, so a block is far smaller than the
// records it holds. mu also guards the entries of roots and size.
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

func newParseCache() *parseCache {
	return &parseCache{roots: make(map[string]map[string]cachedFile), limit: cacheMaxBytes}
}

func (c *parseCache) root(path string) map[string]cachedFile {
	files := c.roots[path]
	if files == nil {
		files = make(map[string]cachedFile)
		c.roots[path] = files
	}
	return files
}

func (c *parseCache) drop(files map[string]cachedFile, path string) {
	c.size -= len(files[path].block)
	delete(files, path)
}

// load returns the parsed file at path if it is cached for stamp. A block that
// cannot be read is dropped and reported as absent, so the caller reads the
// transcript again.
func (c *parseCache) load(files map[string]cachedFile, path string, stamp fileStamp) (parsedFile, bool) {
	f, ok := files[path]
	if !ok || f.stamp != stamp {
		return parsedFile{}, false
	}
	p, err := unpack(f.block)
	if err != nil {
		c.drop(files, path)
		return parsedFile{}, false
	}
	p.err = f.err
	return p, true
}

// store replaces the entry of path if the new block fits.
func (c *parseCache) store(files map[string]cachedFile, path string, stamp fileStamp, p parsedFile) {
	c.drop(files, path)
	block, err := pack(p)
	if err != nil || c.size+len(block) > c.limit {
		return
	}
	files[path] = cachedFile{stamp: stamp, block: block, err: p.err}
	c.size += len(block)
}

// The packed types mirror candidate with exported fields, which gob requires.
// A new field of candidate, toolCall or turnContext must be added here too.
// gob reads a pointer to zero back as nil. That is safe for the only pointer,
// UsageEvent.CostMicroUSD: this adapter never sets it.
type (
	packedFile struct {
		Candidates []packedCandidate
		Hooks      []model.ActivityEvent
	}
	packedCandidate struct {
		Event       model.UsageEvent
		MessageID   string
		RequestID   string
		IsSidechain bool
		HasSpeed    bool
		Cost        float64
		Total       int64
		Calls       []packedCall
		Contexts    []packedContext
	}
	packedCall struct {
		ID, Fallback string
		Kind         model.ActivityKind
		Name         string
	}
	packedContext struct {
		Dim   model.TurnDimension
		Value string
	}
)

// Both are safe for concurrent use. The options are constant and valid, so the
// constructors cannot fail. A frame has a checksum, and the decoder verifies it.
var (
	blockEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	blockDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
)

// pack returns the compressed records of p, or nil if it has none.
func pack(p parsedFile) ([]byte, error) {
	if len(p.candidates) == 0 && len(p.hooks) == 0 {
		return nil, nil
	}
	f := packedFile{Candidates: make([]packedCandidate, len(p.candidates)), Hooks: p.hooks}
	for i, c := range p.candidates {
		out := packedCandidate{
			Event: c.event, MessageID: c.messageID, RequestID: c.requestID,
			IsSidechain: c.isSidechain, HasSpeed: c.hasSpeed, Cost: c.cost, Total: c.total,
		}
		for _, k := range c.calls {
			out.Calls = append(out.Calls, packedCall{ID: k.id, Fallback: k.fallback, Kind: k.kind, Name: k.name})
		}
		for _, x := range c.contexts {
			out.Contexts = append(out.Contexts, packedContext{Dim: x.dim, Value: x.value})
		}
		f.Candidates[i] = out
	}
	var raw bytes.Buffer
	if err := gob.NewEncoder(&raw).Encode(f); err != nil {
		return nil, fmt.Errorf("claude-code: encode cache block: %w", err)
	}
	// Clone drops the spare capacity, which the size limit does not count.
	return bytes.Clone(blockEncoder.EncodeAll(raw.Bytes(), nil)), nil
}

func unpack(block []byte) (parsedFile, error) {
	if len(block) == 0 {
		return parsedFile{}, nil
	}
	raw, err := blockDecoder.DecodeAll(block, nil)
	if err != nil {
		return parsedFile{}, fmt.Errorf("claude-code: decompress cache block: %w", err)
	}
	var f packedFile
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&f); err != nil {
		return parsedFile{}, fmt.Errorf("claude-code: decode cache block: %w", err)
	}
	p := parsedFile{candidates: make([]candidate, len(f.Candidates)), hooks: f.Hooks}
	for i, c := range f.Candidates {
		out := candidate{
			event: c.Event, messageID: c.MessageID, requestID: c.RequestID,
			isSidechain: c.IsSidechain, hasSpeed: c.HasSpeed, cost: c.Cost, total: c.Total,
		}
		for _, k := range c.Calls {
			out.calls = append(out.calls, toolCall{id: k.ID, fallback: k.Fallback, kind: k.Kind, name: k.Name})
		}
		for _, x := range c.Contexts {
			out.contexts = append(out.contexts, turnContext{dim: x.Dim, value: x.Value})
		}
		p.candidates[i] = out
	}
	return p, nil
}
