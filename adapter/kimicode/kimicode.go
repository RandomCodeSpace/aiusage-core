// Package kimicode reads the wire logs of Kimi Code, one per agent and session:
//
//	<home>/sessions/<workspace>/<session>/agents/<agent>/wire.jsonl
//
// THE MODEL TRAP. usage.record.model is the config ALIAS, not a model id. The id is
// in another record:
//
//	up to 2.5.x     the llm.request record before the usage
//	2.6.0 - 2.7.2   nowhere; the model stays unknown
//	2.7.3 - 2.10.0  turn.ended.modelSteps, after the usage
//	2.10.1 and up   the step.end loop event of the same step, and modelSteps
//
// Ledger rows cannot change, so usage waits until its model is known.
//
// THE DOUBLE-COUNT TRAP. step.end repeats the counters of a usage.record, and
// subagent.completed sums the log of the subagent. Only usage.record counts, and each one
// is a delta, whatever its usageScope.
package kimicode

import (
	"cmp"
	"context"
	"crypto/sha256"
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
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// HomeEnv moves the data root of Kimi Code, which is ~/.kimi-code without it.
const HomeEnv = "KIMI_CODE_HOME"

// DataDirEnv is an additional root that Kimi Code itself does not read.
const DataDirEnv = "KIMI_CODE_DATA_DIR"

const (
	fileWire                    = "wire.jsonl"
	fileWorkspace, fileProjects = "workspaces.json", "projects.json" // the second one since 2.5.0
	recMetadata, recLoopEvent   = "metadata", "context.append_loop_event"
	recRequest, recUsage        = "llm.request", "usage.record"
	recTurnPrompt, recTurnEnded = "turn.prompt", "turn.ended"
	legacy                      = "legacy" // the protocol version of a log without a header

	// pendingAge is how long an unchanged log can hold back usage that waits for its
	// model. A process that was killed in a step never names it.
	pendingAge = time.Hour
	// stateVersion changes when an older checkpoint lacks state to continue from its
	// offset. Version 1 added the aliases and the open request.
	stateVersion = 1
)

// maxRecord limits the memory for one line. It is a variable for the tests only.
var maxRecord = 64 << 20

// Adapter reads Kimi Code session wire logs. Read-only.
type Adapter struct{}

// New returns a Kimi Code adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolKimiCode }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Kimi Code" }

// Capabilities declares computed cost and no activity.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: model.ToolKimiCode, Cost: model.CostComputed, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(model.ToolKimiCode), Tier: model.TierLive}
}

// Discover locates every agent wire log under both environment roots, or else under the
// override or default root.
func (Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	srcs := find.Sources{Tool: model.ToolKimiCode, Class: model.EventLevel}
	roots := []string{strings.TrimSpace(os.Getenv(HomeEnv)), strings.TrimSpace(os.Getenv(DataDirEnv))}
	if roots[0]+roots[1] == "" {
		if roots[0] = strings.TrimSpace(cfg.Overrides[model.ToolKimiCode]); roots[0] == "" && cfg.Home != "" {
			roots[0] = filepath.Join(cfg.Home, ".kimi-code")
		}
	}
	for _, root := range slices.DeleteFunc(roots, func(root string) bool { return root == "" }) {
		sessions, projects := find.Sub(root, "sessions"), readProjects(root)
		_ = find.Walk(ctx, sessions, func(name string) bool { return name == fileWire }, func(path string, _ fs.DirEntry) {
			workspace, session, agent := parseIDs(sessions, path)
			label := "kimi-code session " + session
			if agent != "" && agent != "main" {
				label += " (" + agent + ")"
			}
			meta := map[string]string{"root": sessions, "session": session, "agent": agent, "workspace": workspace}
			if p := projects[workspace]; p != "" {
				meta["project"] = p
			}
			srcs.Add(path, label, meta)
		})
	}
	return srcs.List, nil
}

// parseIDs reads the names around the last "agents" directory of a path. Without one, the
// directory of the log names the session.
func parseIDs(root, path string) (workspace, session, agent string) {
	rel, _ := filepath.Rel(root, filepath.Dir(path))
	dirs := append([]string{"", ""}, strings.Split(filepath.ToSlash(rel), "/")...)
	for i := len(dirs) - 1; i > 1; i-- {
		if dirs[i] == "agents" {
			return dirs[i-2], dirs[i-1], append(dirs, "")[i+1]
		}
	}
	return "", strings.TrimPrefix(dirs[len(dirs)-1], "."), ""
}

// readProjects maps a workspace directory to its project root. The newer catalog wins.
func readProjects(root string) map[string]string {
	type entries map[string]struct{ Root string }
	out := make(map[string]string)
	for _, name := range []string{fileWorkspace, fileProjects} {
		path := filepath.Join(root, name)
		if !find.IsFile(path) {
			continue // a read of a named pipe would block for ever
		}
		var doc struct{ Workspaces, Projects entries }
		if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &doc) != nil {
			continue
		}
		for _, list := range []entries{doc.Workspaces, doc.Projects} {
			for id, w := range list {
				out[id] = cmp.Or(strings.TrimSpace(w.Root), out[id])
			}
		}
	}
	return out
}

// tokenUsage is the usage object of Kimi. The four counters add up, and output includes the
// thinking.
type tokenUsage struct {
	InputOther         int64  `json:"inputOther"`
	Output             int64  `json:"output"`
	InputCacheRead     int64  `json:"inputCacheRead"`
	InputCacheCreation int64  `json:"inputCacheCreation"`
	Source             string `json:"source"` // absent or "remote": the counts of the provider
}

// wireLine is the ALLOW-LIST of a request and a usage record. A field that could hold
// content must never appear here.
type wireLine struct {
	Type       string          `json:"type"`
	Time       int64           `json:"time"`       // unix milliseconds
	Model      string          `json:"model"`      // llm.request: the model id; usage.record: the ALIAS
	ModelAlias string          `json:"modelAlias"` // llm.request only
	TurnStep   json.RawMessage `json:"turnStep"`   // raw, so that a number is no format change
	AgentID    string          `json:"agentId"`    // only 2.0.0 and later write it
	UsageScope string          `json:"usageScope"` // "turn", "session" or "prediction"
	Usage      *tokenUsage     `json:"usage"`
}

// ckptState lets a tail read give a record the model and the dedup key of a full read.
type ckptState struct {
	Version         int               `json:"version,omitempty"`
	Model           string            `json:"model,omitempty"`      // of the last llm.request
	Alias           string            `json:"alias,omitempty"`      // of the last llm.request
	RequestKey      string            `json:"requestKey,omitempty"` // the identity of that request
	ProtocolVersion string            `json:"protocol_version,omitempty"`
	RequestOpen     bool              `json:"requestOpen,omitempty"` // its usage record has not come yet
	Aliases         map[string]string `json:"aliases,omitempty"`     // the last model id of each config alias
	Step            string            `json:"step,omitempty"`        // the open step as "turn.step"
	Waiting         bool              `json:"waiting,omitempty"`     // the offset is a usage record without its model
}

// learn replaces the map, because pending records keep older states.
func (s *ckptState) learn(alias, mdl string) {
	if alias != "" && mdl != "" && s.Aliases[alias] != mdl {
		s.Aliases = maps.Collect(maps.All(s.Aliases))
		s.Aliases[alias] = mdl
	}
}

// pending is one usage event that waits for its model.
type pending struct {
	event  int       // index in the events of this read
	offset int64     // start of the record: the next read resumes here
	state  ckptState // state before the record
	alias  string
	step   string // the step that it belongs to, or "" when no step can name it
}

// Collect reads one wire log in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged log, unless it holds usage that can wait no longer,
// and reads a grown one from the stored offset.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if tail.UnchangedPath(cp, src.Path) && !strings.Contains(cp.State, `"waiting":true`) {
		return adapter.Observation{}, nil
	}
	return tail.Open("kimicode", src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		return a.collectReader(ctx, src, cp, f, fi)
	})
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo) (obs adapter.Observation, err error) {
	settled := time.Since(fi.ModTime()) > pendingAge // no record can follow
	r, start := reader{src: src, mtime: fi.ModTime().UTC()}, int64(0)
	if cp != nil {
		var stored ckptState
		_ = json.Unmarshal([]byte(cp.State), &stored) // an unusable state has no version
		unchanged := tail.Unchanged(cp, fi)
		if unchanged && !(stored.Waiting && settled) {
			return obs, nil
		}
		// A checkpoint of an older adapter lacks state, so that log is read once more.
		if (unchanged || fi.Size() > cp.Size) && stored.Version == stateVersion && stored.ProtocolVersion != "" && resume(f, cp.Offset) {
			start, r.state = cp.Offset, stored
		}
	}
	r.state.Version, r.state.Waiting, r.recognized = stateVersion, false, start > 0
	lines := tail.New(f, start, maxRecord)
	defer lines.Close()
	// A last record without a newline counts if it is complete, and the offset stays before it.
	for lines.Next(ctx) && !lines.Torn() {
		if r.offset = lines.Off; lines.Long {
			r.damaged = append(r.damaged, fmt.Errorf("kimicode: wire record of %d bytes is too long", lines.Len))
		} else if len(lines.Raw) > 0 {
			r.record(lines.Raw)
		}
		r.nonempty = r.nonempty || lines.Long || len(lines.Raw) > 0
	}
	switch readErr := cmp.Or(lines.Err(), ctx.Err()); {
	case readErr != nil:
		err = fmt.Errorf("kimicode: read %s: %w", src.Path, readErr)
	case r.drift != "" || r.nonempty && !r.recognized:
		err = errors.Join(append(r.damaged, fmt.Errorf("kimicode: wire %w: missing or incompatible %s",
			adapter.ErrSourceFormat, cmp.Or(r.drift, "record anchors")))...)
	default:
		if err = errors.Join(r.damaged...); settled {
			r.settle(nil, true)
		}
		offset := lines.End()
		if len(r.waiting) > 0 {
			first, aliases := r.waiting[0], r.state.Aliases
			offset, r.state = first.offset, first.state
			r.state.Aliases, r.state.Waiting = aliases, true
		}
		state, _ := json.Marshal(r.state)
		obs.Checkpoint = tail.Checkpoint(model.ToolKimiCode, src.Path, fi, offset, string(state))
	}
	if obs.Events = r.events; len(r.waiting) > 0 {
		obs.Events = r.events[:r.waiting[0].event]
	}
	return obs, err
}

// resume moves f to a stored offset, or to the start if no complete line ends there.
func resume(f io.ReadSeeker, offset int64) bool {
	var b [1]byte
	_, err := f.Seek(offset-1, io.SeekStart)
	if err == nil {
		_, err = io.ReadFull(f, b[:])
	}
	if err != nil || b[0] != '\n' {
		_, _ = f.Seek(0, io.SeekStart)
	}
	return offset == 0 || err == nil && b[0] == '\n'
}

// reader folds the records of one log.
type reader struct {
	src                  adapter.Source
	mtime                time.Time
	state                ckptState
	events               []model.UsageEvent
	waiting              []pending // in file order
	offset               int64     // of the current record
	nonempty, recognized bool      // the log has a record, and one that this adapter knows
	rejected             bool      // the last request or header is unusable, so usage has no safe key
	drift                string    // the first field that is not compatible
	damaged              []error   // records that no later read can repair
	o, sub               jscan.Object
}

// settle gives each waiting record the model of its step. When no later record can name one,
// all settles the rest by their alias, or without a model.
func (r *reader) settle(models map[string]string, all bool) {
	r.waiting = slices.DeleteFunc(r.waiting, func(p pending) bool {
		mdl := models[p.step]
		if all {
			mdl = r.state.Aliases[p.alias]
		}
		r.events[p.event].Model = mdl
		r.state.learn(p.alias, mdl)
		return all || mdl != ""
	})
}

func (r *reader) record(raw []byte) {
	if !r.o.Parse(raw) && !jscan.Valid(raw) {
		r.damage(raw)
		return
	}
	typ, drift := r.o.Str("type"), ""
	header, alias := r.o.Get("protocol_version") != nil, r.o.Get("modelAlias") != nil
	switch {
	case typ == recMetadata:
		drift = r.metadata()
	case typ == recRequest || typ == recUsage:
		drift = r.accounting(typ)
	case typ == recTurnPrompt || typ == recTurnEnded:
		r.endTurn(r.o.Get("modelSteps"))
	case typ == "profile.bind" || typ == "config.update" || typ == "subagent.completed" || typ == recLoopEvent && r.loopEvent():
		// The first three carry an alias or a sum, but no usage of their own.
	case raw[0] != '{' || r.o.Bad != "" || header || alias || r.o.Get("usage") != nil:
		drift = "type"
	}
	r.drift = cmp.Or(r.drift, drift)
	r.rejected = r.rejected || drift != "" && (typ == recMetadata || typ == recRequest || header || alias)
}

// damage handles a record that is not JSON. The type is nearly always first and readable. A
// damaged prompt still ends the turn before it.
func (r *reader) damage(raw []byte) {
	typ := func(name string) bool { return strings.HasPrefix(string(raw), `{"type":"`+name+`"`) }
	if typ(recTurnPrompt) {
		r.endTurn(nil)
		return
	}
	if typ(recTurnEnded) || typ(recLoopEvent) && strings.Contains(string(raw), `"step.`) {
		r.state.Step = "" // the step that it named is not known
	}
	r.damaged = append(r.damaged, errors.New("kimicode: malformed wire record"))
}

func has(o *jscan.Object, key string) bool { v := o.Get(key); return v != nil && !v.Null() }

// metadata and accounting return what is incompatible, or "".
func (r *reader) metadata() string {
	version, _ := r.o.Str("protocol_version"), r.o.Int("created_at")
	if r.o.Bad != "" || strings.TrimSpace(version) == "" || version == legacy || !has(&r.o, "created_at") {
		return "metadata protocol_version/created_at"
	}
	r.state.ProtocolVersion, r.recognized = version, true
	return ""
}

func (r *reader) accounting(typ string) string {
	o, u, s := &r.o, &r.sub, &r.state
	reported := o.Obj("usage", u)
	ln := wireLine{typ, o.Int("time"), o.Str("model"), o.Str("modelAlias"), json.RawMessage(o.Get("turnStep")), o.Str("agentId"), o.Str("usageScope"),
		&tokenUsage{u.Int("inputOther"), u.Int("output"), u.Int("inputCacheRead"), u.Int("inputCacheCreation"), u.Str("source")}}
	in, out, create, read := has(u, "inputOther"), has(u, "output"), has(u, "inputCacheCreation"), has(u, "inputCacheRead")
	old := s.ProtocolVersion == "" || s.ProtocolVersion == legacy
	switch {
	case o.Bad+u.Bad != "":
		return typ + " " + cmp.Or(o.Bad, u.Bad)
	case typ == recRequest && strings.TrimSpace(ln.Model) == "":
		return "llm.request.model"
	case typ == recUsage && (!reported || old && !in && !out && !create && !read ||
		!old && (!in || !out || !create || !read && (ln.AgentID == "" || !omitsCacheRead(o.Get("usage"))))):
		return "usage.record.usage counters"
	}
	s.ProtocolVersion, r.recognized = cmp.Or(s.ProtocolVersion, legacy), true
	if typ == recUsage {
		r.usage(ln)
		return ""
	}
	r.settle(nil, true)
	s.RequestKey = fmt.Sprintf("%d|%s", ln.Time, string(ln.TurnStep)) // %s alone prints an absent step as null
	s.Model, s.Alias, s.RequestOpen, r.rejected = strings.TrimSpace(ln.Model), strings.TrimSpace(ln.ModelAlias), true, false
	s.learn(s.Alias, s.Model)
	return ""
}

func (r *reader) usage(ln wireLine) {
	before, u := r.state, *ln.Usage
	r.state.RequestOpen = false
	// A repaired log replays rejected usage with the right request. Zeros and the estimates
	// of Kimi are no counts from the provider.
	if r.rejected || u == (tokenUsage{Source: u.Source}) || u.Source != "" && u.Source != "remote" {
		return
	}
	ev := model.UsageEvent{
		// The provider stays empty: llm.request.provider names a wire protocol.
		Tool: model.ToolKimiCode, Model: before.Model, SessionID: r.src.Meta["session"], Project: r.src.Meta["project"],
		EventTime: time.UnixMilli(ln.Time).UTC(), SourcePath: r.src.Path, Kind: model.KindUsage,
		InputTokens: adapter.NonNeg(u.InputOther), OutputTokens: adapter.NonNeg(u.Output),
		CacheCreationTokens: adapter.NonNeg(u.InputCacheCreation), CacheReadTokens: adapter.NonNeg(u.InputCacheRead),
		DedupKey: dedupKey(ln, before, r.src.Meta["agent"])}
	if ev.TotalTokens = ev.ComputedTotal(); ln.Time <= 0 {
		ev.EventTime = r.mtime
	}
	alias := strings.TrimSpace(ln.Model)
	if ln.AgentID != "" && !(before.RequestOpen && (before.Alias == "" || before.Alias == alias)) {
		// No step names the model of a compaction or a prediction, so its alias is the link.
		p := pending{event: len(r.events), offset: r.offset, state: before, alias: alias}
		if ev.Model = before.Aliases[alias]; ln.UsageScope == "turn" {
			ev.Model, p.step = "", before.Step
		}
		if ev.Model == "" {
			r.waiting = append(r.waiting, p)
		}
	}
	r.events = append(r.events, ev)
}

// omitsCacheRead tells an omitted inputCacheRead (since 2.5.0) from a renamed or null one.
func omitsCacheRead(usage jscan.Value) bool {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(usage, &fields)
	for _, key := range []string{"inputOther", "output", "inputCacheCreation", "source"} {
		delete(fields, key)
	}
	return len(fields) == 0
}

// stepID accepts a turn as a string (loop events) or as a number (turn.ended).
func stepID(turn jscan.Value, step int64) string {
	return fmt.Sprintf("%s.%d", strings.Trim(string(turn), `"`), step)
}

// loopEvent applies a step event and reports false for any other. Only the end of the same
// step names a waiting record: the next one belongs to another request.
func (r *reader) loopEvent() bool {
	r.o.Obj("event", &r.sub)
	kind, id, mdl := r.sub.Str("type"), stepID(r.sub.Get("turnId"), r.sub.Int("step")), strings.TrimSpace(r.sub.Str("model"))
	if kind == "step.begin" && r.sub.Bad == "" {
		r.state.Step = id
	} else if kind == "step.end" && r.sub.Bad == "" {
		r.state.Step = ""
		r.settle(map[string]string{id: mdl}, false)
	}
	return strings.HasPrefix(kind, "step.")
}

// endTurn applies turn.ended, which names the steps of its turn, or the next turn.prompt.
// Nothing after it can name a model of that turn.
func (r *reader) endTurn(steps jscan.Value) {
	r.state.Step = ""
	models := make(map[string]string)
	for item := range steps.Items() {
		r.sub.Parse(item)
		id, role, mdl := stepID(r.o.Get("turnId"), r.sub.Int("step")), r.sub.Str("role"), r.sub.Str("model")
		// Role "subagent" names a child that ran inside the step.
		if role == "step" && r.sub.Bad == "" && models[id] == "" {
			models[id] = mdl
		}
	}
	r.settle(models, false)
	r.settle(nil, true)
}

// dedupKey hashes the content of a usage record, because it has no id. The session is left
// out: a fork copies the records under a new session id, but keeps the agent. A model that a
// later record names is left out too, so rows of older adapters keep their keys.
func dedupKey(ln wireLine, s ckptState, agent string) string {
	u := ln.Usage
	return fmt.Sprintf("%s|%x", model.ToolKimiCode, sha256.Sum256(fmt.Appendf(nil, "%s|%d|%s|%s|%s|%s|%s|%d|%d|%d|%d",
		agent, ln.Time, ln.UsageScope, ln.Model, s.Model, s.Alias, s.RequestKey, u.InputOther, u.Output, u.InputCacheRead, u.InputCacheCreation)))
}
