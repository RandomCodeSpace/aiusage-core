// Package reasonix reads daily Reasonix usage ledgers.
package reasonix

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// StateHomeEnv overrides the state directory.
	StateHomeEnv = "REASONIX_STATE_HOME"
	// HomeEnv overrides the Reasonix home.
	HomeEnv = "REASONIX_HOME"
)

// Adapter reads Reasonix usage.
type Adapter struct{}

// New returns a Reasonix adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the tool identifier.
func (Adapter) ID() string { return model.ToolReasonix }

// DisplayName returns the tool name.
func (Adapter) DisplayName() string { return "Reasonix" }

// Capabilities describes the available usage data.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: a.ID(), Cost: model.CostComputed, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(a.ID()), Tier: model.TierLive}
}

// Discover lists daily ledgers at both the original and configured locations.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	sources := find.Sources{Tool: a.ID(), Class: model.EventLevel}
	var errs error
	primary, moved := StatsDir(cfg), configuredStatsDir(cfg)
	if moved == primary {
		moved = ""
	}
	for _, dir := range []string{primary, moved} {
		if !adapter.IsDir(dir) {
			continue
		}
		entries, err := os.ReadDir(dir)
		errs = errors.Join(errs, err)
		for _, d := range entries {
			if ctx.Err() != nil {
				return sources.List, ctx.Err()
			}
			path := filepath.Join(dir, d.Name())
			if strings.HasSuffix(d.Name(), ".jsonl") && adapter.WalkEntryIsFile(d, path) {
				sources.Add(path, "Reasonix usage: "+path, map[string]string{"root": dir, "day": adapter.FileStem(path)})
			}
		}
	}
	return sources.List, errs
}

// Collect reads the full source.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental resumes a ledger only if the consumed prefix still matches.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if cp != nil && cp.State != "" && tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	return tail.Open(a.ID(), src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		return a.collectReader(ctx, src, cp, f, fi)
	})
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo) (obs adapter.Observation, err error) {
	var start int64
	if tail.Grown(cp, fi) && cp.Offset > 0 && cp.State != "" {
		state, err := consumedState(f, cp.Offset)
		if err != nil {
			return obs, err
		}
		if state == cp.State {
			start = cp.Offset
		}
		if _, err = f.Seek(start, io.SeekStart); err != nil {
			return obs, err
		}
	}
	lines := tail.New(f, start, math.MaxInt)
	defer lines.Close()
	var schemaErr error
	var obj jscan.Object
	mtime := fi.ModTime().UTC()
	skipped := 0
	for lines.Next(ctx) {
		if len(lines.Raw) == 0 {
			continue
		}
		ev, ok, bad := parseRecordObj(&obj, lines.Raw, mtime, src.Path)
		if ok {
			obs.Events = append(obs.Events, ev)
		} else if bad != nil {
			skipped++
			if errors.Is(bad, adapter.ErrSourceFormat) {
				schemaErr = bad
			}
		}
	}
	if err := errors.Join(lines.Err(), ctx.Err(), schemaErr); err != nil {
		return obs, fmt.Errorf("reasonix: %s: %w", src.Path, err)
	}
	state, err := consumedState(f, lines.End())
	if err != nil {
		return obs, err
	}
	obs.Checkpoint = tail.Checkpoint(a.ID(), src.Path, fi, lines.End(), state)
	if skipped > 0 {
		err = fmt.Errorf("reasonix: skipped %d unparseable record(s) in %s", skipped, src.Path)
	}
	return obs, err
}

var buffers = sync.Pool{New: func() any { return new([4096]byte) }}

func consumedState(f io.ReadSeeker, offset int64) (string, error) {
	p := buffers.Get().(*[4096]byte)
	defer buffers.Put(p)
	buf := p[:min(offset, int64(len(p)))]
	sum := sha256.New()
	for _, from := range []int64{0, offset - int64(len(buf))} {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.ReadFull(f, buf); err != nil {
			return "", err
		}
		sum.Write(buf)
	}
	return `{"consumed":"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"}`, nil
}

type statsRecord struct {
	TS     string `json:"ts,omitempty"`
	Model  string `json:"model,omitempty"`
	Source string `json:"source,omitempty"`

	Prompt     int64 `json:"prompt"`
	Completion int64 `json:"completion"`
	Reasoning  int64 `json:"reasoning,omitempty"`
	CacheHit   int64 `json:"cache_hit,omitempty"`
	CacheMiss  int64 `json:"cache_miss,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
	Total      int64 `json:"total"`
	Requests   int64 `json:"requests,omitempty"`
	Turns      int64 `json:"turns,omitempty"`

	UsageSource      string `json:"usage_source,omitempty"`
	CostComplete     *bool  `json:"cost_complete,omitempty"`
	CostEstimated    *bool  `json:"cost_estimated,omitempty"`
	DisplayComplete  *bool  `json:"display_complete,omitempty"`
	DisplayStatus    string `json:"display_status,omitempty"`
	IncompleteReason string `json:"incomplete_reason,omitempty"`
}

var errCurrentTimestamp = fmt.Errorf("%w: current stats record requires a valid ts timestamp", adapter.ErrSourceFormat)

var boolTrue, boolFalse = true, false

func optBool(o *jscan.Object, key string) *bool {
	v := o.Get(key)
	if len(v) == 0 || v.Null() {
		return nil
	}
	if v[0] == 't' {
		return &boolTrue
	}
	if v[0] == 'f' {
		return &boolFalse
	}
	if o.Bad == "" {
		o.Bad = key
	}
	return nil
}

func parseRecord(line []byte, mtime time.Time, path string) (model.UsageEvent, bool, error) {
	var o jscan.Object
	return parseRecordObj(&o, line, mtime, path)
}

func parseRecordObj(o *jscan.Object, line []byte, mtime time.Time, path string) (ev model.UsageEvent, ok bool, err error) {
	if !o.Parse(line) {
		if jscan.Valid(line) {
			return ev, false, fmt.Errorf("%w: decode stats record: non-object JSON", adapter.ErrSourceFormat)
		}
		return ev, false, errors.New("invalid JSON")
	}
	r := statsRecord{
		TS: o.Str("ts"), Model: o.Str("model"), Source: o.Str("source"),
		Prompt: o.Int("prompt"), Completion: o.Int("completion"), Reasoning: o.Int("reasoning"),
		CacheHit: o.Int("cache_hit"), CacheMiss: o.Int("cache_miss"), CacheWrite: o.Int("cache_write"),
		Total: o.Int("total"), Requests: o.Int("requests"), Turns: o.Int("turns"),
		UsageSource: o.Str("usage_source"), CostComplete: optBool(o, "cost_complete"),
		CostEstimated: optBool(o, "cost_estimated"), DisplayComplete: optBool(o, "display_complete"),
		DisplayStatus: o.Str("display_status"), IncompleteReason: o.Str("incomplete_reason"),
	}
	if o.Bad != "" {
		return ev, false, fmt.Errorf("%w: decode stats record: %s", adapter.ErrSourceFormat, o.Bad)
	}
	when, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(r.TS))
	if (r.UsageSource != "" || r.CostComplete != nil || r.DisplayComplete != nil) && (err != nil || strings.TrimSpace(r.TS) != r.TS) {
		return ev, false, errCurrentTimestamp
	}
	if err != nil {
		when = mtime
	}
	prompt, completion, reasoning := max(0, r.Prompt), max(0, r.Completion), max(0, r.Reasoning)
	hit := min(prompt, max(0, r.CacheHit))
	write := min(prompt-hit, max(0, r.CacheWrite))
	total := r.Total
	if total <= 0 {
		total = prompt + completion
	}
	if max(prompt, completion, reasoning, total) == 0 {
		for _, k := range strings.Fields("ts model source prompt completion reasoning cache_hit cache_miss cache_write total requests turn turns usage_source cost_complete cost_estimated display_complete display_status incomplete_reason") {
			if o.Get(k) != nil {
				return ev, false, nil
			}
		}
		return ev, false, fmt.Errorf("%w: no recognized stats fields", adapter.ErrSourceFormat)
	}
	ref := strings.TrimSpace(r.Model)
	provider := ref[:max(0, strings.IndexByte(ref, '/'))]
	var w jscan.Writer
	w.Str("ts", r.TS)
	w.Str("model", r.Model)
	w.Str("source", r.Source)
	w.Int("prompt", r.Prompt)
	w.Int("completion", r.Completion)
	w.Opt("reasoning", r.Reasoning)
	w.Opt("cache_hit", r.CacheHit)
	w.Opt("cache_miss", r.CacheMiss)
	w.Opt("cache_write", r.CacheWrite)
	w.Int("total", r.Total)
	w.Opt("requests", r.Requests)
	w.Opt("turns", r.Turns)
	w.Str("usage_source", r.UsageSource)
	if r.CostComplete != nil {
		w.Any("cost_complete", *r.CostComplete)
	}
	if r.CostEstimated != nil {
		w.Any("cost_estimated", *r.CostEstimated)
	}
	if r.DisplayComplete != nil {
		w.Any("display_complete", *r.DisplayComplete)
	}
	w.Str("display_status", r.DisplayStatus)
	w.Str("incomplete_reason", r.IncompleteReason)
	sum := sha256.Sum256(line)
	return model.UsageEvent{Tool: model.ToolReasonix, Model: r.Model, Provider: provider, EventTime: when.UTC(),
		InputTokens: prompt - hit - write, OutputTokens: completion, CacheCreationTokens: write, CacheReadTokens: hit,
		ReasoningTokens: reasoning, TotalTokens: total, SourcePath: path, Kind: model.KindUsage, Raw: w.String(),
		DedupKey: model.ToolReasonix + "|" + hex.EncodeToString(sum[:16])}, true, nil
}

var configVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

const configFileName, statsDirName, defaultHomeDir = "config.toml", "stats", ".reasonix"

// StatsDir returns the default ledger directory for the selected state root.
func StatsDir(cfg adapter.DiscoverConfig) string {
	if root := stateRoot(cfg); root != "" {
		return filepath.Join(root, statsDirName)
	}
	return ""
}

func stateRoot(cfg adapter.DiscoverConfig) string {
	for _, v := range []string{cfg.Overrides[model.ToolReasonix], os.Getenv(StateHomeEnv), os.Getenv(HomeEnv)} {
		if strings.TrimSpace(v) == "" {
			continue
		}
		dir := expandTilde(strings.TrimSpace(expandVars(strings.TrimSpace(v), 0)), cfg.Home)
		if dir == "" {
			return ""
		}
		abs, _ := filepath.Abs(dir)
		return cmp.Or(abs, filepath.Clean(dir))
	}
	if cfg.Home == "" {
		return ""
	}
	return filepath.Join(cfg.Home, defaultHomeDir)
}

func expandTilde(v, home string) string {
	if home != "" && (v == "~" || strings.HasPrefix(v, "~/")) {
		return filepath.Join(home, v[1:])
	}
	return v
}

// Roots accept bare names and nested defaults up to eight levels deep.
// The TOML writer expands only braced names, without recursing on defaults.
var rootVar = regexp.MustCompile(`\$(?:[A-Za-z_]\w*|\{` + strings.Repeat(`(?:[^{}]|\{`, 8) + `[^{}]*` + strings.Repeat(`\})*`, 8) + `\})`)

func expandVars(s string, depth int) string {
	if depth > 8 || !strings.Contains(s, "$") {
		return s
	}
	return rootVar.ReplaceAllStringFunc(s, func(ref string) string {
		name, def, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(ref[1:], "{"), "}"), ":-")
		name = strings.TrimSpace(name)
		if v, _ := os.LookupEnv(name); v != "" || name == "" {
			return v
		}
		return expandVars(def, depth+1)
	})
}

func configuredStatsDir(cfg adapter.DiscoverConfig) string {
	if strings.TrimSpace(cfg.Overrides[model.ToolReasonix]) != "" || strings.TrimSpace(os.Getenv(StateHomeEnv)) != "" {
		return ""
	}
	home := stateRoot(cfg)
	if home == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(home, configFileName))
	if err != nil {
		return ""
	}
	defer f.Close()
	state := configVar.ReplaceAllStringFunc(strings.TrimSpace(storageState(f)), func(ref string) string {
		part := configVar.FindStringSubmatch(ref)
		v, _ := os.LookupEnv(part[1])
		return cmp.Or(v, part[2])
	})
	dir := expandTilde(state, cfg.Home)
	if !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, statsDirName)
}

func storageState(r io.Reader) string {
	inStorage := false
	for sc := bufio.NewScanner(r); sc.Scan(); {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			name, _, _ := strings.Cut(line[1:], "]")
			inStorage = strings.TrimSpace(name) == "storage"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inStorage || !ok || strings.Trim(key, " \t\"'") != "state" {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "'") {
			value, _, _ = strings.Cut(value[1:], "'")
			return value
		}
		quoted, _ := strconv.QuotedPrefix(value)
		value, _ = strconv.Unquote(quoted)
		return value
	}
	return ""
}
