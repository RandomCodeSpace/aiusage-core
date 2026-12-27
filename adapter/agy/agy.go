// Package agy reads the Antigravity CLI. Its conversation transcripts give one usage
// event per model call from version 1.6.4 on. Print-mode streams that a user captured
// give one cumulative snapshot per conversation, less the calls that its transcript
// reports. Gemini-shaped telemetry files parse too.
//
// ONE CONVERSATION CAN STILL COUNT TWICE, because the ledger keys the two surfaces
// differently: when a stream is stored before its transcript appears in any root, when a
// stored transcript loses records before the stream changes, or when a release without
// transcript support stored a stream of CLI 1.6.4 or later.
package agy

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/geminishape"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	project   = "agy"           // no surface records a cwd
	metaRoots = "roots"         // every root, one per line: a capture in one can repeat a transcript in another
	readState = `{"version":1}` // a checkpoint without it is of a release that read no transcripts
	// maxStreamRecordBytes bounds one record. A longer one aborts a stream, but costs a
	// transcript only that record.
	maxStreamRecordBytes = 8 << 20

	logsDir        = string(filepath.Separator) + ".system_generated" + string(filepath.Separator) + "logs" + string(filepath.Separator)
	transcriptFile = logsDir + "transcript_full.jsonl"
	chunksDir      = "chunks" // in logsDir: the transcript again, cut at a byte count
)

var shape = geminishape.Shape{Tool: model.ToolAgy, Provider: model.ProviderGoogle, Project: project}

// Adapter reads Antigravity CLI files. Read-only.
type Adapter struct{}

// New returns an Antigravity adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolAgy }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Antigravity" }

// Capabilities declares computed cost and no activity.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: model.ToolAgy, Cost: model.CostComputed, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(model.ToolAgy), Tier: model.TierLive}
}

// roots returns the existing data directories. Snapshot keys can hold file paths, so a moved
// link must not add a cumulative total again.
func (Adapter) roots(cfg adapter.DiscoverConfig) (out []string) {
	dirs := []string{strings.TrimSpace(cfg.Overrides[model.ToolAgy])}
	if dirs[0] == "" && cfg.Home != "" {
		dirs = []string{filepath.Join(cfg.Home, ".gemini", "antigravity-cli"), filepath.Join(cfg.Home, ".antigravitycli"), filepath.Join(cfg.Home, ".cache", "antigravity")}
	}
	for _, dir := range dirs {
		if dir, err := filepath.EvalSymlinks(dir); err == nil && dir != "" && adapter.IsDir(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// Discover lists the *.json and *.jsonl files under each root.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	srcs := find.Sources{Tool: model.ToolAgy}
	roots := a.roots(cfg)
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				return nil // not readable: go on with the rest
			case d.IsDir() && strings.HasSuffix(path, logsDir+chunksDir):
				return fs.SkipDir
			case d.IsDir() || !geminishape.HasUsageExt(path) || !adapter.WalkEntryIsFile(d, path):
				return nil
			}
			if srcs.Class = model.Aggregate; transcriptConversation(path) != "" {
				srcs.Class = model.EventLevel
			}
			srcs.Add(path, "Antigravity turns: "+path, map[string]string{"root": root, metaRoots: strings.Join(roots, "\n")})
			return nil
		})
	}
	return srcs.List, nil
}

// Collect reads one file in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental does not open an unchanged file. Any change reads all of it.
func (Adapter) CollectIncremental(_ context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if cp != nil && cp.State == readState && tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	return tail.Open("agy", src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		next := tail.Checkpoint(model.ToolAgy, src.Path, fi, 0, readState)
		if id := transcriptConversation(src.Path); id != "" {
			return collectTranscript(f, id, next)
		}
		lines := tail.New(f, 0, maxStreamRecordBytes)
		defer lines.Close()
		for lines.Next(context.Background()) && len(lines.Raw) == 0 && !lines.Long {
		}
		var first jscan.Object
		if first.Parse(lines.Raw) && slices.Contains([]string{"init", "step_update", "result"}, first.Str("event")) {
			return collectStream(lines, src, next)
		}
		_, seekErr := f.Seek(0, io.SeekStart)
		res, err := shape.Read(f, src.Path, time.Now().UTC())
		if err = errors.Join(seekErr, err); err != nil {
			return adapter.Observation{}, fmt.Errorf("agy: read %s: %w", src.Path, err)
		}
		if res.ScanErr != nil {
			next = nil // the rest must be read again
		}
		return adapter.Observation{Snapshots: res.Snapshots, Checkpoint: next}, problems(src.Path, res.Skipped, res.ScanErr)
	})
}

// problems joins what one read of a file could not use.
func problems(path string, skipped int, scanErr error, errs ...error) error {
	if scanErr != nil {
		errs = append(errs, fmt.Errorf("agy: partial read of %s: %w", path, scanErr))
	}
	if skipped > 0 {
		errs = append(errs, fmt.Errorf("agy: %d unparseable record(s) skipped in %s", skipped, path))
	}
	return errors.Join(errs...)
}

// streamUsage is the cumulative usage of a conversation. input_tokens and total_tokens
// leave the cache reads out: the 1.6.4 capture reports input 2,777 beside cache_read 11,903.
type streamUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// conversation is the newest result of a conversation. Its JSON is the audit payload.
type conversation struct {
	Model      string      `json:"model"`
	NumTurns   int64       `json:"num_turns"`
	Usage      streamUsage `json:"usage"`
	init       string      // the model of the newest init record
	step, last int64       // the newest step plus one, or 0; and the same at the result
}

// stream folds the records of a capture. Only the newest result of a conversation counts.
type stream struct {
	found          map[string]conversation
	rec, part, use jscan.Object
}

// add folds one record. ok is false for damage, and drift names what is not compatible.
func (s *stream) add(raw []byte) (drift string, ok bool) {
	if !s.rec.Parse(raw) {
		return "", false
	}
	s.use.Bad = ""
	switch event := s.rec.Str("event"); event {
	case "init":
		s.rec.Obj(event, &s.part)
		id, name := s.rec.Str("conversation_id"), s.part.Str("model")
		if c := s.found[id]; id == "" || name == "" {
			drift = "init record missing conversation_id or init.model"
		} else {
			c.init = name
			s.found[id] = c
		}
	case "step_update":
		s.rec.Obj(event, &s.part)
		id, step := s.part.Str("conversation_id"), s.part.Int("step_index")
		if c := s.found[id]; s.part.Bad == "" {
			c.step = max(c.step, step+1, 1)
			s.found[id] = c
		}
	case "result":
		s.rec.Obj(event, &s.part)
		drift = s.result()
	case "":
		return "record missing event discriminator", s.rec.Bad == ""
	default:
		return "", true // a new kind carries no usage
	}
	return drift, s.rec.Bad+s.part.Bad+s.use.Bad == ""
}

func (s *stream) result() (drift string) {
	id, status, turns, use := s.part.Str("conversation_id"), s.part.Str("status"), s.part.Int("num_turns"), &s.use
	reported := s.part.Obj("usage", use)
	u := streamUsage{use.Int("input_tokens"), use.Int("output_tokens"), use.Int("thinking_tokens"), use.Int("cache_read_tokens"), use.Int("total_tokens")}
	bad := min(u.InputTokens, u.OutputTokens, u.ThinkingTokens, u.CacheReadTokens) < 0 || u.TotalTokens != u.InputTokens+u.OutputTokens || u.ThinkingTokens > u.OutputTokens
	for _, key := range []string{"input_tokens", "output_tokens", "thinking_tokens", "cache_read_tokens", "total_tokens"} {
		bad = bad || use.Get(key) == nil || use.Get(key).Null()
	}
	c := s.found[id]
	switch {
	case s.part.Bad+use.Bad != "":
		return ""
	case id == "" || status == "" || turns <= 0 || !reported && strings.EqualFold(status, "SUCCESS"):
		return "result record missing conversation_id, status, num_turns, or usage"
	case !reported:
		return ""
	case c.init == "":
		return "result record has no matching init.model"
	case bad:
		return "result record has missing, negative or contradictory usage counters"
	}
	c.Model, c.NumTurns, c.Usage, c.last = c.init, turns, u, c.step
	s.found[id] = c
	return ""
}

// collectStream reads a capture from its first record, which lines holds already.
func collectStream(lines *tail.Lines, src adapter.Source, next *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	s := stream{found: make(map[string]conversation)}
	errs, skipped := []error(nil), 0
	for more := true; more && !lines.Long; more = lines.Next(context.Background()) {
		if drift, ok := s.add(lines.Raw); !ok && len(lines.Raw) > 0 {
			skipped++
		} else if drift != "" {
			errs = append(errs, fmt.Errorf("agy: incompatible stream %s: %s: %w", src.Path, drift, adapter.ErrSourceFormat))
		}
	}
	roots, now := strings.Split(cmp.Or(src.Meta[metaRoots], src.Meta["root"]), "\n"), time.Now().UTC()
	for _, id := range slices.Sorted(maps.Keys(s.found)) {
		c := s.found[id]
		if c.Usage == (streamUsage{}) {
			continue
		}
		raw, _ := json.Marshal(c)
		rest, ok, err := subtractTranscripts(model.AggregateSnapshot{
			Tool: model.ToolAgy, Key: id, Model: c.Model, Provider: model.ProviderGoogle,
			SessionID: id, Project: project, ObservedTime: now, SourcePath: src.Path, Raw: string(raw),
			InputTokens: c.Usage.InputTokens, OutputTokens: c.Usage.OutputTokens, CacheReadTokens: c.Usage.CacheReadTokens,
			ReasoningTokens: c.Usage.ThinkingTokens, TotalTokens: c.Usage.TotalTokens + c.Usage.CacheReadTokens}, roots, c.last)
		if err != nil {
			// Unknown coverage: hold the conversation back rather than count twice.
			errs = append(errs, fmt.Errorf("agy: read transcript of %s: %w", id, err))
		} else if ok {
			obs.Snapshots = append(obs.Snapshots, rest)
		}
	}
	scanErr := lines.Err()
	if lines.Long {
		scanErr = bufio.ErrTooLong
	}
	if scanErr == nil && errs == nil {
		obs.Checkpoint = next
	}
	return obs, problems(src.Path, skipped, scanErr, errs...)
}

func transcriptPath(root, id string) string { return filepath.Join(root, "brain", id, transcriptFile) }

// transcriptConversation returns the conversation id in a transcript path, or "".
func transcriptConversation(path string) string {
	dir, ok := strings.CutSuffix(path, transcriptFile)
	if parent, id := filepath.Split(dir); ok && filepath.Base(parent) == "brain" {
		return id
	}
	return ""
}

// transcriptRecord is one model call, and its JSON is the audit payload. The prompts,
// replies and thinking text have no field here. output_tokens includes the thinking.
type transcriptRecord struct {
	Type            string `json:"type"`
	StepIndex       int64  `json:"step_index"`
	CreatedAt       string `json:"created_at"`
	Model           string `json:"model"`
	ResponseID      string `json:"response_id"`
	InputTokens     int64  `json:"input_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
}

func (r transcriptRecord) total() int64 { return r.InputTokens + r.CacheReadTokens + r.OutputTokens }

// transcript is the countable content of one file. ONLY RECORDS WITH A response_id COUNT:
// a fork copies the records of its parent, and only this id stays the same in every copy.
type transcript struct {
	calls   []transcriptRecord
	skipped int  // damaged or oversized records
	partial bool // a call can be missing from calls: it is damaged or has no id
}

func readTranscript(r io.Reader) (t transcript, err error) {
	lines := tail.New(r, 0, maxStreamRecordBytes)
	defer lines.Close()
	var o jscan.Object
	for lines.Next(context.Background()) {
		if len(lines.Raw) == 0 && !lines.Long {
			continue
		}
		ok := o.Parse(lines.Raw)
		rec := transcriptRecord{o.Str("type"), o.Int("step_index"), o.Str("created_at"), o.Str("model"), o.Str("response_id"),
			o.Int("input_tokens"), o.Int("cache_read_tokens"), o.Int("output_tokens")}
		switch {
		case !ok || o.Bad != "" || min(rec.InputTokens, rec.CacheReadTokens, rec.OutputTokens) < 0:
			t.skipped, t.partial = t.skipped+1, true
		case strings.TrimSpace(rec.ResponseID) == "":
			t.partial = t.partial || rec.Type == "PLANNER_RESPONSE" || rec.total() > 0
		case rec.total() > 0:
			t.calls = append(t.calls, rec)
		}
	}
	return t, lines.Err()
}

func collectTranscript(f io.Reader, conversation string, next *model.SourceCheckpoint) (adapter.Observation, error) {
	t, err := readTranscript(f)
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("agy: read %s: %w", next.SourcePath, err)
	}
	events := make([]model.UsageEvent, len(t.calls))
	for i, rec := range t.calls {
		raw, _ := json.Marshal(rec)
		events[i] = model.UsageEvent{
			Tool: model.ToolAgy, Model: rec.Model, Provider: model.ProviderGoogle, SessionID: conversation, Project: project,
			EventTime:   cmp.Or(jscan.ParseTime(rec.CreatedAt), time.Unix(0, next.MTimeNS).UTC()),
			InputTokens: rec.InputTokens, OutputTokens: rec.OutputTokens, CacheReadTokens: rec.CacheReadTokens, TotalTokens: rec.total(),
			RequestID: rec.ResponseID, SourcePath: next.SourcePath, DedupKey: model.ToolAgy + "|" + rec.ResponseID,
			Kind: model.KindUsage, Raw: string(raw)}
	}
	return adapter.Observation{Events: events, Checkpoint: next}, problems(next.SourcePath, t.skipped, nil)
}

// subtractTranscripts removes from a cumulative snapshot the calls that the transcripts of
// the conversation report themselves, below the step limit of the result if there is one.
// The remainder does not change while the conversation grows, so the ledger never sees the
// counter fall. ok is false when nothing remains.
func subtractTranscripts(s model.AggregateSnapshot, roots []string, limit int64) (rest model.AggregateSnapshot, ok bool, err error) {
	seen, complete := make(map[string]bool), false
	for _, root := range roots {
		if root == "" || s.SessionID != filepath.Base(s.SessionID) {
			break // the id is no directory name, so no transcript can exist
		}
		path := transcriptPath(root, s.SessionID)
		fi, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
			continue // an open of a named pipe would block
		}
		f, err := os.Open(path) // it reports a failure of the stat again
		if err != nil {
			return s, false, err
		}
		t, err := readTranscript(f)
		f.Close()
		if err != nil {
			return s, false, err
		}
		complete = complete || !t.partial
		for _, call := range t.calls {
			if (limit == 0 || call.StepIndex < limit) && !seen[call.ResponseID] {
				seen[call.ResponseID] = true
				s.InputTokens -= call.InputTokens
				s.CacheReadTokens -= call.CacheReadTokens
				s.OutputTokens -= call.OutputTokens
			}
		}
	}
	if len(seen) == 0 || complete {
		return s, len(seen) == 0, nil
	}
	s.InputTokens, s.CacheReadTokens, s.OutputTokens = max(s.InputTokens, 0), max(s.CacheReadTokens, 0), max(s.OutputTokens, 0)
	s.ReasoningTokens = min(s.ReasoningTokens, s.OutputTokens)
	s.TotalTokens = s.InputTokens + s.CacheReadTokens + s.OutputTokens
	return s, s.TotalTokens > 0, nil
}
