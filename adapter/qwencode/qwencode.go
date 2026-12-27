// Package qwencode reads the usage ledger of Qwen Code, one JSON record per API
// response:
//
//	${QWEN_RUNTIME_DIR:-${QWEN_HOME:-~/.qwen}}/usage/token-usage-<localMonth>.jsonl
//
// A missing ledger is no error: Qwen Code writes it only while the user permits usage
// statistics. The provider stays empty: authType names the credential, not who bills.
// localDate, localMonth and the file name are the calendar of the writer and place no event.
package qwencode

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// ReasoningMode is how this surface reports reasoning tokens: inside outputTokens. Only
// the native Gemini wire reports them beside it, and there this can only bill too little.
const ReasoningMode = model.ReasoningSubset

// RuntimeDirEnv and HomeEnv move the ledger. RuntimeDirEnv wins, as in Qwen Code.
const (
	RuntimeDirEnv = "QWEN_RUNTIME_DIR"
	HomeEnv       = "QWEN_HOME"
)

// Adapter reads the Qwen Code usage ledger. Read-only.
type Adapter struct{}

// New returns a Qwen Code adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolQwenCode }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Qwen Code" }

// Capabilities declares computed cost and no activity.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: model.ToolQwenCode, Cost: model.CostComputed, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(model.ToolQwenCode), Tier: model.TierLive}
}

// root resolves the directory that holds usage/. A relative environment value is dropped:
// Qwen Code resolves it against a working directory that this process does not know.
func (Adapter) root(cfg adapter.DiscoverConfig) string {
	if v := expandTilde(cfg.Overrides[model.ToolQwenCode], cfg.Home); v != "" {
		return filepath.Clean(v)
	}
	for _, v := range []string{os.Getenv(RuntimeDirEnv), os.Getenv(HomeEnv)} {
		if v = expandTilde(v, cfg.Home); filepath.IsAbs(v) {
			return filepath.Clean(v)
		}
	}
	if cfg.Home == "" {
		return ""
	}
	return filepath.Join(cfg.Home, ".qwen")
}

// expandTilde resolves a leading ~, or returns "" when home is not known.
func expandTilde(p, home string) string {
	p = strings.TrimSpace(p)
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(strings.TrimLeft(p[1:], `/\`)))
}

// Discover lists the monthly ledger files in name order.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	root := a.root(cfg)
	if root == "" {
		return nil, nil
	}
	dir := filepath.Join(root, "usage")
	entries, _ := os.ReadDir(dir) // not readable means no ledger
	srcs := find.Sources{Tool: model.ToolQwenCode, Class: model.EventLevel}
	for _, d := range entries {
		name, path := d.Name(), filepath.Join(dir, d.Name())
		if strings.HasPrefix(name, "token-usage-") && strings.HasSuffix(name, ".jsonl") && adapter.WalkEntryIsFile(d, path) {
			srcs.Add(path, "qwen usage ledger "+name, map[string]string{"root": root})
		}
	}
	return srcs.List, ctx.Err()
}

// Collect reads one ledger file in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged file and reads a grown one from the stored offset.
// Any other change reads it from zero.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	return tail.Open("qwencode", src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		return a.collectReader(ctx, src, cp, f, fi)
	})
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo) (obs adapter.Observation, err error) {
	o, start := jscan.Object{}, int64(0)
	if tail.Grown(cp, fi) {
		start = cp.Offset
	}
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return obs, fmt.Errorf("qwencode: seek %s: %w", src.Path, err)
	}
	skipped, nonempty, recognized := 0, false, start > 0
	drift := ""                         // the first field that is not compatible
	lines := tail.New(f, start, 64<<20) // a longer line is an unusable record
	defer lines.Close()
	// A last record without a newline counts if it is complete, and the offset stays before it.
	for lines.Next(ctx) && !lines.Torn() {
		if len(lines.Raw) == 0 && !lines.Long {
			continue
		}
		nonempty = true
		isObject := o.Parse(lines.Raw)
		if !isObject && !jscan.Valid(lines.Raw) {
			skipped++ // damaged for ever, so the checkpoint covers it
			continue
		}
		rec, known, bad := decode(&o)
		if !isObject {
			bad = "record"
		}
		if bad != "" {
			skipped++
			drift = cmp.Or(drift, bad)
		}
		recognized = recognized || known
		if ev, ok := rec.event(src.Path, fi.ModTime().UTC()); ok && known {
			if obs.Events == nil { // the records are of nearly the same length, but the file can grow
				obs.Events = make([]model.UsageEvent, 0, min(max((fi.Size()-lines.Off)/lines.Len, 0)+1, 8192))
			}
			obs.Events = append(obs.Events, ev)
			// "main" means that no subagent made the request.
			if name := strings.TrimSpace(rec.Source); name != "" && name != "main" {
				obs.TurnContexts = append(obs.TurnContexts, model.TurnContext{
					UsageDedupKey: ev.DedupKey, Tool: ev.Tool, Dimension: model.DimensionAgent, Value: name,
					SessionID: ev.SessionID, Model: ev.Model, EventTime: ev.EventTime, SourcePath: ev.SourcePath})
			}
		}
	}
	switch readErr := cmp.Or(lines.Err(), ctx.Err()); {
	case readErr != nil:
		return obs, fmt.Errorf("qwencode: read %s: %w", src.Path, readErr)
	case drift != "" || nonempty && !recognized:
		return obs, fmt.Errorf("qwencode: ledger %w: skipped %d unusable record(s) in %s; missing or incompatible %s",
			adapter.ErrSourceFormat, skipped, src.Path, cmp.Or(drift, "record anchors"))
	case skipped > 0:
		err = fmt.Errorf("qwencode: skipped %d unusable record(s) in %s: malformed JSON", skipped, src.Path)
	}
	obs.Checkpoint = tail.Checkpoint(model.ToolQwenCode, src.Path, fi, lines.End(), "")
	return obs, err
}

// record is the ALLOW-LIST of ledger fields, and its JSON is the audit payload.
type record struct {
	SchemaVersion int    `json:"schemaVersion,omitempty"`
	ID            string `json:"id,omitempty"`
	Timestamp     string `json:"timestamp,omitempty"`
	LocalDate     string `json:"localDate,omitempty"`
	LocalMonth    string `json:"localMonth,omitempty"`
	SessionID     string `json:"sessionId,omitempty"`
	Model         string `json:"model,omitempty"`
	AuthType      string `json:"authType,omitempty"`
	Source        string `json:"source,omitempty"`
	InputTokens   int64  `json:"inputTokens"`
	OutputTokens  int64  `json:"outputTokens"`
	CachedTokens  int64  `json:"cachedTokens"`
	ThoughtsToken int64  `json:"thoughtsTokens"`
	TotalTokens   int64  `json:"totalTokens"`
	APIDurationMs int64  `json:"apiDurationMs,omitempty"`
}

// decode reads one record. An unrelated record is neither known nor bad. bad names a field
// that is missing or has a wrong type: a renamed counter must not become a clean zero.
func decode(o *jscan.Object) (r record, known bool, bad string) {
	r = record{int(o.Int("schemaVersion")), o.Str("id"), o.Str("timestamp"), o.Str("localDate"), o.Str("localMonth"),
		o.Str("sessionId"), o.Str("model"), o.Str("authType"), o.Str("source"), o.Int("inputTokens"), o.Int("outputTokens"),
		o.Int("cachedTokens"), o.Int("thoughtsTokens"), o.Int("totalTokens"), o.Int("apiDurationMs")}
	has := func(key string) bool { v := o.Get(key); return v != nil && !v.Null() }
	in, out, total, version := has("inputTokens"), has("outputTokens"), has("totalTokens"), o.Get("schemaVersion")
	cached, thoughts := o.Get("cachedTokens"), o.Get("thoughtsTokens")
	switch {
	case !in && !out && !total && len(version)+len(cached)+len(thoughts) == 0:
		if has("id") {
			bad = "token counter"
		}
	case o.Bad != "":
		bad = o.Bad
	case strings.TrimSpace(r.ID) == "":
		bad = "id"
	case cached.Null() || thoughts.Null():
		bad = "cached/thoughts counter"
	case version != nil && (r.SchemaVersion <= 0 || !in || !out || !total):
		bad = "schemaVersion or its counters"
	default:
		known = true
	}
	return r, known, bad
}

// event reports false for a record without usage. The dedup key is the UUID of the record
// alone, so a copied ledger counts once.
func (r record) event(path string, mtime time.Time) (model.UsageEvent, bool) {
	input, output := adapter.NonNeg(r.InputTokens), adapter.NonNeg(r.OutputTokens)
	cached := min(adapter.NonNeg(r.CachedTokens), input) // a part of the input on every wire
	total := max(r.TotalTokens, input+output)            // the reasoning is inside the output
	return model.UsageEvent{
		Tool: model.ToolQwenCode, Model: r.Model, SessionID: r.SessionID,
		EventTime:   cmp.Or(jscan.ParseTime(r.Timestamp), mtime), // the key holds no time
		InputTokens: input - cached, OutputTokens: output, CacheReadTokens: cached,
		ReasoningTokens: adapter.NonNeg(r.ThoughtsToken), TotalTokens: total,
		MessageID: r.ID, SourcePath: path, DedupKey: model.ToolQwenCode + "|" + r.ID,
		Kind: model.KindUsage, Raw: r.auditPayload(),
	}, total > 0
}

func (r record) auditPayload() string { raw, _ := json.Marshal(r); return string(raw) }
