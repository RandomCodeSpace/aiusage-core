// Package codex reads the rollouts of the Codex CLI: JSONL files below
// CODEX_HOME (default ~/.codex). A token_count record carries the usage of one
// request, or a cumulative total from which this adapter derives it.
//
// Cached input and cache writes are subsets of input_tokens, so they are taken
// out of it and the buckets sum to the provider total.
//
// Three records are not new usage: a token_count with an unchanged cumulative
// total, one that carries only total_tokens (the context estimate after a
// compaction), and the parent history that a forked sub-agent rollout repeats.
// A compaction request has no token_count; its usage is on the compacted record.
//
// Codex 0.149 and later drops the part of an old sub-agent rollout before its
// newest compaction. Forked children can still hold copies of these requests.
// They stay uncounted: no file says that a ledger did not read the original.
package codex

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// HomeEnv names the variable that moves the Codex home. It can be a list.
const HomeEnv = "CODEX_HOME"

const (
	defaultModel = "gpt-5"
	// Codex compresses a rollout that it did not change for seven days.
	extCompressed = ".zst"
	// metaFile names the compressed file of a source whose path is the plain file.
	metaFile = "file"
	// maxWindow limits the memory that a zstd frame can ask for before its data
	// is checked.
	maxWindow = 128 << 20
)

// Limits for damaged input. Codex refuses to migrate a record above 16 MiB.
// These are variables for the tests only.
var (
	maxRecord  = 64 << 20
	maxDecoded = int64(4 << 30)
)

// Adapter reads Codex rollouts. Read-only.
type Adapter struct{}

// New returns a Codex adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolCodex }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Codex" }

// Capabilities declares unattributed activity: a token_count shares no identity
// with the tool calls of its turn.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool: model.ToolCodex, Cost: model.CostComputed, Activity: model.ActivityUnattributed,
		Reasoning: model.ReasoningReportFor(model.ToolCodex), Tier: model.TierLive,
	}
}

// Discover lists the rollouts of every home, live and archived. The path of a
// compressed rollout is that of the plain file, which wins when both exist.
func (Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	srcs := find.Sources{Tool: model.ToolCodex, Class: model.EventLevel}
	rollout := func(name string) bool {
		return strings.HasSuffix(strings.TrimSuffix(strings.ToLower(name), extCompressed), ".jsonl")
	}
	homes := find.Roots(os.Getenv(HomeEnv))
	if len(homes) == 0 {
		def := ""
		if cfg.Home != "" {
			def = filepath.Join(cfg.Home, ".codex")
		}
		if root := cfg.Root(model.ToolCodex, def); root != "" {
			homes = []string{root}
		}
	}
	for _, home := range homes {
		for _, root := range []string{find.Sub(home, "sessions"), filepath.Join(home, "archived_sessions")} {
			_ = find.Walk(ctx, root, rollout, func(path string, _ fs.DirEntry) {
				meta := map[string]string{"root": root}
				if isCompressed(path) {
					meta[metaFile] = path
					path = path[:len(path)-len(extCompressed)]
					if _, err := os.Stat(path); err == nil {
						return
					}
				}
				srcs.Add(path, "codex session "+filepath.Base(path), meta)
			})
		}
	}
	return srcs.List, nil
}

func isCompressed(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), extCompressed)
}

// sessionID is the path of the plain file below its root, without extension.
func sessionID(src adapter.Source) string {
	rel := filepath.Base(src.Path)
	if root := src.Meta["root"]; root != "" {
		if r, err := filepath.Rel(root, src.Path); err == nil {
			rel = r
		} else {
			rel = src.Path
		}
	}
	if isCompressed(rel) {
		rel = rel[:len(rel)-len(extCompressed)]
	}
	return filepath.ToSlash(strings.TrimSuffix(rel, filepath.Ext(rel)))
}

// ckptState is what a read that resumes at an offset must know. Version must
// stay the first member: see version1.
type ckptState struct {
	Version   int    `json:"version,omitempty"`
	Model     string `json:"model,omitempty"`
	HavePrev  bool   `json:"havePrev,omitempty"`
	Input     int64  `json:"input,omitempty"`
	Cached    int64  `json:"cached,omitempty"`
	Output    int64  `json:"output,omitempty"`
	Reasoning int64  `json:"reasoning,omitempty"`
	Total     int64  `json:"total,omitempty"`
	// CacheWrite is absent in an older checkpoint. The next total sets it; until
	// then a delta of cumulative totals can hold cache writes from before.
	CacheWrite int64 `json:"cacheWrite,omitempty"`
	// LastUsage tells whether the request of a compaction had a token_count.
	LastUsage []int64 `json:"last,omitempty"`
	// Inherited marks a fork that is still in the history of its parent.
	Inherited bool `json:"inherited,omitempty"`
}

// version1 starts a checkpoint from before this adapter read the inherited mark
// and the compaction records. Its file is read once more.
const version1 = `{"version":1`

// Collect reads one rollout in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged file and continues a grown one at its
// offset. Any other change, and any change of a compressed file, is a read from
// zero: the dedup keys come from the content, so known rows collapse.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	path := cmp.Or(src.Meta[metaFile], src.Path)
	if cp != nil && !strings.HasPrefix(cp.State, version1) && tail.UnchangedPath(cp, path) {
		return adapter.Observation{}, nil
	}
	return tail.Open("codex", path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		return a.collectReader(ctx, src, cp, f, fi, isCompressed(path))
	})
}

func (Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo, compressed bool) (obs adapter.Observation, err error) {
	var (
		start        int64
		replayBefore int64 // records before this offset are already in the ledger
		counted      int64 // cumulative total that a rewritten file already gave
		state        ckptState
	)
	if cp != nil {
		var old ckptState
		if json.Unmarshal([]byte(cp.State), &old) != nil {
			old = ckptState{}
		}
		switch resume := old.Version != 1 && tail.Grown(cp, fi) && !compressed && endsLine(f, cp.Offset); {
		case resume && cp.Offset > 0 && old.Version < 1:
			replayBefore = cp.Offset // rebuild the state from the consumed prefix
		case resume:
			start, state = cp.Offset, old
		case old.Version < 1:
			counted = math.MaxInt64
		default:
			counted = old.Total
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return obs, fmt.Errorf("codex: seek %s: %w", src.Path, err)
	}
	var body io.Reader = f
	limit := &io.LimitedReader{N: 1}
	if compressed {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
		if err != nil {
			return obs, fmt.Errorf("codex: open %s: %w", src.Path, err)
		}
		defer dec.Close()
		limit.R, limit.N = dec, maxDecoded
		body = limit
	}
	p := parser{
		session: sessionID(src), path: src.Path, mtime: fi.ModTime().UTC(), words: map[string]string{},
		model: state.Model, havePrev: state.HavePrev,
		prev: tokens{state.Input, state.Cached, state.Output, state.Reasoning, state.Total, state.CacheWrite},
	}
	if len(state.LastUsage) == 5 {
		copy(p.last[:], state.LastUsage)
	}
	var (
		held       []model.UsageEvent // usage that can still be the parent's
		head       time.Time          // time of the file header, set for a rewritten file
		faults     error
		drift      bool
		nonempty   bool
		inherited  = state.Inherited
		recognized = start > 0
		lines      = tail.New(body, start, maxRecord)
	)
	defer lines.Close()
	fault := func(format string, args ...any) {
		faults = errors.Join(faults, fmt.Errorf("codex: %s offset %d: "+format, append([]any{src.Path, lines.Off}, args...)...))
	}
	for lines.Next(ctx) {
		raw := lines.Raw
		if lines.Long && lines.Whole {
			nonempty = true
			fault("record of %d bytes is too long", lines.Len)
			continue
		}
		if lines.Long {
			break // a writer can still complete it
		}
		if len(raw) == 0 {
			continue
		}
		kind, ok := quickType(raw), true
		plain := kind != "" && kind != "event_msg" && !canCount(raw)
		if !plain {
			ok, kind = p.line.Parse(raw) || string(raw) == "null", p.word(&p.line, "type")
		}
		if kind == "inter_agent_communication_metadata" {
			inherited, held = false, nil // the child starts here
		}
		if lines.Torn() || !ok && !lines.Whole {
			break
		}
		nonempty = true
		switch kind {
		case "session_meta", "turn_context", "event_msg", "response_item", "compacted":
			recognized = true
		}
		if !ok && (kind == "" || kind == "event_msg" || kind == "turn_context" || canCount(raw)) {
			fault("malformed record")
		}
		if plain || !ok {
			continue // it changes nothing, damaged or not
		}
		if lines.Off == 0 && kind == "session_meta" {
			p.line.Obj("payload", &p.payload)
			p.payload.Obj("source", &p.meta)
			inherited = inherited || p.payload.Get("forked_from_id").Text() != "" && p.meta.Get("subagent") != nil
			if counted > 0 {
				head = p.line.Get("timestamp").Time()
			}
		}
		ev, isUsage, shape := p.usage(kind)
		switch {
		case shape != "":
			drift = true
			fault("%w: %s", adapter.ErrSourceFormat, shape)
		case lines.Off < replayBefore:
		case isUsage && p.prev[total] <= counted && !head.IsZero() && ev.EventTime.Equal(head) && kind == "event_msg":
			// A migrated rollout repeats old usage with the time of its header.
		case isUsage && inherited:
			held = append(held, ev)
		case isUsage:
			obs.Events = append(obs.Events, ev)
		case kind == "response_item":
			if call, ok := p.call(); ok {
				obs.Activity = append(obs.Activity, call)
			}
		}
	}
	if err = lines.Err(); err == nil && limit.N <= 0 {
		err = fmt.Errorf("decompressed rollout exceeds %d bytes", maxDecoded)
	}
	if err = cmp.Or(err, ctx.Err()); err != nil {
		return obs, fmt.Errorf("codex: read %s: %w", src.Path, err)
	}
	// No child record came, so the held usage is not known to be the parent's.
	obs.Events = append(obs.Events, held...)
	if nonempty && !recognized {
		return obs, errors.Join(faults, fmt.Errorf("codex: %s: %w: no recognized session records", src.Path, adapter.ErrSourceFormat))
	}
	if drift {
		return obs, faults
	}
	next := ckptState{
		Version: 2, Model: p.model, HavePrev: p.havePrev, Inherited: inherited,
		Input: p.prev[input], Cached: p.prev[cached], Output: p.prev[output], Reasoning: p.prev[reasoning],
		Total: p.prev[total], CacheWrite: p.prev[cacheWrite],
	}
	if p.last != (tokens{}) {
		next.LastUsage = p.last[:5]
	}
	text, _ := json.Marshal(next)
	obs.Checkpoint = tail.Checkpoint(model.ToolCodex, src.Path, fi, lines.End(), string(text))
	return obs, faults
}

// quickType returns the type of an object that has it before any nested value,
// as Codex writes it, or "". It does not read the rest, which can be large.
func quickType(raw []byte) string {
	const key = `"type":"`
	head := raw[:min(len(raw), 200)]
	i := bytes.Index(head, []byte(key))
	if i < 1 || head[0] != '{' || bytes.IndexByte(head[1:i], '{') >= 0 {
		return ""
	}
	typ, _, _ := bytes.Cut(head[i+len(key):], []byte{'"'})
	for _, known := range []string{"response_item", "event_msg", "agent_message", "item_completed", "task_started", "task_complete"} {
		if string(typ) == known {
			return known
		}
	}
	return ""
}

// canCount reports a record that can hold usage or a tool call.
func canCount(raw []byte) bool {
	return bytes.Contains(raw, []byte("token_")) || bytes.Contains(raw, []byte(`_call"`))
}

// endsLine reports whether offset is at the start of a line. A rewritten file
// can be larger than its checkpoint, and then the offset is inside a record.
func endsLine(f io.ReadSeeker, offset int64) bool {
	var b [1]byte
	if offset > 0 {
		if _, err := f.Seek(offset-1, io.SeekStart); err != nil {
			return false
		}
		_, _ = io.ReadFull(f, b[:])
	}
	return offset == 0 || b[0] == '\n'
}

// parser holds the running state of one rollout. Its objects are reused, so an
// ordinary record allocates nothing.
type parser struct {
	session, path string
	mtime         time.Time
	words         map[string]string // names by their raw text

	model    string
	prev     tokens // the last cumulative total
	havePrev bool
	last     tokens // the last counted request

	line, payload, info, meta, one, sum jscan.Object
}

// word returns a trimmed name. Rollouts repeat few names, so each is kept.
func (p *parser) word(o *jscan.Object, key string) string {
	v := o.Get(key)
	w, ok := p.words[string(v)]
	if !ok {
		w = strings.TrimSpace(v.Text())
		p.words[string(v)] = w
	}
	return w
}

// usage returns the usage that a record adds, and follows the model and the
// cumulative total. drift names usage that is not where this adapter reads it:
// a format change must not look like zero usage, and it changes no state.
func (p *parser) usage(kind string) (ev model.UsageEvent, ok bool, drift string) {
	payload := p.line.Get("payload")
	if kind == "event_msg" && quickType(payload) != "" && !canCount(payload) {
		return ev, false, ""
	}
	p.line.Obj("payload", &p.payload)
	hasInfo := p.payload.Obj("info", &p.info)
	sub, one, sum := p.word(&p.payload, "type"), p.info.Get("last_token_usage"), p.info.Get("total_token_usage")
	shaped := sub == "token_count" || one != nil || sum != nil
	switch {
	case shaped && kind != "event_msg":
		return ev, false, "token usage requires type=event_msg"
	case kind == "turn_context":
		p.model = cmp.Or(p.modelOf(&p.payload), p.model)
		return ev, false, ""
	case kind == "compacted":
		ev, ok = p.compaction()
		return ev, ok, ""
	case kind != "event_msg":
		return ev, false, ""
	case sub == "":
		return ev, false, "event_msg missing payload/type"
	case sub != "token_count" && shaped:
		return ev, false, "usage info requires payload.type=token_count"
	case sub != "token_count", !hasInfo && p.payload.Get("info").Null() && p.payload.Obj("rate_limits", &p.meta):
		return ev, false, "" // a rate-limit update carries no usage
	case !hasInfo:
		return ev, false, "token_count missing info"
	}
	hasOne, hasSum := p.info.Obj("last_token_usage", &p.one), p.info.Obj("total_token_usage", &p.sum)
	tok, bad := readTokens("last_token_usage", &p.one, one, hasOne)
	cur, badSum := readTokens("total_token_usage", &p.sum, sum, hasSum)
	if drift = cmp.Or(bad, badSum); drift == "" && !hasOne && !hasSum {
		drift = "token_count info missing usage"
	}
	if drift != "" {
		return ev, false, drift
	}
	p.model = cmp.Or(p.modelOf(&p.payload), p.modelOf(&p.info), p.model)
	if hasSum {
		if p.havePrev && cur.sameCounts(p.prev) {
			return ev, false, ""
		}
		if !hasOne {
			tok = cur
			if p.havePrev {
				tok = cur.minus(p.prev)
			}
		}
		p.prev, p.havePrev = cur, true
	}
	if ev, ok = p.event(tok, p.model); ok {
		p.last = tok
	}
	return ev, ok, ""
}

// compaction returns the usage of a compaction request, unless the last counted
// request already is this one.
func (p *parser) compaction() (ev model.UsageEvent, ok bool) {
	p.payload.Obj("latest_token_usage_record", &p.info)
	id := strings.TrimSpace(p.info.Get("response_id").Text())
	if !p.info.Obj("usage", &p.one) || id == "" {
		return ev, false
	}
	tok, _ := readTokens("", &p.one, nil, true)
	if tok.sameCounts(p.last) {
		return ev, false
	}
	ev, ok = p.event(tok, cmp.Or(p.word(&p.info, "model"), p.model))
	ev.DedupKey = "codex|response|" + id
	return ev, ok
}

// call reads a tool call, which stays unattributed: see Capabilities.
func (p *parser) call() (a model.ActivityEvent, ok bool) {
	if sub := p.word(&p.payload, "type"); sub != "function_call" && sub != "custom_tool_call" {
		return a, false
	}
	name, id := p.word(&p.payload, "name"), strings.TrimSpace(p.payload.Get("call_id").Text())
	if id = cmp.Or(id, strings.TrimSpace(p.payload.Get("id").Text())); name == "" || id == "" {
		return a, false
	}
	if ns := p.word(&p.payload, "namespace"); ns != "" {
		name = ns + "/" + name
	}
	return model.ActivityEvent{
		Tool: model.ToolCodex, Kind: model.ActivityTool, Name: name, SessionID: p.session, Model: p.model,
		EventTime: p.when(), CallsInTurn: 1, SourcePath: p.path, DedupKey: "codex|call|" + id,
	}, true
}

func (p *parser) modelOf(o *jscan.Object) string {
	m := cmp.Or(p.word(o, "model"), p.word(o, "model_name"))
	if m == "" && o.Obj("metadata", &p.meta) {
		m = p.word(&p.meta, "model")
	}
	return m
}

func (p *parser) when() time.Time {
	if t := p.line.Get("timestamp").Time(); !t.IsZero() {
		return t
	}
	return p.mtime
}

// tokens is one usage object in the provider's own terms, where cached input and
// cache writes are subsets of input.
type tokens [6]int64

const (
	input = iota
	cached
	output
	reasoning
	total
	cacheWrite
)

var aliases = [6][]string{
	{"input_tokens", "prompt_tokens", "input"},
	{"cached_input_tokens", "cache_read_input_tokens", "cached_tokens"},
	{"output_tokens", "completion_tokens", "output"},
	{"reasoning_output_tokens", "reasoning_tokens"},
	{"total_tokens"},
	{"cache_write_input_tokens"},
}

func asInt(raw json.RawMessage) (int64, bool) { return jscan.Value(raw).Loose() }

// readTokens reads the counters of o, the parsed form of raw. bad names what
// makes a value unusable. An absent value is not bad.
func readTokens(name string, o *jscan.Object, raw jscan.Value, ok bool) (t tokens, bad string) {
	if !ok {
		if raw != nil && !raw.Null() {
			bad = name + " is not a token object"
		}
		return t, bad
	}
	for i, keys := range aliases {
		found := false
		for _, k := range keys {
			if t[i], found = o.Get(k).Loose(); found {
				break
			}
		}
		if !found && bad == "" && (i == input || i == output) {
			bad = name + " missing numeric " + keys[0]
		}
	}
	return t, bad
}

// sameCounts ignores cache writes, which older checkpoints do not hold.
func (t tokens) sameCounts(o tokens) bool { return [5]int64(t[:5]) == [5]int64(o[:5]) }

func (t tokens) minus(prev tokens) tokens {
	for i := range t {
		t[i] = max(t[i]-prev[i], 0)
	}
	return t
}

// event normalizes one request into disjoint buckets. A record with only
// total_tokens is a context estimate, not usage.
func (p *parser) event(t tokens, mdl string) (model.UsageEvent, bool) {
	t = t.minus(tokens{})
	if t[input] == 0 && t[output] == 0 && t[reasoning] == 0 {
		return model.UsageEvent{}, false
	}
	t[cached] = min(t[cached], t[input])
	write := min(t[cacheWrite], t[input]-t[cached])
	t[total] = cmp.Or(t[total], t[input]+t[output])
	mdl = cmp.Or(mdl, defaultModel)
	when := p.when()

	// The key has neither path nor session: the copies of a rollout count once.
	b := append(when.AppendFormat(make([]byte, 0, 128), time.RFC3339Nano), '|')
	b = append(b, mdl...)
	for _, n := range t[:5] {
		b = strconv.AppendInt(append(b, '|'), n, 10)
	}
	hash := sha1.Sum(b)
	return model.UsageEvent{
		Tool: model.ToolCodex, Model: mdl, Provider: model.ProviderOpenAI, SessionID: p.session, EventTime: when,
		InputTokens: t[input] - t[cached] - write, OutputTokens: t[output], CacheCreationTokens: write,
		CacheReadTokens: t[cached], ReasoningTokens: t[reasoning], TotalTokens: t[total],
		SourcePath: p.path, Kind: model.KindUsage, DedupKey: string(hex.AppendEncode(append(b[:0], "codex|"...), hash[:])),
	}, true
}
