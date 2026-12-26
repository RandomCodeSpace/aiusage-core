// Package kimicode implements an event-level adapter for Kimi Code
// (MoonshotAI/kimi-code, MIT). Kimi Code keeps one append-only wire log per
// AGENT per session:
//
//	<home>/sessions/<workspace>/<session>/agents/<agent>/wire.jsonl
//
// The log is a mixed record stream (prompts, messages, loop events, config).
// Exactly two record types matter here: `llm.request`, written before every
// provider call, and `usage.record`, written after one returns.
//
// THE MODEL TRAP. `usage.record` carries a `model` field and it is NOT a model
// id: kimi records usage as `usage.record(request.modelAlias, ...)`, so the
// field holds the CONFIG ALIAS the profile was bound under — observed here as
// the literal `__kimi_env_model__`, the synthetic alias for an
// environment-configured profile. The real model id appears only on the
// `llm.request` record that preceded the call, which carries BOTH (`model`:
// `gemma4:31b-cloud`, `modelAlias`: `__kimi_env_model__`). Every usage record
// is therefore resolved against the nearest PRIOR request in the same file,
// and the carry-forward survives a tail read in the checkpoint. Taking the
// record's own field would file every session on this machine under one
// unpriceable pseudo-model.
//
// THE MODEL MOVED IN 2.6.0. That version stopped writing `llm.request`. The
// model id now comes AFTER the usage it belongs to:
//
//	2.6.0 - 2.7.2   nowhere in the log; the model stays unknown
//	2.7.3 - 2.10.0  turn.ended.modelSteps, one entry per step
//	2.10.1 and up   the step.end loop event of the same step (and modelSteps)
//
// A usage record without its own request therefore waits until one of these
// names its model (see pending). Ledger rows cannot change, so a row must not be
// stored before its model is known.
//
// THE DOUBLE-COUNT TRAP. The same token counts appear TWICE in the file: once
// as `usage.record`, and once inside the `context.append_loop_event` whose
// `event.type` is `step.end` (which also carries the provider `messageId`).
// They are one API response reported by two writers, not two calls. Only
// `usage.record` is read, because it is the complete stream — a compaction or
// title call records usage with `usageScope: "session"` and no loop step at
// all — and because counting both would exactly double every loop turn.
//
// SCOPE IS NOT CUMULATIVE. `usageScope` is `"turn"` or `"session"` and both are
// per-request DELTAS: kimi's own replayer folds every record with
// `addUsage(byScope[scope], rec.usage)` and `addUsage(byModel[model],
// rec.usage)`, i.e. it SUMS them. Every record is counted once, whatever its
// scope; filtering by scope would drop the compaction and summarisation calls
// that only ever arrive as `"session"`. Version 2.7.0 added `"prediction"` for
// prompt predictions, with the same meaning. `subagent.completed.usage` (2.1.0
// and up) IS a sum: it repeats the records of the subagent's own wire log, so it
// is never read.
//
// ESTIMATES ARE NOT USAGE. From 2.10.1, kimi writes its own estimate when the
// provider reports no counters, and marks it with `usage.source`. Older versions
// wrote zeros in that case. Both give no row: the provider counts are missing.
//
// PRIVACY. The wire log is full of content — system prompts, user input,
// message parts, tool arguments, tool schemas. None of it is decoded: the line
// struct names only counters, model ids, times and scopes, so encoding/json
// discards every other key as it parses and the content never becomes a value
// in this process. No raw audit payload is built either, so `privacy.no_raw` is
// satisfied by construction rather than by a switch.
package kimicode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// HomeEnv names the environment variable that moves the Kimi Code data root,
// and with it every session this adapter reads. Verified against the installed
// CLI (@moonshot-ai/kimi-code 0.36.1): `getDataDir()` returns
// `process.env.KIMI_CODE_HOME` when set and `~/.kimi-code` otherwise, and it is
// the ONLY variable that moves the sessions tree.
//
// Exported for the same reason claudecode.ConfigDirEnv is: what gets collected
// is decided here, not by the defaults, and a systemd unit does not inherit the
// installing shell's environment.
const HomeEnv = "KIMI_CODE_HOME"

// DataDirEnv is a second, lower-precedence root override.
//
// HONEST CAVEAT: kimi-code 0.36.1 does NOT read this variable — the bundle
// carries `KIMI_CODE_DATA_DIR_NAME`, a constant holding the string
// ".kimi-code", and no `process.env.KIMI_CODE_DATA_DIR` lookup anywhere. It is
// accepted here as an explicit operator override for installs that place the
// tree elsewhere, and it is exported so the supervision guard accounts for it
// like any other discovery variable. KIMI_DATA_DIR (the Kimi CLI variable named
// by ccusage) is deliberately NOT read: it belongs to the older, separate
// product and moves a tree this adapter does not parse.
const DataDirEnv = "KIMI_CODE_DATA_DIR"

const (
	dirSessions   = "sessions"
	dirAgents     = "agents"
	fileWire      = "wire.jsonl"
	fileWorkspace = "workspaces.json"
	fileProjects  = "projects.json" // replaced workspaces.json in 2.5.0

	recUsage      = "usage.record"
	recRequest    = "llm.request"
	recLoopEvent  = "context.append_loop_event"
	recTurnPrompt = "turn.prompt"
	recTurnEnded  = "turn.ended"

	scopeTurn = "turn"

	// pendingAge is how long an unchanged log can hold back usage that waits for
	// its model. A process that was killed in a step never names the model, and
	// its tokens must not be lost.
	pendingAge = time.Hour

	// stateVersion changes when an older checkpoint does not hold enough state to
	// continue from its offset. Version 1 added the aliases and the open request.
	stateVersion = 1
)

// maxRecord limits the memory for one line. A longer line is skipped and reported.
// It is a variable for the tests only.
var maxRecord = 64 << 20

// Adapter reads Kimi Code session wire logs. Read-only.
type Adapter struct{}

// New returns a Kimi Code adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolKimiCode }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Kimi Code" }

// Capabilities declares what this project can say about Kimi Code.
//
// Cost is COMPUTED: nothing here calls SetCost. There is NO activity at all —
// this adapter references model.ActivityEvent nowhere, so its surface exposes
// usage and nothing else.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool:      model.ToolKimiCode,
		Cost:      model.CostComputed,
		Activity:  model.ActivityNone,
		Reasoning: model.ReasoningReportFor(model.ToolKimiCode),
		Tier:      model.TierLive,
	}
}

// roots returns the Kimi Code data roots to scan, in precedence order. Both
// environment variables are honoured when both are set: they name directories,
// and scanning one extra directory is cheaper than silently collecting nothing
// because the operator spelled the override the other way.
func (a Adapter) roots(cfg adapter.DiscoverConfig) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	add(os.Getenv(HomeEnv))
	add(os.Getenv(DataDirEnv))
	if len(out) > 0 {
		return out
	}
	def := ""
	if cfg.Home != "" {
		def = filepath.Join(cfg.Home, ".kimi-code")
	}
	add(cfg.Root(model.ToolKimiCode, def))
	return out
}

// Discover locates every agent wire log under each root. The tree is
// <root>/sessions/<workspace>/<session>/agents/<agent>/wire.jsonl, and SUBAGENTS
// get their own directory beside `main` — each agent owns its own recorder, so
// a scan restricted to `main` would drop every subagent's tokens.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	seen := make(map[string]struct{})
	var srcs []adapter.Source

	for _, root := range a.roots(cfg) {
		sessions := filepath.Join(root, dirSessions)
		if !adapter.IsDir(sessions) {
			sessions = root
		}
		if !adapter.IsDir(sessions) {
			continue
		}
		workspaces := readWorkspaces(root)

		_ = filepath.WalkDir(sessions, func(path string, d fs.DirEntry, err error) error {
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
			if d.IsDir() || d.Name() != fileWire {
				return nil
			}
			if !adapter.WalkEntryIsFile(d, path) {
				return nil
			}
			if _, dup := seen[path]; dup {
				return nil
			}
			seen[path] = struct{}{}

			ids := parseIDs(sessions, path)
			label := "kimi-code session " + ids.session
			if ids.agent != "" && ids.agent != "main" {
				label += " (" + ids.agent + ")"
			}
			meta := map[string]string{
				"root":      sessions,
				"session":   ids.session,
				"agent":     ids.agent,
				"workspace": ids.workspace,
			}
			if p := workspaces[ids.workspace]; p != "" {
				meta["project"] = p
			}
			srcs = append(srcs, adapter.Source{
				Tool:  model.ToolKimiCode,
				Class: model.EventLevel,
				Path:  path,
				Label: label,
				Meta:  meta,
			})
			return nil
		})
	}
	return srcs, nil
}

// sourceIDs are the identities carried by a wire log's path.
type sourceIDs struct {
	workspace string // workspace directory (wd_kimi_...)
	session   string // session directory (session_<uuid>) — the session id
	agent     string // agent directory ("main" or a subagent id)
}

// parseIDs recovers the workspace/session/agent identities from a wire log
// path. It anchors on the literal "agents" directory rather than on a fixed
// depth, so a tree that grows another level above the workspace still resolves.
func parseIDs(root, path string) sourceIDs {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	var ids sourceIDs
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != dirAgents {
			continue
		}
		if i+1 < len(parts)-1 {
			ids.agent = parts[i+1]
		}
		if i-1 >= 0 {
			ids.session = parts[i-1]
		}
		if i-2 >= 0 {
			ids.workspace = parts[i-2]
		}
		return ids
	}
	// No "agents" anchor: fall back to the containing directory name, which is
	// the most specific identity the path still offers.
	if len(parts) >= 2 {
		ids.session = parts[len(parts)-2]
	}
	return ids
}

// readWorkspaces maps a workspace directory id to the project root it was
// opened on, from <root>/workspaces.json and its successor projects.json. The
// successor wins: kimi leaves the old file behind after it migrates it. A missing
// or malformed file is not an error: the project dimension is then simply unknown
// for that root.
func readWorkspaces(root string) map[string]string {
	type entry struct {
		Root string `json:"root"`
	}
	out := make(map[string]string)
	for _, name := range []string{fileWorkspace, fileProjects} {
		path := filepath.Join(root, name)
		if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
			continue // a read of a named pipe would block for ever
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc struct {
			Workspaces map[string]entry `json:"workspaces"`
			Projects   map[string]entry `json:"projects"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			continue
		}
		for _, entries := range []map[string]entry{doc.Workspaces, doc.Projects} {
			for id, w := range entries {
				if r := strings.TrimSpace(w.Root); r != "" {
					out[id] = r
				}
			}
		}
	}
	return out
}

// tokenUsage is kimi's TokenUsage, verbatim and complete. Verified against the
// installed CLI: `emptyUsage()` and `addUsage()` name these four fields and no
// others, and `inputTotal(u) = inputOther + inputCacheRead + inputCacheCreation`
// — so inputOther EXCLUDES both cache buckets and the components are additive,
// Anthropic-style. There is no reasoning/thinking counter anywhere in the
// shape: kimi streams thinking as `think` content parts, and whatever they cost
// is already inside `output`. From 2.5.0 the writer omits inputCacheRead when the
// provider does not report it.
type tokenUsage struct {
	InputOther         int64 `json:"inputOther"`
	Output             int64 `json:"output"`
	InputCacheRead     int64 `json:"inputCacheRead"`
	InputCacheCreation int64 `json:"inputCacheCreation"`

	Source string `json:"source"` // absent or "remote": the provider's counts
}

func (t tokenUsage) zero() bool {
	return t.InputOther == 0 && t.Output == 0 && t.InputCacheRead == 0 && t.InputCacheCreation == 0
}

// wireLine is the ALLOW-LIST decode of one wire record. Every field here is a
// counter, an identifier, a time or an enum; there is no field that a prompt, a
// message, a tool argument or a tool schema could be decoded into, so
// encoding/json drops all of them while parsing. Adding a field to this struct
// is the only way content could ever reach this package
// (TestWireDecodeIsAnAllowList).
type wireLine struct {
	Type string `json:"type"`
	Time int64  `json:"time"` // unix milliseconds, stamped by the writer

	// Model means DIFFERENT THINGS on the two records this adapter reads: on
	// `llm.request` it is the real provider model id, on `usage.record` it is
	// the config alias. Never read it without checking Type first.
	Model string `json:"model"`

	ModelAlias string `json:"modelAlias"` // llm.request: the alias Model was bound under
	// TurnStep is decoded raw because kimi writes it as a string ("0.1") and a
	// typed decode would drop the whole record — and with it the model
	// carry-forward — if a later version wrote a number instead.
	TurnStep json.RawMessage `json:"turnStep"`

	AgentID string `json:"agentId"` // only 2.0.0 and later write it

	UsageScope string      `json:"usageScope"` // usage.record: "turn" | "session" | "prediction"
	Usage      *tokenUsage `json:"usage"`      // usage.record: the counters
}

var (
	markerUsage   = []byte(recUsage)
	markerRequest = []byte(recRequest)
	markerStep    = []byte(`"step.`) // step.begin and step.end
)

func lineIsInteresting(raw []byte) bool {
	return bytes.Contains(raw, markerUsage) || bytes.Contains(raw, markerRequest)
}

// ckptState is the per-file parse state persisted in the checkpoint. It exists
// entirely for the model join: a tail read that started after the last
// `llm.request` would otherwise resolve every following usage record against
// nothing, changing both the reported model AND the dedup key of records the
// full read had already keyed differently.
type ckptState struct {
	Version         int    `json:"version,omitempty"`          // stateVersion of the writer
	Model           string `json:"model,omitempty"`            // last llm.request.model (the REAL id)
	Alias           string `json:"alias,omitempty"`            // last llm.request.modelAlias
	RequestKey      string `json:"requestKey,omitempty"`       // that request's identity
	ProtocolVersion string `json:"protocol_version,omitempty"` // "legacy" for headerless records

	// RequestOpen is true between a request and its usage record. Only then does
	// Model name the model of the next record from a 2.x writer.
	RequestOpen bool `json:"requestOpen,omitempty"`
	// Aliases holds the last model id seen for each config alias. It is replaced,
	// never changed in place, because pending records keep older states.
	Aliases map[string]string `json:"aliases,omitempty"`
	// Step is the open step as "turn.step", empty between two steps.
	Step string `json:"step,omitempty"`
	// Waiting marks a checkpoint whose offset is a usage record that waits for its
	// model, and not the end of the file.
	Waiting bool `json:"waiting,omitempty"`
}

// names reports whether the open request is the one that a usage record belongs to.
func (s ckptState) names(alias string) bool {
	return s.RequestOpen && (s.Alias == "" || s.Alias == strings.TrimSpace(alias))
}

// learn records which model an alias stands for.
func (s *ckptState) learn(alias, mdl string) {
	if alias == "" || mdl == "" || s.Aliases[alias] == mdl {
		return
	}
	next := make(map[string]string, len(s.Aliases)+1)
	for k, v := range s.Aliases {
		next[k] = v
	}
	next[alias] = mdl
	s.Aliases = next
}

// pending is one usage event that waits for its model.
type pending struct {
	event  int       // index in the events of this read
	offset int64     // start of the record: the read resumes here
	state  ckptState // state before the record
	alias  string
	scope  string
	step   string // the step it belongs to, empty if step.begin is missing
}

// modelWait holds the pending records of one read, in file order.
type modelWait struct {
	events []model.UsageEvent
	list   []pending
}

// ready returns the events before the first one that still waits.
func (w *modelWait) ready() []model.UsageEvent {
	if len(w.list) > 0 {
		return w.events[:w.list[0].event]
	}
	return w.events
}

// settle names the model of every pending record that pick accepts.
func (w *modelWait) settle(state *ckptState, pick func(pending) (string, bool)) {
	kept := w.list[:0]
	for _, p := range w.list {
		mdl, ok := pick(p)
		if !ok {
			kept = append(kept, p)
			continue
		}
		w.events[p.event].Model = mdl
		state.learn(p.alias, mdl)
	}
	w.list = kept
}

// flush settles all records that no later record can name. The alias may be known
// from another step; if not, the model is unknown.
func (w *modelWait) flush(state *ckptState) {
	w.settle(state, func(p pending) (string, bool) { return state.Aliases[p.alias], true })
}

// step applies a step.begin or step.end loop event. Only the end of the same step
// names the model of a waiting record: if one step.end is missing, the next one
// belongs to another request. Decoding stops at the names below: the event also
// holds message content.
func (w *modelWait) step(raw []byte, state *ckptState) {
	var ln struct {
		Event struct {
			Type  string          `json:"type"`
			Turn  json.RawMessage `json:"turnId"`
			Step  int64           `json:"step"`
			Model string          `json:"model"`
		} `json:"event"`
	}
	if json.Unmarshal(raw, &ln) != nil {
		return
	}
	id := stepID(ln.Event.Turn, ln.Event.Step)
	switch ln.Event.Type {
	case "step.begin":
		state.Step = id
	case "step.end":
		state.Step = ""
		if mdl := strings.TrimSpace(ln.Event.Model); mdl != "" {
			w.settle(state, func(p pending) (string, bool) { return mdl, p.scope == scopeTurn && p.step == id })
		}
	}
}

// stepID joins a turn and a step. Loop events write the turn as a string and
// turn.ended writes it as a number.
func stepID(turn json.RawMessage, step int64) string {
	return strings.Trim(string(turn), `"`) + "." + strconv.FormatInt(step, 10)
}

// turnEnd applies turn.ended. Nothing after it can name a model of this turn.
func (w *modelWait) turnEnd(raw []byte, state *ckptState) {
	state.Step = ""
	if len(w.list) == 0 {
		return
	}
	var ln struct {
		Turn       json.RawMessage `json:"turnId"`
		ModelSteps []struct {
			Step  int64  `json:"step"`
			Role  string `json:"role"`
			Model string `json:"model"`
		} `json:"modelSteps"`
	}
	if json.Unmarshal(raw, &ln) == nil {
		w.settle(state, func(p pending) (string, bool) {
			for _, s := range ln.ModelSteps {
				// Role "subagent" names a child that ran inside the step.
				if s.Role == "step" && p.scope == scopeTurn && stepID(ln.Turn, s.Step) == p.step && s.Model != "" {
					return s.Model, true
				}
			}
			return "", false
		})
	}
	w.flush(state)
}

// Collect reads one wire log in full and returns its usage events.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental reads only what is new since cp: an unchanged size+mtime
// skips the file entirely, unless it holds usage that waited long enough for its
// model; growth tail-reads from the stored offset with the persisted model
// carry-forward; any shrink or same-size rewrite re-reads from zero, and so does
// growth that moved the stored offset into the middle of a line. Kimi does
// rewrite a wire log in place — a forked session is truncated at a turn, and a
// wire-protocol migration rewrites the whole file — so the shrink path is real,
// not theoretical; re-derived dedup keys collapse in the store. A nil cp is a
// full read.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	f, err := os.Open(src.Path) // read-only
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("kimicode: open %s: %w", src.Path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("kimicode: stat %s: %w", src.Path, err)
	}
	return a.collectReader(ctx, src, cp, f, fi)
}

func (a Adapter) collectReader(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint, f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
	size := fi.Size()
	mtimeNS := fi.ModTime().UnixNano()

	var (
		start int64
		state ckptState
	)
	// An old log gets no more records that could name a model.
	settled := time.Since(fi.ModTime()) > pendingAge
	if cp != nil {
		var stored ckptState
		if json.Unmarshal([]byte(cp.State), &stored) != nil {
			stored = ckptState{}
		}
		unchanged := cp.Size == size && cp.MTimeNS == mtimeNS
		if unchanged && !(stored.Waiting && settled) {
			return adapter.Observation{}, nil // skip, keep stored checkpoint
		}
		// A checkpoint of an older adapter lacks state that the tail can need.
		// Read the file once more: the keys are the same, so no row counts twice.
		if (unchanged || size > cp.Size) && stored.Version == stateVersion && stored.ProtocolVersion != "" &&
			cp.Offset >= 0 && cp.Offset <= size && endsLine(f, cp.Offset) {
			start, state = cp.Offset, stored
		}
	}
	state.Version, state.Waiting = stateVersion, false
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return adapter.Observation{}, fmt.Errorf("kimicode: seek %s: %w", src.Path, err)
		}
	}

	var (
		wait           modelWait
		consumed       = start
		mtime          = fi.ModTime().UTC()
		r              = bufio.NewReaderSize(f, 64*1024)
		recognized     = start > 0
		nonempty       bool
		formatErr      error
		parseErr       error
		requestInvalid bool
	)

	for {
		if ctx.Err() != nil {
			return adapter.Observation{Events: wait.ready()}, ctx.Err()
		}
		raw, length, rerr := readRecord(r)
		terminated := rerr == nil
		if rerr != nil && rerr != io.EOF {
			return adapter.Observation{Events: wait.ready()}, fmt.Errorf("kimicode: read %s: %w", src.Path, rerr)
		}
		if length > int64(maxRecord) {
			if !terminated {
				break
			}
			nonempty = true
			parseErr = errors.Join(parseErr, fmt.Errorf("kimicode: wire record of %d bytes is too long", length))
			consumed += length
			continue
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if !terminated && !json.Valid(raw) {
				break // an incomplete final record must be retried after growth
			}
			nonempty = true
			typ, typeErr := recordType(raw)
			if typeErr != nil {
				if json.Valid(raw) {
					formatErr = fmt.Errorf("kimicode: wire %w: incompatible type", adapter.ErrSourceFormat)
					if bytes.Contains(raw, []byte(`"protocol_version"`)) || bytes.Contains(raw, []byte(`"modelAlias"`)) {
						requestInvalid = true
					}
				} else {
					parseErr = errors.Join(parseErr, fmt.Errorf("kimicode: malformed wire record"))
				}
			} else if step := typ == recLoopEvent && bytes.Contains(raw, markerStep); step || typ == recTurnEnded {
				if !json.Valid(raw) {
					state.Step = "" // the step that it named is not known
					parseErr = errors.Join(parseErr, fmt.Errorf("kimicode: malformed wire record"))
				} else if step {
					wait.step(raw, &state)
				} else {
					wait.turnEnd(raw, &state)
				}
			} else if typ == recTurnPrompt {
				// A new turn began, also if this record is damaged. The turn
				// before was cut off if usage still waits.
				state.Step = ""
				wait.flush(&state)
			} else if repeatsAccounting(typ) {
				// Known records that carry an alias or a sum, but no usage.
			} else if typ == "metadata" || typ == recUsage || typ == recRequest || lineIsInteresting(raw) ||
				bytes.Contains(raw, []byte(`"usage"`)) || bytes.Contains(raw, []byte(`"protocol_version"`)) ||
				bytes.Contains(raw, []byte(`"modelAlias"`)) {
				ln, known, err := decodeWireRecord(raw, &state)
				if err != nil {
					if errors.Is(err, adapter.ErrSourceFormat) {
						if formatErr == nil {
							formatErr = err
						}
						if typ == "metadata" || typ == recRequest || bytes.Contains(raw, []byte(`"protocol_version"`)) || bytes.Contains(raw, []byte(`"modelAlias"`)) {
							requestInvalid = true
						}
					} else {
						parseErr = errors.Join(parseErr, err)
					}
				} else if known {
					recognized = true
					switch ln.Type {
					case recRequest:
						wait.flush(&state)
						next := requestState(ln)
						next.Version, next.ProtocolVersion = state.Version, state.ProtocolVersion
						next.Aliases, next.Step = state.Aliases, state.Step
						next.learn(next.Alias, next.Model)
						state = next
						requestInvalid = false
					case recUsage:
						// A rejected context cannot key dependent usage safely.
						// Repair must replay it once with the original request.
						if requestInvalid {
							break
						}
						before := state
						state.RequestOpen = false
						ev, ok := buildEvent(ln, before, src, mtime)
						if !ok {
							break
						}
						if ln.AgentID != "" && !before.names(ln.Model) {
							p := pending{
								event: len(wait.events), offset: consumed, state: before,
								alias: strings.TrimSpace(ln.Model), scope: ln.UsageScope, step: before.Step,
							}
							// No step names the model of a compaction or a
							// prediction. Its alias is the only link. A changed
							// alias shows its old model until the next step.
							ev.Model = ""
							if p.scope != scopeTurn {
								ev.Model = before.Aliases[p.alias]
							}
							if ev.Model == "" {
								wait.list = append(wait.list, p)
							}
						}
						wait.events = append(wait.events, ev)
					}
				}
			}
		}
		if terminated {
			consumed += length
			continue
		}
		// Complete-but-unterminated final line: its event was emitted, but the
		// offset stays before it — if it was mid-append, the next cycle re-reads
		// the full line and the store collapses the dedup keys.
		break
	}

	if err := ctx.Err(); err != nil {
		return adapter.Observation{Events: wait.ready()}, err
	}
	if formatErr != nil {
		return adapter.Observation{Events: wait.ready()}, errors.Join(parseErr, formatErr)
	}
	if nonempty && !recognized {
		return adapter.Observation{}, fmt.Errorf("kimicode: wire %w: no recognized record anchors", adapter.ErrSourceFormat)
	}
	if settled {
		wait.flush(&state)
	}
	if len(wait.list) > 0 {
		// Resume at the first waiting record.
		first, aliases := wait.list[0], state.Aliases
		consumed, state = first.offset, first.state
		state.Aliases, state.Waiting = aliases, true
	}
	newState, err := json.Marshal(state)
	if err != nil {
		return adapter.Observation{Events: wait.ready()}, nil // no checkpoint; next cycle re-reads
	}
	return adapter.Observation{
		Events: wait.ready(),
		Checkpoint: &model.SourceCheckpoint{
			Tool: model.ToolKimiCode, SourcePath: src.Path,
			Size: size, MTimeNS: mtimeNS, Offset: consumed, State: string(newState),
		},
	}, parseErr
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
// does, unless Kimi wrote the file again.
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

// repeatsAccounting reports the records that carry a modelAlias or usage key but
// are neither a request nor a usage record. config.update names the new alias after
// a model switch. subagent.completed sums the subagent's own log.
func repeatsAccounting(typ string) bool {
	return typ == "profile.bind" || typ == "config.update" || typ == "subagent.completed"
}

// Stop at the top-level discriminator before ordinary message content. Fields
// before type still use the standard decoder, without an ordering assumption.
func recordType(raw []byte) (string, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil {
		return "", err
	}
	if token != json.Delim('{') {
		return "", errors.New("record is not an object")
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return "", err
		}
		if key == "type" {
			var typ string
			err := d.Decode(&typ)
			return typ, err
		}
		var ignored json.RawMessage
		if err := d.Decode(&ignored); err != nil {
			return "", err
		}
	}
	_, err = d.Token()
	return "", err
}

// decodeWireRecord validates only format and accounting fields. Content stays
// outside the decode, including on unrelated record kinds.
func decodeWireRecord(raw []byte, state *ckptState) (wireLine, bool, error) {
	if !json.Valid(raw) {
		return wireLine{}, false, fmt.Errorf("kimicode: malformed wire record")
	}
	bad := func(anchor string) (wireLine, bool, error) {
		return wireLine{}, false, fmt.Errorf("kimicode: wire %w: missing or incompatible %s", adapter.ErrSourceFormat, anchor)
	}
	var discriminator struct {
		Type     *string         `json:"type"`
		Protocol json.RawMessage `json:"protocol_version"`
		Usage    json.RawMessage `json:"usage"`
		Alias    json.RawMessage `json:"modelAlias"`
	}
	if err := json.Unmarshal(raw, &discriminator); err != nil {
		return bad("record/type")
	}
	if discriminator.Type == nil {
		if len(discriminator.Protocol)+len(discriminator.Usage)+len(discriminator.Alias) > 0 {
			return bad("type")
		}
		return wireLine{}, false, nil
	}
	if *discriminator.Type == "metadata" {
		var metadata struct {
			Protocol *string `json:"protocol_version"`
			Created  *int64  `json:"created_at"`
		}
		if err := json.Unmarshal(raw, &metadata); err != nil || metadata.Protocol == nil || strings.TrimSpace(*metadata.Protocol) == "" || *metadata.Protocol == "legacy" || metadata.Created == nil {
			return bad("metadata protocol_version/created_at")
		}
		state.ProtocolVersion = *metadata.Protocol
		return wireLine{Type: "metadata"}, true, nil
	}
	if *discriminator.Type != recRequest && *discriminator.Type != recUsage {
		if len(discriminator.Protocol) > 0 {
			return bad("metadata type")
		}
		if len(discriminator.Usage)+len(discriminator.Alias) > 0 {
			return bad("usage/request type")
		}
		return wireLine{}, false, nil
	}
	var ln wireLine
	if err := json.Unmarshal(raw, &ln); err != nil {
		return bad("usage/request fields")
	}
	if ln.Type == recRequest {
		if strings.TrimSpace(ln.Model) == "" {
			return bad("llm.request.model")
		}
	} else {
		if ln.Usage == nil {
			return bad("usage.record.usage")
		}
		var usage struct {
			Input  *int64 `json:"inputOther"`
			Output *int64 `json:"output"`
			Read   *int64 `json:"inputCacheRead"`
			Create *int64 `json:"inputCacheCreation"`
		}
		if err := json.Unmarshal(discriminator.Usage, &usage); err != nil {
			return bad("usage counters")
		}
		if state.ProtocolVersion != "" && state.ProtocolVersion != "legacy" {
			if usage.Input == nil || usage.Output == nil || usage.Create == nil {
				return bad("versioned usage counters")
			}
			if usage.Read == nil && (ln.AgentID == "" || !omitsCacheRead(discriminator.Usage)) {
				return bad("versioned usage counters")
			}
		} else if usage.Input == nil && usage.Output == nil && usage.Read == nil && usage.Create == nil {
			return bad("legacy usage counter")
		}
	}
	if state.ProtocolVersion == "" {
		state.ProtocolVersion = "legacy"
	}
	return ln, true, nil
}

// omitsCacheRead tells an omitted inputCacheRead from a renamed or null one. Only
// a usage object with no other unknown key omits it.
func omitsCacheRead(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for key := range fields {
		switch key {
		case "inputOther", "output", "inputCacheCreation", "source":
		default:
			return false
		}
	}
	return true
}

// requestState turns one `llm.request` record into the carry-forward state that
// the usage records after it resolve against.
func requestState(ln wireLine) ckptState {
	return ckptState{
		Model: strings.TrimSpace(ln.Model),
		Alias: strings.TrimSpace(ln.ModelAlias),
		// The request's own identity: its write time plus the turn.step it
		// belongs to. Both are record CONTENT, so the key it feeds stays stable
		// across a re-read, a tail read and a full rebuild alike.
		RequestKey:  strconv.FormatInt(ln.Time, 10) + "|" + strings.TrimSpace(string(ln.TurnStep)),
		RequestOpen: true,
	}
}

// buildEvent maps one `usage.record` onto a UsageEvent, resolving the model
// against the nearest prior request.
func buildEvent(ln wireLine, state ckptState, src adapter.Source, mtime time.Time) (model.UsageEvent, bool) {
	if ln.Usage == nil || ln.Usage.zero() {
		// kimi records `usage ?? emptyUsage()`, so a provider that returned no
		// usage still writes an all-zero record. It is not a spend.
		return model.UsageEvent{}, false
	}
	if s := ln.Usage.Source; s != "" && s != "remote" {
		// "estimated", or "partial" with one estimated side that is not named.
		return model.UsageEvent{}, false
	}

	input := adapter.NonNeg(ln.Usage.InputOther)
	output := adapter.NonNeg(ln.Usage.Output)
	cacheRead := adapter.NonNeg(ln.Usage.InputCacheRead)
	cacheCreation := adapter.NonNeg(ln.Usage.InputCacheCreation)

	// THE TRAP, resolved: the model comes from the request, never from
	// ln.Model. When no request has been seen the model is UNKNOWN, and it is
	// left empty and reported as such — stamping the alias would put a
	// pseudo-model ("__kimi_env_model__") in the model dimension and claim the
	// source named a model it never named.
	mdl := state.Model

	when := mtime
	if ln.Time > 0 {
		when = time.UnixMilli(ln.Time).UTC()
	}

	ev := model.UsageEvent{
		Tool:      model.ToolKimiCode,
		Model:     mdl,
		SessionID: meta(src, "session"),
		Project:   meta(src, "project"),
		EventTime: when,
		// Provider is left UNKNOWN on purpose. `llm.request.provider` names the
		// wire PROTOCOL the client speaks ("openai" is the OpenAI-legacy chat
		// adapter, used for any OpenAI-compatible endpoint including
		// self-hosted ones), not who bills the tokens. Stamping it would tell
		// the pricing engine to look the model up in the OpenAI namespace and
		// would label a Moonshot — or local — request as OpenAI spend.
		Provider:            "",
		InputTokens:         input,
		OutputTokens:        output,
		CacheCreationTokens: cacheCreation,
		CacheReadTokens:     cacheRead,
		ReasoningTokens:     0, // kimi's TokenUsage has no reasoning counter
		SourcePath:          src.Path,
		Kind:                model.KindUsage,
	}
	// kimi reports no provider total. The four components are additive and
	// disjoint (inputTotal = inputOther + inputCacheRead + inputCacheCreation),
	// so their sum IS the total and ComputedTotal is exactly right.
	ev.TotalTokens = ev.ComputedTotal()
	ev.DedupKey = dedupKey(ln, state, meta(src, "agent"))
	return ev, true
}

// dedupKey builds the stable content key for one usage record.
//
// `usage.record` carries NO message id, no request id and no id of its own, so
// the key is a hash of what the record IS: the agent that wrote it, the
// millisecond the writer stamped on it, its scope, the alias it names, the
// model and request identity it resolved against, and its four counters. Every
// input is file CONTENT — never an offset, a line number or an ordinal — so the
// same record keys identically on a full read, a tail read and a rebuild, and a
// re-read cannot recount it.
//
// SESSION IDENTITY IS DELIBERATELY EXCLUDED, as it is for codex. Kimi's
// `fork()` copies the whole session directory (`cp(sourceDir, targetDir,
// {recursive: true})`, verified in the installed CLI) and then truncates the
// copy at a turn; every record before the fork point survives with its original
// timestamp and counters under a NEW session id, so a key that named the
// session would count one spend once per fork.
// The agent directory stays in the key because a fork preserves it ("main"
// forks to "main") while a subagent running beside the main agent in the same
// session does not.
//
// The model that a later record names is NOT in the key. A version 2.6 or later
// record keys with the empty or carried request state, so a row that was stored
// before this adapter knew those versions still collapses with a new read.
//
// The residual collision is two records with identical counters written in the
// same millisecond by the same agent under the same request — one API response
// reported twice, or an undercount of a genuine duplicate. It resolves in the
// direction this ledger promises: understate, never overstate.
func dedupKey(ln wireLine, state ckptState, agent string) string {
	tuple := strings.Join([]string{
		agent,
		strconv.FormatInt(ln.Time, 10),
		ln.UsageScope,
		ln.Model, // the alias, verbatim: what the record claimed
		state.Model,
		state.Alias,
		state.RequestKey,
		strconv.FormatInt(ln.Usage.InputOther, 10),
		strconv.FormatInt(ln.Usage.Output, 10),
		strconv.FormatInt(ln.Usage.InputCacheRead, 10),
		strconv.FormatInt(ln.Usage.InputCacheCreation, 10),
	}, "|")
	sum := sha256.Sum256([]byte(tuple))
	return model.ToolKimiCode + "|" + hex.EncodeToString(sum[:])
}

// meta reads one Source.Meta key, tolerating a nil map.
func meta(src adapter.Source, key string) string {
	if src.Meta == nil {
		return ""
	}
	return src.Meta[key]
}
