// Package pi reads two harnesses that share one session format: Pi
// (@earendil-works/pi-coding-agent) and OpenClaw. A session is an append-only
// JSONL file, below sessions/ for Pi and below agents/<id>/sessions/ for OpenClaw.
// OpenClaw 2026.8.1 and later keeps the same entries in a database: openclawdb.go.
//
// Usage is on assistant messages, on the entries of a compaction or a branch
// summary, on the cache refresh of Pi 0.86.0 and on the compaction attempt of
// OpenClaw. Input, output, cache reads and cache writes are disjoint, and
// reasoning is a part of the output. A tool call is in the same record as the
// usage that paid for it.
//
// A fork copies the entries of its parent to a file with a new session id. So no
// key has the session in it, and the copies count once.
package pi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// These variables move what the adapters read. A supervised install does not get
// the environment of the shell, so its installer must know them. Each lookup below
// names its constant at the os.Getenv call, because a test searches for them.
const (
	// AgentDirEnv moves the agent directory of Pi, which holds sessions/. OpenClaw
	// uses it when OpenClawAgentDirEnv is not set.
	AgentDirEnv = "PI_CODING_AGENT_DIR"
	// SessionDirEnv names the sessions directory of Pi itself.
	SessionDirEnv = "PI_CODING_AGENT_SESSION_DIR"
	// OpenClawStateDirEnv names the state root of OpenClaw.
	OpenClawStateDirEnv = "OPENCLAW_STATE_DIR"
	// OpenClawHomeEnv replaces the home directory that holds .openclaw.
	OpenClawHomeEnv = "OPENCLAW_HOME"
	// OpenClawAgentDirEnv moves the directory of one agent. Its sessions are beside
	// it.
	OpenClawAgentDirEnv = "OPENCLAW_AGENT_DIR"
	// OpenClawConfigPathEnv names the config file, which can move an agent. It is
	// not read here.
	OpenClawConfigPathEnv = "OPENCLAW_CONFIG_PATH"
	// OpenClawProfileEnv moves the state root to ~/.openclaw-<name>. It is not read
	// here: discovery lists all such roots.
	OpenClawProfileEnv = "OPENCLAW_PROFILE"
)

const (
	dirSessions = "sessions"
	agentDBName = "openclaw-agent.sqlite"
	// piStateVersion 1 knows usage entries and nested calls. A Pi file with an older
	// state is read once more, and its known rows keep their keys.
	piStateVersion = 1
	piStateEnd     = `"version":1}`
	maxLine        = math.MaxInt32
)

// Adapter reads the sessions of one harness. Read-only.
type Adapter struct {
	tool  string
	label string
}

// NewPi returns the adapter for Pi.
func NewPi() adapter.Adapter { return Adapter{tool: model.ToolPi, label: "Pi"} }

// NewOpenClaw returns the adapter for OpenClaw.
func NewOpenClaw() adapter.Adapter { return Adapter{tool: model.ToolOpenClaw, label: "OpenClaw"} }

// ID returns the stable tool identifier.
func (a Adapter) ID() string { return a.tool }

// DisplayName returns the human-friendly name.
func (a Adapter) DisplayName() string { return a.label }

// Capabilities declares a vendor cost, which the harness records with each call,
// and exact activity.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool: a.tool, Cost: model.CostVendor, Activity: model.ActivityExact,
		Reasoning: model.ReasoningReportFor(a.tool), Tier: model.TierLive,
	}
}

// Discover lists the sessions, sorted by path. The trajectory of an OpenClaw run
// also ends in .jsonl. It repeats the usage of the session several times, with
// prompts and answers, so it is not a source.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	roots, isClaw := piRoots(cfg), a.tool == model.ToolOpenClaw
	if isClaw {
		roots = openClawRoots(cfg)
	}
	match := func(name string) bool {
		lower := strings.ToLower(name)
		return strings.HasSuffix(lower, ".jsonl") && !strings.HasSuffix(lower, ".trajectory.jsonl") || isClaw && name == agentDBName
	}
	srcs := find.Sources{Tool: a.tool, Class: model.EventLevel}
	for _, root := range roots {
		_ = find.Walk(ctx, root, match, func(path string, d fs.DirEntry) {
			label := " session " + adapter.FileStem(path)
			if d.Name() == agentDBName {
				label = " agent database " + path
			}
			srcs.Add(path, a.tool+label, nil)
		})
	}
	slices.SortFunc(srcs.List, func(a, b adapter.Source) int { return strings.Compare(a.Path, b.Path) })
	return srcs.List, nil
}

func piRoots(cfg adapter.DiscoverConfig) []string {
	if dir := strings.TrimSpace(os.Getenv(SessionDirEnv)); dir != "" {
		return []string{dir}
	}
	dir := strings.TrimSpace(os.Getenv(AgentDirEnv))
	if dir == "" {
		if cfg.Home != "" {
			dir = filepath.Join(cfg.Home, ".pi", "agent")
		}
		if dir = cfg.Root(model.ToolPi, dir); dir == "" {
			return nil
		}
	}
	return []string{filepath.Join(dir, dirSessions)}
}

// openClawRoots lists the directories below each state root that can hold
// sessions, and those of an agent that was moved.
func openClawRoots(cfg adapter.DiscoverConfig) (dirs []string) {
	var roots []string
	home := cmp.Or(strings.TrimSpace(os.Getenv(OpenClawHomeEnv)), cfg.Home)
	if state := strings.TrimSpace(os.Getenv(OpenClawStateDirEnv)); state != "" {
		roots = []string{state}
	} else if base := cfg.Root(model.ToolOpenClaw, ""); base != cfg.Home {
		roots = []string{base}
	} else if home != "" {
		roots, _ = filepath.Glob(filepath.Join(home, ".openclaw-*")) // the profiles
		roots = append(roots, filepath.Join(home, ".openclaw"))
	}
	for _, root := range roots {
		for _, name := range []string{"agents", dirSessions, "crestodian"} {
			dirs = append(dirs, filepath.Join(root, name))
		}
	}
	agent := strings.TrimSpace(os.Getenv(OpenClawAgentDirEnv))
	if agent == "" {
		agent = strings.TrimSpace(os.Getenv(AgentDirEnv))
	}
	if agent != "" {
		dirs = append(dirs, filepath.Dir(agent), agent)
	}
	return dirs
}

// ckptState is what a read that continues a session must know: the header, and
// the model for an entry that names none.
type ckptState struct {
	SessionID string `json:"session,omitempty"`
	Project   string `json:"project,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	Rejected  bool   `json:"rejected,omitempty"` // only in old checkpoints
	Version   int    `json:"version,omitempty"`
}

// Collect reads one session in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged session and continues a grown one at its
// offset. Any other change is a read from the start.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if a.tool == model.ToolOpenClaw && filepath.Base(src.Path) == agentDBName {
		return a.collectDB(ctx, src, cp)
	}
	if a.knows(cp) && tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	return tail.Open(a.tool, src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		return a.collectReader(ctx, src, cp, f, fi)
	})
}

// knows reports a checkpoint of a read that knew every entry.
func (a Adapter) knows(cp *model.SourceCheckpoint) bool {
	return cp != nil && (a.tool != model.ToolPi || strings.HasSuffix(cp.State, piStateEnd))
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo) (obs adapter.Observation, err error) {
	var start int64
	var state ckptState
	if a.knows(cp) && tail.Grown(cp, fi) && cp.Offset > 0 {
		if json.Unmarshal([]byte(cp.State), &state) == nil && !state.Rejected {
			start = cp.Offset
		} else {
			state = ckptState{}
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return obs, fmt.Errorf("%s: seek %s: %w", a.tool, src.Path, err)
	}
	var (
		p     parser
		errs  []error
		first = start == 0
		hold  bool // a bad usage entry keeps the old checkpoint
		lines = tail.New(f, start, maxLine)
	)
	defer lines.Close()
	for lines.Next(ctx) {
		if len(lines.Raw) == 0 || !first && ignored(lines.Raw) {
			continue
		}
		e, err := p.parse(lines.Raw, first)
		if err == nil {
			first = false
			a.apply(&obs, &state, e, src.Path)
			continue
		}
		if !lines.Whole {
			break // its writer can still complete it
		}
		errs = append(errs, fmt.Errorf("%s: %s at byte %d: %w", a.tool, src.Path, lines.Off, err))
		// A usage entry stands alone, so a bad one does not hide the later entries.
		alone := !first && e.kind == "usage"
		hold = hold || alone
		if !alone && errors.Is(err, adapter.ErrSourceFormat) {
			return obs, errors.Join(errs...)
		}
	}
	if err := cmp.Or(lines.Err(), ctx.Err()); err != nil {
		return obs, fmt.Errorf("%s: read %s: %w", a.tool, src.Path, err)
	}
	if first && lines.End() > 0 {
		errs = append(errs, fmt.Errorf("%s: %s: %w: missing session header", a.tool, src.Path, adapter.ErrSourceFormat))
	} else if !hold {
		if a.tool == model.ToolPi {
			state.Version = piStateVersion
		}
		text, _ := json.Marshal(state)
		obs.Checkpoint = tail.Checkpoint(a.tool, src.Path, fi, lines.End(), string(text))
	}
	return obs, errors.Join(errs...)
}

// ignored reports a message of the user or of a tool, which cannot change the
// ledger. Only its start is parsed, because the rest can be large.
func ignored(raw []byte) bool {
	_, role, ok := bytes.Cut(raw[:min(len(raw), 400)], []byte(`"message":{"role":"`))
	return ok && bytes.HasPrefix(raw, []byte(`{"type":"message",`)) &&
		(bytes.HasPrefix(role, []byte(`user"`)) || bytes.HasPrefix(role, []byte(`toolResult"`))) &&
		!bytes.Contains(raw, []byte(`nestedCalls`)) && !bytes.Contains(raw, []byte(`"role":"assistant"`))
}

// entry is what the ledger can need of one line. It has no member for a text, an
// argument, a result or a summary, so none of these becomes a value.
type entry struct {
	kind, id, stamp, cwd string
	provider, model      string
	at                   time.Time
	copied               bool // OpenClaw wrote it again, and the original also counts
	damaged              bool // it is not valid, or a member has a wrong type
	call                 request
	tools                []toolCall // calls of the message
	nested               []toolCall // calls that a tool made itself
}

type toolCall struct{ id, name string }

// request is the model call that an entry reports.
type request struct {
	given                                 bool
	provider, model, api                  string
	responseModel, responseID, stopReason string
	at                                    int64 // time of the response in milliseconds
	n                                     [8]int64
	has                                   [8]bool
	cost                                  float64
	partial                               bool // the cost misses some of the tokens
	unavailable                           bool // the counts are estimates of OpenClaw
}

const (
	input = iota
	output
	cacheRead
	cacheWrite
	cacheWrite1h // a part of cacheWrite
	total
	reasoning
	reasoningTokens // the same, in the native transports of OpenClaw
)

var counters = [8]string{"input", "output", "cacheRead", "cacheWrite", "cacheWrite1h", "totalTokens", "reasoning", "reasoningTokens"}

// parser reads entries. Its objects are reused.
type parser struct {
	line, message, data, use, cost, report, block jscan.Object

	words map[string]string // names by their raw text
}

// word returns a string member. A session repeats few names, so each is kept.
func (p *parser) word(o *jscan.Object, key string) string {
	v := o.Get(key)
	w, ok := p.words[string(v)]
	if !ok {
		if p.words == nil {
			p.words = map[string]string{}
		}
		if w = o.Str(key); w != "" {
			p.words[string(v)] = w
		}
	}
	return w
}

// parse reads one line. The error is adapter.ErrSourceFormat when a member that the
// ledger needs is missing or has another type. A line that is damaged, or an entry
// that has nothing to count, gives another error.
func (p *parser) parse(raw []byte, first bool) (e entry, err error) {
	o, m := &p.line, &p.message
	if !o.Parse(raw) && string(raw) != "null" {
		e.damaged = true
		return e, errors.New("malformed record")
	}
	missing := ""
	need := func(what string, ok bool) {
		if !ok && missing == "" {
			missing = what
		}
	}
	e.kind, e.id, e.stamp = p.word(o, "type"), o.Str("id"), o.Str("timestamp")
	e.at, e.copied = jscan.ParseTime(e.stamp), o.Str("supersedesEntryId") != ""
	o.Obj("message", m)
	role := p.word(m, "role")
	need("type=session", !first || e.kind == "session")
	need("type=message", e.kind == "message" || role != "assistant")
	switch e.kind {
	case "session":
		e.cwd = o.Str("cwd")
		need("session.id", e.id != "")
		need("session.timestamp", !e.at.IsZero())
		need("session.cwd", e.cwd != "")
	case "message":
		need("message.role", role != "")
		if role != "assistant" {
			e.nested = p.nested(role)
			break
		}
		e.call = request{
			provider: p.word(m, "provider"), model: p.word(m, "model"), api: p.word(m, "api"), stopReason: p.word(m, "stopReason"),
			responseModel: p.word(m, "responseModel"), responseID: m.Str("responseId"), at: millis(m.Get("timestamp")),
		}
		p.usage(m, &e.call)
		need("message.usage", e.call.given)
		e.tools = p.tools(m.Get("content"))
	case "model_change":
		e.provider, e.model = p.word(o, "provider"), p.word(o, "modelId")
	case "compaction", "branch_summary":
		p.usage(o, &e.call) // it names no model: see apply
	case "usage":
		// Other kinds come from extensions. They repeat the usage of a sub-agent that
		// has its own session.
		source := p.word(o, "kind")
		need("kind", source != "")
		if source == "cache_warm" {
			e.call = request{provider: p.word(o, "provider"), model: p.word(o, "model")}
			p.usage(o, &e.call)
			need("usage", e.call.given)
		}
	case "custom":
		if p.word(o, "customType") == "openclaw.compaction-attempt" {
			e.call = p.attempt(o.Get("data"))
		}
	}
	if e.call.given && e.kind != "custom" {
		need("usage entry.id", e.id != "")
		need("usage entry.timestamp", !e.at.IsZero())
		need("usage.input/output", e.call.has[input] && e.call.has[output])
	}
	bad := cmp.Or(o.Bad, m.Bad)
	switch e.damaged = bad != ""; {
	case bad != "" && (first || e.kind == "session" || e.kind == "message" || e.kind != "usage" && (bad == "type" || e.call.given)):
		return e, fmt.Errorf("%w: incompatible %s", adapter.ErrSourceFormat, bad)
	case bad != "":
		return e, fmt.Errorf("malformed record: incompatible %s", bad)
	case missing != "":
		return e, fmt.Errorf("%w: missing or incompatible %s", adapter.ErrSourceFormat, missing)
	}
	return e, nil
}

func present(v jscan.Value) bool { return len(v) > 0 && !v.Null() }

// usage reads the usage object of o.
func (p *parser) usage(o *jscan.Object, r *request) {
	r.given = present(o.Get("usage"))
	o.Obj("usage", &p.use)
	for i, key := range counters {
		v, ok := p.use.Get(key), false
		if r.n[i], ok = v.Int(); !ok && present(v) {
			o.Bad = "usage." + key
		}
		r.has[i] = ok
	}
	p.use.Obj("cost", &p.cost)
	p.use.Obj("usageReport", &p.report)
	r.partial, r.unavailable = p.cost.Str("status") == "partial", p.report.Str("state") == "unavailable"
	if v := p.cost.Get("total"); present(v) {
		var err error
		if r.cost, err = strconv.ParseFloat(string(v), 64); err != nil {
			p.cost.Bad = "cost.total"
		}
	}
	if bad := cmp.Or(p.use.Bad, p.cost.Bad, p.report.Bad); bad != "" {
		o.Bad = "usage." + bad
	}
}

// attempt reads the data of a compaction attempt of OpenClaw, which has the usage
// that its compaction entry does not have.
func (p *parser) attempt(data jscan.Value) request {
	p.data.Parse(data)
	r := request{provider: p.word(&p.data, "provider"), model: p.word(&p.data, "model"), at: millis(p.data.Get("timestamp"))}
	if p.usage(&p.data, &r); p.data.Bad != "" || !r.has[input] || !r.has[output] {
		return request{}
	}
	return r
}

// millis reads a time in milliseconds. It is zero for any other value.
func millis(v jscan.Value) int64 {
	if len(v) == 0 || v[0] == '"' {
		return 0
	}
	n, _ := v.Loose()
	return n
}

// tools reads the calls of a message. The content of a user message can be a
// string, and one unknown block hides the others.
func (p *parser) tools(content jscan.Value) (out []toolCall) {
	for item := range content.Items() {
		if item.Null() {
			continue
		}
		b := &p.block
		ok := b.Parse(item)
		c, space := toolCall{b.Str("id"), p.word(b, "name")}, p.word(b, "namespace")
		if kind := p.word(b, "type"); !ok || b.Bad != "" {
			return nil
		} else if kind != "toolCall" || c.name == "" {
			continue
		}
		if space != "" {
			c.name = space + "/" + c.name
		}
		out = append(out, c)
	}
	return out
}

// nested reads the calls that a tool made itself: a list on a result of Pi, or
// one custom message of OpenClaw.
func (p *parser) nested(role string) (out []toolCall) {
	m, d, b := &p.message, &p.data, &p.block
	if role == "custom" && p.word(m, "customType") == "openclaw.nested-tool.v1" {
		d.Parse(m.Get("details"))
		c := toolCall{d.Str("toolCallId"), p.word(d, "toolName")}
		run := d.Str("runId")
		if d.Bad == "" && c.id != "" {
			return []toolCall{{run + "/" + c.id, c.name}}
		}
	} else if role == "toolResult" && m.Obj("nestedCalls", d) {
		for item := range d.Get("calls").Items() {
			ok := b.Parse(item) || item.Null()
			if c := (toolCall{b.Str("id"), p.word(b, "name")}); c.id != "" {
				out = append(out, c)
			}
			if !ok || b.Bad != "" {
				m.Bad = "nestedCalls"
			}
		}
	}
	return out
}

// apply adds the rows of one entry and follows the session.
func (a Adapter) apply(obs *adapter.Observation, state *ckptState, e entry, path string) {
	if e.copied {
		return
	}
	r := e.call
	switch e.kind {
	case "session":
		state.SessionID, state.Project = e.id, e.cwd
	case "model_change":
		state.Provider, state.Model = cmp.Or(e.provider, state.Provider), cmp.Or(e.model, state.Model)
	case "message":
		for _, c := range e.nested {
			if c.name != "" { // the response does not have them, so no usage pays for them
				obs.Activity = append(obs.Activity, a.activity(e, state, c, path))
			}
		}
		fallthrough
	case "compaction", "branch_summary":
		r.provider, r.model = cmp.Or(r.provider, state.Provider), cmp.Or(r.model, state.Model)
	}
	if !r.given {
		return
	}
	ev, ok := a.event(e, r, state, path)
	if !ok {
		return
	}
	key := ev.DedupKey
	if r.unavailable && (e.kind == "message" || e.kind == "custom") {
		ev.DedupKey = "" // the calls are real, but the usage is not
	} else {
		obs.Events = append(obs.Events, ev)
	}
	for i, c := range e.tools {
		if c.id == "" {
			sum := sha256.Sum256([]byte(key + "|" + strconv.Itoa(i) + "|" + c.name))
			c.id = fmt.Sprintf("%x", sum[:12])
		}
		row := a.activity(e, state, c, path)
		row.Model, row.MessageID, row.UsageDedupKey, row.TurnSeq, row.CallsInTurn = r.model, r.responseID, ev.DedupKey, i, len(e.tools)
		obs.Activity = append(obs.Activity, row)
	}
}

func (a Adapter) activity(e entry, state *ckptState, c toolCall, path string) model.ActivityEvent {
	return model.ActivityEvent{
		Tool: a.tool, Kind: model.ActivityTool, Name: c.name, SessionID: state.SessionID, Project: state.Project,
		EventTime: e.at, CallsInTurn: 1, SourcePath: path, DedupKey: a.tool + "|call|" + c.id,
	}
}

// event builds one usage row. A failed call has only zeros, and gives none.
func (a Adapter) event(e entry, r request, state *ckptState, path string) (model.UsageEvent, bool) {
	n := r.n
	for i := range n {
		n[i] = max(n[i], 0)
	}
	n[total] = cmp.Or(n[total], n[input]+n[output]+n[cacheRead]+n[cacheWrite])
	if n[total] == 0 {
		return model.UsageEvent{}, false
	}
	// The key is older than reasoningTokens, so it does not know that count.
	keyed := min(n[reasoning], n[output])
	if a.tool == model.ToolOpenClaw && !r.has[reasoning] {
		n[reasoning] = n[reasoningTokens]
	}
	n[reasoning], n[cacheWrite1h] = min(n[reasoning], n[output]), min(n[cacheWrite1h], n[cacheWrite])
	raw, _ := json.Marshal(auditPayload{
		Entry: e.id, Type: e.kind, Timestamp: e.stamp, Session: state.SessionID, Provider: r.provider, Model: r.model,
		API: r.api, ResponseModel: r.responseModel, ResponseID: r.responseID, StopReason: r.stopReason,
		Input: n[input], Output: n[output], CacheRead: n[cacheRead], CacheWrite: n[cacheWrite], CacheWrite1h: n[cacheWrite1h],
		Reasoning: n[reasoning], TotalTokens: n[total], CostUSD: r.cost,
	})
	ev := model.UsageEvent{
		Tool: a.tool, Model: r.model, Provider: r.provider, SessionID: state.SessionID, Project: state.Project, EventTime: e.at,
		InputTokens: n[input], OutputTokens: n[output], CacheCreationTokens: n[cacheWrite], CacheReadTokens: n[cacheRead],
		ReasoningTokens: n[reasoning], TotalTokens: n[total], MessageID: r.responseID, SourcePath: path, Kind: model.KindUsage,
		CacheTTL: model.CacheWriteTTL{Ephemeral5m: n[cacheWrite] - n[cacheWrite1h], Ephemeral1h: n[cacheWrite1h]}, Raw: string(raw),
	}
	cost := int64(0)
	if usd := r.cost * 1e6; usd > 0 && !math.IsInf(usd, 0) {
		cost = int64(math.Round(usd))
	}
	// A zero cost mostly says that Pi has no price, so it is not stored.
	if cost > 0 && !r.partial {
		ev.SetCost(cost, a.tool+"-reported")
	}
	// An entry id is unique only in its file. The hash of the facts keeps two calls
	// with one id apart, and gives the copies of one call the same key.
	b := make([]byte, 0, 256)
	for _, s := range [...]string{e.kind, e.id, e.at.Format(time.RFC3339Nano), r.provider, r.model, r.api} {
		b = append(append(b, s...), '|')
	}
	for _, v := range [...]int64{n[input], n[output], n[cacheRead], n[cacheWrite], keyed, n[total], cost} {
		b = append(strconv.AppendInt(b, v, 10), '|')
	}
	sum := sha256.Sum256(b[:len(b)-1])
	ev.DedupKey = fmt.Sprintf("%s|%s|%x", a.tool, e.id, sum[:12])
	return ev, true
}

// auditPayload is the complete list of what UsageEvent.Raw keeps.
type auditPayload struct {
	Entry         string  `json:"entry"`
	Type          string  `json:"type"`
	Timestamp     string  `json:"timestamp,omitempty"`
	Session       string  `json:"session,omitempty"`
	Provider      string  `json:"provider,omitempty"`
	Model         string  `json:"model,omitempty"`
	API           string  `json:"api,omitempty"`
	ResponseModel string  `json:"responseModel,omitempty"`
	ResponseID    string  `json:"responseId,omitempty"`
	StopReason    string  `json:"stopReason,omitempty"`
	Input         int64   `json:"input"`
	Output        int64   `json:"output"`
	CacheRead     int64   `json:"cacheRead"`
	CacheWrite    int64   `json:"cacheWrite"`
	CacheWrite1h  int64   `json:"cacheWrite1h,omitempty"`
	Reasoning     int64   `json:"reasoning"`
	TotalTokens   int64   `json:"totalTokens"`
	CostUSD       float64 `json:"costUSD"`
}
