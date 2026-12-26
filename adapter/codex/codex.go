// Package codex implements an event-level adapter for the Codex CLI. Codex
// records usage in JSONL session transcripts under CODEX_HOME (default
// ~/.codex). Each `token_count` event carries either a per-turn delta
// (info.last_token_usage) or a cumulative running total (info.total_token_usage);
// we prefer the per-turn delta and otherwise derive deltas with a saturating
// subtraction against a per-file running previous total.
//
// Token accounting follows OpenAI semantics: cached tokens are a SUBSET of
// input tokens, so we map Input = input-cached and CacheRead = cached so the
// components sum to the provider total without double counting. Cache writes are
// a subset of input too and map to CacheCreation.
//
// Three records are not new usage: a token_count with an unchanged cumulative
// total, one that carries only total_tokens (the context estimate after a
// compaction), and the parent history that a forked sub-agent rollout repeats.
// A compaction request has no token_count; its usage is on the compacted record.
//
// Codex 0.149 and later migrates old sub-agent rollouts and drops the part before
// the newest compaction. Forked children can still hold copies of these requests.
// They stay uncounted: no file says that a ledger did not read the original.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/klauspost/compress/zstd"
)

const (
	defaultModel = "gpt-5"
	dirSessions  = "sessions"
	dirArchived  = "archived_sessions"
	extRollout   = ".jsonl"
	// Codex compresses a rollout that it did not change for seven days.
	extCompressed = ".zst"
)

// Limits for damaged input. Codex refuses to migrate a record above 16 MiB. These
// are variables for the tests only.
var (
	maxRecord  = 64 << 20
	maxDecoded = int64(4 << 30)
)

// metaFile names the compressed file of a source whose path is the plain file.
const metaFile = "file"

// maxWindow limits the memory that a zstd frame can ask for before its data is
// checked. It is the default limit of the zstd library.
const maxWindow = 128 << 20

// HomeEnv names the environment variable that moves the Codex home, and with it
// every session transcript this adapter reads. Exported for the same reason
// claudecode.ConfigDirEnv is: what gets collected is decided here, not by the
// defaults, and a supervised install must account for that.
const HomeEnv = "CODEX_HOME"

// Adapter reads Codex CLI session transcripts. Read-only.
type Adapter struct{}

// New returns a Codex adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolCodex }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Codex" }

// Capabilities declares what this project can say about Codex.
//
// Cost is COMPUTED: nothing here calls SetCost. Activity is RECORDED BUT
// UNATTRIBUTED, and that is a property of the source rather than an omission:
// its token_count records share no identity with its function_call /
// custom_tool_call records (zero of 261,938 local token_count records carry a
// turn_id, while every call does), so parseCallLine leaves UsageDedupKey empty
// rather than making a positional guess.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool:      model.ToolCodex,
		Cost:      model.CostComputed,
		Activity:  model.ActivityUnattributed,
		Reasoning: model.ReasoningReportFor(model.ToolCodex),
		Tier:      model.TierLive,
	}
}

// homes returns the configured Codex home directories. CODEX_HOME may be a
// comma-separated list; otherwise the discovery root (override or ~/.codex).
func (a Adapter) homes(cfg adapter.DiscoverConfig) []string {
	if env := strings.TrimSpace(os.Getenv(HomeEnv)); env != "" {
		var out []string
		for _, p := range strings.Split(env, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	def := ""
	if cfg.Home != "" {
		def = filepath.Join(cfg.Home, ".codex")
	}
	return []string{cfg.Root(model.ToolCodex, def)}
}

// Discover locates *.jsonl and *.jsonl.zst session files. For each home it scans <home>/sessions
// (or <home> itself if no sessions dir) plus <home>/archived_sessions if
// present. The Source.Meta["root"] records the sessions root so Collect can
// compute the session id as a path relative to it.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	seen := make(map[string]struct{})
	var srcs []adapter.Source

	for _, home := range a.homes(cfg) {
		if home == "" {
			continue
		}
		// Primary root: <home>/sessions if it is a dir, else <home>.
		root := filepath.Join(home, dirSessions)
		if !adapter.IsDir(root) {
			root = home
		}
		a.scanRoot(ctx, root, seen, &srcs)

		// Durability enhancement: also read archived sessions if present.
		archived := filepath.Join(home, dirArchived)
		if adapter.IsDir(archived) {
			a.scanRoot(ctx, archived, seen, &srcs)
		}
	}
	return srcs, nil
}

// scanRoot recursively collects session files under root, tagging each Source
// with the root for relative-session computation. A compressed file is skipped
// while its plain sibling exists. Its source has the path of the plain file: the
// path is the key of the checkpoint, and Codex compresses each old rollout. The
// checkpoint tells which requests are known when Codex also gave them a new time
// (see isMigrated).
func (a Adapter) scanRoot(ctx context.Context, root string, seen map[string]struct{}, srcs *[]adapter.Source) {
	if !adapter.IsDir(root) {
		return
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// Skip unreadable entries; never fail the whole walk.
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name := strings.ToLower(d.Name())
		plain, compressed := strings.CutSuffix(name, extCompressed)
		if d.IsDir() || !strings.HasSuffix(plain, extRollout) {
			return nil
		}
		if !adapter.WalkEntryIsFile(d, path) {
			return nil
		}
		meta := map[string]string{"root": root}
		if compressed {
			meta[metaFile] = path
			path = path[:len(path)-len(extCompressed)]
			if _, err := os.Stat(path); err == nil {
				return nil
			}
		}
		if _, dup := seen[path]; dup {
			return nil
		}
		seen[path] = struct{}{}
		*srcs = append(*srcs, adapter.Source{
			Tool:  model.ToolCodex,
			Class: model.EventLevel,
			Path:  path,
			Label: "codex session " + filepath.Base(path),
			Meta:  meta,
		})
		return nil
	})
}

// lineMarkers fast-skip lines that can neither carry usage nor set the model:
// only token_count payloads and turn_context lines matter to this adapter.
// Unquoted so whitespace-padded type strings (" token_count ") still match.
var (
	// Marks the first own turn of a forked sub-agent.
	markerAgentStart = []byte(`inter_agent_communication_metadata`)
	// Also catches last/total_token_usage when a discriminator was renamed.
	markerToken       = []byte(`token_`)
	markerTurnContext = []byte(`turn_context`)
	markerEventMsg    = []byte(`event_msg`)
	// The two tool-call payload shapes. Their *_output counterparts contain the
	// same substrings and so pass this gate too; the payload type check in
	// parseCallLine rejects them, which is the cheap-probe/exact-check split the
	// other markers already use.
	markerFunctionCall = []byte(`function_call`)
	markerCustomCall   = []byte(`custom_tool_call`)
)

// lineIsInteresting reports whether a raw line can carry anything this adapter
// reads: token counts, the model carry-forward, or a tool call.
func lineIsInteresting(raw []byte) bool {
	return bytes.Contains(raw, markerToken) ||
		bytes.Contains(raw, markerTurnContext) ||
		bytes.Contains(raw, markerFunctionCall) ||
		bytes.Contains(raw, markerCustomCall)
}

// ckptState is the per-file parse state persisted in the checkpoint. The
// cumulative baseline (Prev/HavePrev) is what makes tail reads correct: a
// naive tail read would count the first cumulative total_token_usage record
// after the offset IN FULL instead of as a delta. Model is the turn_context
// carry-forward, which a tail read would otherwise miss.
type ckptState struct {
	// Version 1 has no LastUsage, CacheWrite and Inherited, and its reader did not
	// know the usage of compactions.
	Version   int    `json:"version,omitempty"`
	Model     string `json:"model,omitempty"`
	HavePrev  bool   `json:"havePrev,omitempty"`
	Input     int64  `json:"input,omitempty"`
	Cached    int64  `json:"cached,omitempty"`
	Output    int64  `json:"output,omitempty"`
	Reasoning int64  `json:"reasoning,omitempty"`
	Total     int64  `json:"total,omitempty"`
	// CacheWrite is a part of the cumulative baseline.
	CacheWrite int64 `json:"cacheWrite,omitempty"`
	// LastUsage is the usage of the last counted token_count record.
	LastUsage []int64 `json:"last,omitempty"`
	// Inherited is true while a forked sub-agent rollout repeats its parent.
	Inherited bool `json:"inherited,omitempty"`
}

// isVersion1 reports whether version 1 wrote the state. Version is the first field.
func isVersion1(state string) bool {
	return strings.HasPrefix(state, `{"version":1,`) || state == `{"version":1}`
}

// Collect reads one JSONL session file in full and returns its usage events.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental reads only what is new since cp: an unchanged size+mtime
// skips the file entirely; growth tail-reads from the stored offset with the
// persisted cumulative baseline; any shrink or same-size rewrite re-reads from
// zero (re-derived dedup keys collapse in the store). A nil cp is a full read.
// A changed compressed file is always read from zero.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	path := src.Path
	if file := src.Meta[metaFile]; file != "" {
		path = file
	}
	f, err := os.Open(path) // read-only
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("codex: open %s: %w", path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("codex: stat %s: %w", src.Path, err)
	}
	return a.collectReader(ctx, src, cp, f, fi, isCompressed(path))
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo, compressed bool) (adapter.Observation, error) {
	size := fi.Size()
	mtimeNS := fi.ModTime().UnixNano()

	var (
		start        int64
		replayBefore int64
		state        ckptState
		// counted is the cumulative total that this file gave before it was
		// written again. See isMigrated.
		counted int64
	)
	if cp != nil {
		// Most files do not change, so this check does not decode the state.
		if cp.Size == size && cp.MTimeNS == mtimeNS && !isVersion1(cp.State) {
			return adapter.Observation{}, nil // unchanged: skip, keep stored checkpoint
		}
		var old ckptState
		if json.Unmarshal([]byte(cp.State), &old) != nil && cp.State != "" {
			old = ckptState{} // unknown history: replay it like the oldest state
		}
		// Tail-read only on pure growth. A shrink or same-size change means
		// unknown history: restart from zero with a fresh baseline.
		// A version 1 file is read once more: the keys of its known rows are the
		// same, and the read adds the usage that version 1 did not find.
		if old.Version != 1 && size > cp.Size && cp.Offset >= 0 && cp.Offset <= size && !compressed && endsLine(f, cp.Offset) {
			start, state = cp.Offset, old
		} else {
			counted = old.Total
			if old.Version < 1 {
				// v0.1.0 stored no total, but it read the file to the end.
				counted = math.MaxInt64
			}
		}
	}
	if start > 0 && state.Version < 1 {
		// v0.1.0 did not retain totals from mixed last+total records. Rebuild
		// the baseline from the old prefix without emitting its usage again:
		// normalized counters are part of the dedup key, so replay could add
		// a second event for history already stored with the old calculation.
		replayBefore = start
		start, state = 0, ckptState{}
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return adapter.Observation{}, fmt.Errorf("codex: seek %s: %w", src.Path, err)
		}
	}

	var input io.Reader = f
	limit := &io.LimitedReader{N: 1}
	if compressed {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
		if err != nil {
			return adapter.Observation{}, fmt.Errorf("codex: open %s: %w", src.Path, err)
		}
		defer dec.Close()
		limit.R, limit.N = dec, maxDecoded
		input = limit
	}

	mtime := fi.ModTime().UTC()
	session := a.sessionID(src)

	var (
		events    []model.UsageEvent
		activity  []model.ActivityEvent
		curModel  = state.Model
		prevTotal = rawTokens{
			input: state.Input, cached: state.Cached, output: state.Output,
			reasoning: state.Reasoning, total: state.Total, cacheWrite: state.CacheWrite,
		}
		havePrev = state.HavePrev
		consumed = start
		r        = bufio.NewReaderSize(input, 64*1024)
		last     = rawFrom(state.LastUsage)
		// held waits for the end of the inherited history. It is dropped there,
		// and counted if the file has no such end.
		inherited = state.Inherited
		held      []model.UsageEvent
		head      time.Time // time of the session header
	)

	var diagnostics error
	formatDrift, nonempty := false, false
	recognized := start > 0
	for {
		if ctx.Err() != nil {
			return adapter.Observation{Events: events, Activity: activity}, ctx.Err()
		}
		raw, length, rerr := readRecord(r)
		terminated := rerr == nil
		if rerr == io.EOF && limit.N <= 0 {
			rerr = fmt.Errorf("decompressed rollout exceeds %d bytes", maxDecoded)
		}
		if rerr != nil && rerr != io.EOF {
			return adapter.Observation{Events: events, Activity: activity}, fmt.Errorf("codex: read %s: %w", src.Path, rerr)
		}
		if length > int64(maxRecord) {
			if !terminated {
				break
			}
			nonempty = true
			diagnostics = errors.Join(diagnostics, fmt.Errorf("codex: %s offset %d: record of %d bytes is too long", src.Path, consumed, length))
			consumed += length
			continue
		}
		if consumed == 0 {
			if isForkedSubagent(raw) {
				inherited = true
			}
			if counted > 0 {
				head = headerTime(raw)
			}
		}
		if inherited && bytes.Contains(raw, markerAgentStart) {
			if typ, err := recordType(raw); err == nil && typ == "inter_agent_communication_metadata" {
				inherited, held = false, nil
			}
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
			// A writer may stop anywhere in the first or final record, including
			// before a recognizable type. Retry the unfinished bytes on growth.
			if !terminated && !json.Valid(raw) {
				break
			}
			// Ordinary messages cannot affect accounting. Retain the cheap
			// marker gate, including recognizable usage whose discriminator
			// drifted, before allocating maps for the complete payload.
			decode := lineIsInteresting(raw) || bytes.Contains(raw, markerEventMsg) || trimmed[0] != '{'
			if !decode {
				typ, err := recordType(raw)
				decode = err != nil
				switch typ {
				case "session_meta", "response_item", "compacted":
					recognized = true
				}
			}
			if !decode {
				nonempty = true
			} else {
				var line map[string]json.RawMessage
				if err := json.Unmarshal(raw, &line); err != nil {
					if !terminated {
						break
					}
					nonempty = true
					diagnostics = errors.Join(diagnostics, fmt.Errorf("codex: %s offset %d: malformed record", src.Path, consumed))
				} else {
					nonempty = true
					switch typeOf(line["type"]) {
					case "session_meta", "turn_context", "event_msg", "response_item", "compacted":
						recognized = true
					}
					if usage, err := validateUsageShape(line); err != nil {
						formatDrift = true
						diagnostics = errors.Join(diagnostics, fmt.Errorf("codex: %s offset %d: %w", src.Path, consumed, err))
					} else if lineIsInteresting(raw) {
						if ev, ok := parseUsageLine(line, usage, mtime, session, src.Path, &curModel, &prevTotal, &last, &havePrev); ok {
							known := prevTotal.total <= counted && isMigrated(line, ev, head)
							if consumed >= replayBefore && !known {
								if inherited {
									held = append(held, ev)
								} else {
									events = append(events, ev)
								}
							}
						} else if a, ok := parseCallLine(line, mtime, session, src.Path, curModel); ok {
							if consumed >= replayBefore {
								activity = append(activity, a)
							}
						}
					}
				}
			}
		}
		if terminated {
			consumed += length
			continue
		}
		// Complete-but-unterminated final line: its events were emitted, but
		// the offset stays before it — if it was mid-append, the next cycle
		// re-reads the full line and the store collapses the dedup keys.
		break
	}

	events = append(events, held...)
	if err := ctx.Err(); err != nil {
		return adapter.Observation{Events: events, Activity: activity}, err
	}
	if nonempty && !recognized {
		formatDrift = true
		diagnostics = errors.Join(diagnostics, fmt.Errorf("codex: %s: %w: no recognized session records", src.Path, adapter.ErrSourceFormat))
	}
	if formatDrift {
		return adapter.Observation{Events: events, Activity: activity}, diagnostics
	}
	newState, err := json.Marshal(ckptState{
		Version: 2,
		Model:   curModel, HavePrev: havePrev,
		Input: prevTotal.input, Cached: prevTotal.cached, Output: prevTotal.output,
		Reasoning: prevTotal.reasoning, Total: prevTotal.total,
		CacheWrite: prevTotal.cacheWrite,
		LastUsage:  last.slice(), Inherited: inherited,
	})
	if err != nil {
		return adapter.Observation{Events: events, Activity: activity}, nil // no checkpoint; next cycle re-reads
	}
	return adapter.Observation{
		Events:   events,
		Activity: activity,
		Checkpoint: &model.SourceCheckpoint{
			Tool: model.ToolCodex, SourcePath: src.Path,
			Size: size, MTimeNS: mtimeNS, Offset: consumed, State: string(newState),
		},
	}, diagnostics
}

// isCompressed reports whether Codex compressed the rollout at path.
func isCompressed(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), extCompressed)
}

// readRecord returns the next line and its length. It reads a line above maxRecord
// to its end but does not keep it.
func readRecord(r *bufio.Reader) (raw []byte, length int64, err error) {
	for {
		part, err := r.ReadSlice('\n')
		length += int64(len(part))
		if length <= int64(maxRecord) {
			raw = append(raw, part...)
		} else {
			raw = nil
		}
		if err != bufio.ErrBufferFull {
			return raw, length, err
		}
	}
}

// endsLine reports whether offset follows a complete line. A stored offset always
// does, unless Codex wrote the file again.
func endsLine(f io.ReadSeeker, offset int64) bool {
	if offset == 0 {
		return true
	}
	var b [1]byte
	if _, err := f.Seek(offset-1, io.SeekStart); err != nil {
		return false
	}
	_, err := io.ReadFull(f, b[:])
	_, back := f.Seek(0, io.SeekStart)
	return err == nil && back == nil && b[0] == '\n'
}

// isMigrated reports whether Codex wrote this token_count again when it moved an
// old sub-agent rollout to its paginated format. The migration keeps only the part
// after the newest compaction and gives each record the time of the session. The
// time is a part of the dedup key, so the ledger cannot see that it has the
// request. The cumulative total does not change and shows it.
func isMigrated(line map[string]json.RawMessage, ev model.UsageEvent, head time.Time) bool {
	return !head.IsZero() && ev.EventTime.Equal(head) && typeOf(line["type"]) == "event_msg"
}

// headerTime returns the time of a session_meta record, or zero.
func headerTime(raw []byte) time.Time {
	var rec struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.Type != "session_meta" {
		return time.Time{}
	}
	return rec.Timestamp
}

// isForkedSubagent reports whether a first line starts a sub-agent rollout that
// was forked from another thread. Codex writes the parent records into it again,
// with new timestamps, before the first agent message.
func isForkedSubagent(raw []byte) bool {
	var meta struct {
		Type    string `json:"type"`
		Payload struct {
			ForkedFrom string          `json:"forked_from_id"`
			Source     json.RawMessage `json:"source"`
		} `json:"payload"`
	}
	if json.Unmarshal(raw, &meta) != nil || meta.Type != "session_meta" || meta.Payload.ForkedFrom == "" {
		return false
	}
	return objOf(meta.Payload.Source)["subagent"] != nil
}

// usageObjects keeps the objects decoded for validation available to accounting.
// A token_count record must not decode payload, info, and both token maps twice.
type usageObjects struct {
	payload, info, last, total map[string]json.RawMessage
}

// validateUsageShape distinguishes known usage drift from unrelated additions.
// No model or cumulative state changes until every present usage object passes.
func validateUsageShape(line map[string]json.RawMessage) (usageObjects, error) {
	typ := typeOf(line["type"])
	payload := objOf(line["payload"])
	payloadType := typeOf(payload["type"])
	info := objOf(payload["info"])
	decoded := usageObjects{payload: payload, info: info}
	usageShape := payloadType == "token_count" || info["last_token_usage"] != nil || info["total_token_usage"] != nil
	if typ != "event_msg" {
		if usageShape {
			return usageObjects{}, fmt.Errorf("%w: token usage requires type=event_msg", adapter.ErrSourceFormat)
		}
		return decoded, nil
	}
	if payload == nil || payloadType == "" {
		return usageObjects{}, fmt.Errorf("%w: event_msg missing payload/type", adapter.ErrSourceFormat)
	}
	if payloadType != "token_count" {
		if usageShape {
			return usageObjects{}, fmt.Errorf("%w: usage info requires payload.type=token_count", adapter.ErrSourceFormat)
		}
		return decoded, nil
	}
	if info == nil {
		// A rate-limit update can explicitly carry no usage yet.
		if bytes.Equal(bytes.TrimSpace(payload["info"]), []byte("null")) && objOf(payload["rate_limits"]) != nil {
			return decoded, nil
		}
		return usageObjects{}, fmt.Errorf("%w: token_count missing info", adapter.ErrSourceFormat)
	}
	found := false
	for _, key := range []string{"last_token_usage", "total_token_usage"} {
		raw := info[key]
		if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		usage := objOf(raw)
		if usage == nil {
			return usageObjects{}, fmt.Errorf("%w: %s is not a token object", adapter.ErrSourceFormat, key)
		}
		for _, aliases := range [][]string{{"input_tokens", "prompt_tokens", "input"}, {"output_tokens", "completion_tokens", "output"}} {
			numeric := false
			for _, alias := range aliases {
				if _, ok := asInt(usage[alias]); ok {
					numeric = true
					break
				}
			}
			if !numeric {
				return usageObjects{}, fmt.Errorf("%w: %s missing numeric %s", adapter.ErrSourceFormat, key, aliases[0])
			}
		}
		if key == "last_token_usage" {
			decoded.last = usage
		} else {
			decoded.total = usage
		}
		found = true
	}
	if !found {
		return usageObjects{}, fmt.Errorf("%w: token_count info missing usage", adapter.ErrSourceFormat)
	}
	return decoded, nil
}

// parseUsageLine handles one decoded JSONL line, updating the model
// carry-forward and cumulative baseline in place. Returns a usage event when
// the line is a non-zero token_count record.
func parseUsageLine(line map[string]json.RawMessage, usage usageObjects, mtime time.Time, session, path string,
	curModel *string, prevTotal, lastUsage *rawTokens, havePrev *bool) (model.UsageEvent, bool) {

	typ := typeOf(line["type"])

	// turn_context lines set the current model (carried forward).
	if typ == "turn_context" {
		if m := modelFrom(line["payload"]); m != "" {
			*curModel = m
		}
		return model.UsageEvent{}, false
	}
	if typ == "compacted" {
		return parseCompaction(line, mtime, session, path, *curModel, *lastUsage)
	}
	if typ != "event_msg" {
		return model.UsageEvent{}, false
	}

	payload := usage.payload
	if payload == nil || typeOf(payload["type"]) != "token_count" {
		return model.UsageEvent{}, false
	}
	info := usage.info
	if info == nil {
		return model.UsageEvent{}, false
	}

	// Model may also be present on the payload/info; carry forward otherwise.
	if m := firstModel(payload, info); m != "" {
		*curModel = m
	}
	mdl := *curModel
	if mdl == "" {
		mdl = defaultModel
	}

	var (
		tok    rawTokens
		usable bool
	)
	// Codex repeats a token_count, for example with new rate limits. The
	// cumulative total does not change then, so there is no new request.
	if cum := usage.total; cum != nil && *havePrev && readRaw(cum).sameCounts(*prevTotal) {
		return model.UsageEvent{}, false
	}
	if last := usage.last; last != nil {
		tok = readRaw(last)
		usable = true
	} else if cum := usage.total; cum != nil {
		cur := readRaw(cum)
		if *havePrev {
			tok = cur.satSub(*prevTotal)
		} else {
			tok = cur
		}
		usable = true
	}
	// A record can carry both per-turn and cumulative usage. Even when the
	// per-turn value wins, retain the cumulative baseline for a later record
	// that omits last_token_usage, including after a checkpoint restart.
	if cum := usage.total; cum != nil {
		*prevTotal = readRaw(cum)
		*havePrev = true
	}
	if !usable {
		return model.UsageEvent{}, false
	}

	ev, ok := buildEvent(tok, mdl, session, path, ts(line, mtime))
	if ok {
		*lastUsage = tok
	}
	return ev, ok
}

// parseCompaction returns the usage of the request that made a compaction. No
// token_count record holds it, and the cumulative total does not include it.
// The record repeats the latest request of the session, so a repeat of the last
// counted token_count is skipped.
func parseCompaction(line map[string]json.RawMessage, mtime time.Time, session, path, curModel string, last rawTokens) (model.UsageEvent, bool) {
	record := objOf(objOf(line["payload"])["latest_token_usage_record"])
	usage := objOf(record["usage"])
	id := strOf(record["response_id"])
	if usage == nil || id == "" {
		return model.UsageEvent{}, false
	}
	tok := readRaw(usage)
	if tok.sameCounts(last) {
		return model.UsageEvent{}, false
	}
	mdl := strOf(record["model"])
	if mdl == "" {
		mdl = curModel
	}
	if mdl == "" {
		mdl = defaultModel
	}
	ev, ok := buildEvent(tok, mdl, session, path, ts(line, mtime))
	ev.DedupKey = model.ToolCodex + "|response|" + id
	return ev, ok
}

// parseCallLine turns one `response_item` tool-call record into an activity
// row. Codex writes two call shapes — `function_call` (with an optional
// `namespace` qualifying MCP and built-in tool groups) and `custom_tool_call`
// (exec, apply_patch) — and both name the tool at payload.name.
//
// NO COST IS ATTRIBUTED, and that is a property of the source rather than a
// shortcut. Codex records token counts in a completely separate `event_msg` /
// `token_count` record, and those records carry no call id, no response id and
// no turn id: verified over 261,938 local token_count records, of which zero
// carry a turn_id, while every function_call and custom_tool_call does. There
// is therefore no identity linking a call to the tokens it cost. The only
// available attribution would be positional — bracket a turn by task_started /
// task_complete and blame the token_count events that fall between — which is a
// guess dressed as a join, and one that would silently start over-attributing
// the moment codex interleaved anything. So UsageDedupKey is left empty and
// these rows are reported as unattributed calls, which is what they are.
func parseCallLine(line map[string]json.RawMessage, mtime time.Time, session, path, curModel string) (model.ActivityEvent, bool) {
	if typeOf(line["type"]) != "response_item" {
		return model.ActivityEvent{}, false
	}
	payload := objOf(line["payload"])
	if payload == nil {
		return model.ActivityEvent{}, false
	}
	switch typeOf(payload["type"]) {
	case "function_call", "custom_tool_call":
	default:
		// The *_output counterparts land here, as do reasoning and message
		// items: they passed the byte marker but are not calls.
		return model.ActivityEvent{}, false
	}

	name := strOf(payload["name"])
	if name == "" {
		return model.ActivityEvent{}, false
	}
	// A namespace qualifies the name ("agents", "mcp__context7", "web"), and it
	// has to be kept: spawn_agent exists under both `agents` and
	// `collaboration`, so collapsing to the bare name would merge two different
	// tools into one row. The separator is this adapter's own — codex names no
	// canonical qualified form — and the whole string is a NAME, never content.
	if ns := strOf(payload["namespace"]); ns != "" {
		name = ns + "/" + name
	}

	// call_id pairs the call with its output record and is the provider's own
	// identity for it; payload.id (fc_… / ctc_…) is the fallback. Excluding the
	// session from the key matches what the usage dedup key does, so a
	// branch-copied history counts its calls once.
	id := strOf(payload["call_id"])
	if id == "" {
		id = strOf(payload["id"])
	}
	if id == "" {
		return model.ActivityEvent{}, false // nothing stable to deduplicate on
	}

	return model.ActivityEvent{
		Tool:        model.ToolCodex,
		Kind:        model.ActivityTool,
		Name:        name,
		SessionID:   session,
		Model:       curModel,
		EventTime:   ts(line, mtime),
		TurnSeq:     0,
		CallsInTurn: 1,
		SourcePath:  path,
		DedupKey:    model.ToolCodex + "|call|" + id,
	}, true
}

// sessionID computes the session as the file path relative to its sessions root,
// extension stripped, path separators normalised to "/".
func (a Adapter) sessionID(src adapter.Source) string {
	root := ""
	if src.Meta != nil {
		root = src.Meta["root"]
	}
	rel := src.Path
	if root != "" {
		if r, err := filepath.Rel(root, src.Path); err == nil {
			rel = r
		}
	} else {
		rel = filepath.Base(src.Path)
	}
	if isCompressed(rel) {
		rel = rel[:len(rel)-len(extCompressed)]
	}
	rel = strings.TrimSuffix(rel, filepath.Ext(rel))
	return filepath.ToSlash(rel)
}

// rawTokens holds the provider-reported token components before mapping.
type rawTokens struct {
	input      int64
	cached     int64
	cacheWrite int64
	output     int64
	reasoning  int64
	total      int64
}

// sameCounts compares the counters that every checkpoint version stored.
func (r rawTokens) sameCounts(o rawTokens) bool {
	r.cacheWrite, o.cacheWrite = 0, 0
	return r == o
}

func (r rawTokens) slice() []int64 {
	if r == (rawTokens{}) {
		return nil
	}
	return []int64{r.input, r.cached, r.output, r.reasoning, r.total}
}

func rawFrom(v []int64) rawTokens {
	if len(v) != 5 {
		return rawTokens{}
	}
	return rawTokens{input: v[0], cached: v[1], output: v[2], reasoning: v[3], total: v[4]}
}

// satSub returns a per-field saturating subtraction (cur - prev, floored at 0).
func (r rawTokens) satSub(prev rawTokens) rawTokens {
	return rawTokens{
		input:      satSub(r.input, prev.input),
		cached:     satSub(r.cached, prev.cached),
		cacheWrite: satSub(r.cacheWrite, prev.cacheWrite),
		output:     satSub(r.output, prev.output),
		reasoning:  satSub(r.reasoning, prev.reasoning),
		total:      satSub(r.total, prev.total),
	}
}

func satSub(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return 0
}

// clamped floors every field at zero. A negative provider value would violate
// the schema CHECK and poison the insert batch it rides in.
func (r rawTokens) clamped() rawTokens {
	return rawTokens{
		input:      adapter.NonNeg(r.input),
		cached:     adapter.NonNeg(r.cached),
		cacheWrite: adapter.NonNeg(r.cacheWrite),
		output:     adapter.NonNeg(r.output),
		reasoning:  adapter.NonNeg(r.reasoning),
		total:      adapter.NonNeg(r.total),
	}
}

// buildEvent maps raw tokens (cached and cache write ⊆ input) onto a UsageEvent.
// Negative components are clamped to zero first. Returns ok=false for a record
// without any token component.
func buildEvent(t rawTokens, mdl, session, path string, when time.Time) (model.UsageEvent, bool) {
	t = t.clamped()
	cached := t.cached
	if cached > t.input {
		cached = t.input // clamp: cached must be a subset of input
	}
	cacheWrite := min(t.cacheWrite, t.input-cached)
	input := t.input - cached - cacheWrite
	output := t.output
	reasoning := t.reasoning

	total := t.total
	if total <= 0 {
		total = t.input + t.output
	}

	// total_tokens alone is the context estimate after a compaction, not a
	// request.
	if t.input == 0 && cached == 0 && output == 0 && reasoning == 0 {
		return model.UsageEvent{}, false
	}

	ev := model.UsageEvent{
		Tool:                model.ToolCodex,
		Model:               mdl,
		Provider:            model.ProviderOpenAI,
		SessionID:           session,
		Project:             "",
		EventTime:           when,
		InputTokens:         input,
		OutputTokens:        output,
		CacheCreationTokens: cacheWrite,
		CacheReadTokens:     cached,
		ReasoningTokens:     reasoning,
		TotalTokens:         total,
		SourcePath:          path,
		Kind:                model.KindUsage,
	}
	// Dedup key EXCLUDES session id so branch-copied histories count once.
	ev.DedupKey = dedupKey(when, mdl, t.input, cached, output, reasoning, total)
	return ev, true
}

// dedupKey builds the persisted ccusage Stage-A key:
// codex|<ts>|<model>|<input>|<cached>|<output>|<reasoning>|<total> (sha1 hashed).
// Note <input> is the RAW input (pre cached-subtraction) to match the spec tuple.
func dedupKey(when time.Time, mdl string, input, cached, output, reasoning, total int64) string {
	tuple := fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d",
		when.UTC().Format(time.RFC3339Nano), mdl, input, cached, output, reasoning, total)
	sum := sha1.Sum([]byte(tuple))
	return "codex|" + fmt.Sprintf("%x", sum)
}

// ts returns the line's timestamp if parseable, else the file mtime.
//
// TODO(codex,LOW): a token_count line that lacks a timestamp falls back to the
// file mtime, which can change between polls when the agent appends to the
// session file — a timestamp-less record could then be re-counted (an
// OVERcount, never an undercount, so the durability invariant still holds).
// Real codex token_count events carry a timestamp, so this path rarely fires.
// A future fix would use a stable per-line marker that still excludes session
// identity (to preserve cross-branch dedup).
func ts(line map[string]json.RawMessage, mtime time.Time) time.Time {
	if s := strOf(line["timestamp"]); s != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999Z07:00"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC()
			}
		}
	}
	return mtime
}
