// Package claudecode reads the transcripts of the Claude Code CLI: JSONL files
// below projects/ of each config root. Cache tokens add to the input tokens.
// Messages that several records or files repeat count once: see deduper.
//
// It only reads. It takes no lock and changes nothing in the config root.
package claudecode

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// ConfigDirEnv names the variable that moves the config root. It can be a list.
const ConfigDirEnv = "CLAUDE_CONFIG_DIR"

// Adapter reads Claude Code transcripts. The zero value is usable; New also
// keeps parsed files between passes.
type Adapter struct{ cache *parseCache }

// New returns an adapter that keeps at most 64 MiB of parsed, compressed files.
// Keep it across passes, so that a pass reads only the files that changed.
func New() adapter.Adapter { return Adapter{cache: newParseCache()} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolClaudeCode }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Claude Code" }

// Capabilities declares exact activity: a tool call and the usage that paid for
// it are in the same message.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool: model.ToolClaudeCode, Cost: model.CostComputed, Activity: model.ActivityExact,
		Reasoning: model.ReasoningReportFor(model.ToolClaudeCode), Tier: model.TierLive,
	}
}

// Discover lists the config roots that have a projects directory: those of the
// override, else of the environment, else both defaults. A root can also be
// given as its projects directory.
func (Adapter) Discover(_ context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	roots := find.Roots(cfg.Overrides[model.ToolClaudeCode])
	if len(roots) == 0 {
		roots = find.Roots(os.Getenv(ConfigDirEnv))
	}
	if len(roots) == 0 && cfg.Home != "" {
		roots = []string{filepath.Join(cfg.Home, ".config", "claude"), filepath.Join(cfg.Home, ".claude")}
	}
	srcs := find.Sources{Tool: model.ToolClaudeCode, Class: model.EventLevel}
	for _, root := range roots {
		if root = filepath.Clean(root); filepath.Base(root) == "projects" {
			root = filepath.Dir(root)
		}
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		// The key of a record without a message id has the path in it, so a link
		// that moves must not give new keys.
		if target, err := filepath.EvalSymlinks(root); err == nil {
			root = target
		}
		if dir := filepath.Join(root, "projects"); adapter.IsDir(dir) {
			srcs.Add(root, "Claude Code: "+root, map[string]string{"projects": dir})
		}
	}
	return srcs.List, nil
}

// fileStamp is the size and mtime of a transcript at its last complete read.
type fileStamp struct{ Size, MTimeNS int64 }

// stampOf follows a link, because the read does too. A size of -1 marks a file
// without a stamp: it is read, and the root gets no checkpoint.
func stampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{Size: -1}
	}
	return fileStamp{fi.Size(), fi.ModTime().UnixNano()}
}

type transcript struct {
	path    string
	segment string // directory below projects/, the project of a record without cwd
	stamp   fileStamp
}

// transcripts lists the files of a root. Workflow journals carry no usage.
func transcripts(ctx context.Context, dir string) (files []transcript, err error) {
	jsonl := func(name string) bool { return strings.HasSuffix(name, ".jsonl") }
	err = find.Walk(ctx, dir, jsonl, func(path string, d fs.DirEntry) {
		rel := filepath.ToSlash(path[len(dir)+1:])
		if d.Name() == "journal.jsonl" && strings.Contains(rel, "/subagents/workflows/") {
			return
		}
		segment, _, _ := strings.Cut(rel, "/")
		files = append(files, transcript{path, segment, stampOf(path)})
	})
	return files, err
}

// manifest returns the checkpoint state of a root: a JSON object with the stamp
// of each file, sorted by path. Equal files give equal text.
func manifest(files []transcript) string {
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b transcript) int { return strings.Compare(a.path, b.path) })
	b := append(make([]byte, 0, 256*len(files)+2), '{')
	for _, f := range files {
		b = open(b, f.path)
		b = strconv.AppendInt(append(b, `"size":`...), f.stamp.Size, 10)
		b = strconv.AppendInt(append(b, `,"mtime":`...), f.stamp.MTimeNS, 10)
		b = append(b, '}', ',')
	}
	return string(shut(b))
}

// Collect reads every transcript of the root.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips a root whose files are all unchanged. Otherwise it
// returns the whole root, because one message can be in several files; only the
// files that changed are parsed. A bad transcript does not hide the others.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	files, err := transcripts(ctx, filepath.Join(src.Path, "projects"))
	if err != nil {
		return adapter.Observation{}, err // only a cancellation
	}
	complete := !slices.ContainsFunc(files, func(f transcript) bool { return f.stamp.Size < 0 })
	state := manifest(files)
	if cp != nil && complete && cp.State == state {
		return adapter.Observation{}, nil
	}
	cache := a.cache
	if cache == nil {
		cache = &parseCache{}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cached := cache.root(src.Path, files)
	var (
		d    deduper
		r    record
		errs []error
	)
	for _, f := range files {
		if ctx.Err() != nil {
			return d.observation(), ctx.Err()
		}
		p, ok := cache.load(cached, f.path, f.stamp)
		if !ok {
			if p, ok = r.file(ctx, f); ok && f.stamp.Size >= 0 && f.stamp == stampOf(f.path) {
				cache.store(cached, f.path, f.stamp, p)
			} else {
				cache.drop(cached, f.path) // a partial read, or the file changed during it
			}
			complete = complete && ok
		}
		for i := range p.candidates {
			d.add(&p.candidates[i])
		}
		d.hooks = append(d.hooks, p.hooks...)
		errs = append(errs, p.err)
	}
	obs := d.observation()
	if complete {
		obs.Checkpoint = &model.SourceCheckpoint{Tool: model.ToolClaudeCode, SourcePath: src.Path, State: state}
	}
	return obs, errors.Join(errs...)
}

const (
	usageMarker = `"usage":{`
	// hookSummary is the only hook record in a transcript. It names a hook by its
	// shell command, which is content, so a row has the name of the event.
	hookSummary   = "stop_hook_summary"
	hookEventName = "Stop"
	// maxHooks bounds the rows that a damaged count can ask for.
	maxHooks       = 1 << 10
	syntheticModel = "<synthetic>"
	maxLine        = 8 << 20
)

// candidate is a usage record that is not joined to its turn yet.
type candidate struct {
	event                 model.UsageEvent
	messageID, requestID  string
	isSidechain, hasSpeed bool
	cost                  float64
	total                 int64
	calls                 []toolCall
	contexts              []turnContext
}

// toolCall is a tool_use block without its arguments, which are content.
type toolCall struct {
	id       string
	fallback string // for a block without an id: hash of its record, and its index
	kind     model.ActivityKind
	name     string
}

func (c toolCall) same(o toolCall) bool {
	return c.id == o.id && (c.id != "" || c.fallback == o.fallback)
}

func (c toolCall) dedupKey() string {
	if c.id != "" {
		return model.ToolClaudeCode + "|call|" + c.id
	}
	return model.ToolClaudeCode + "|act|" + c.fallback
}

// turnContext says what a turn ran under, along one dimension.
type turnContext struct {
	dim   model.TurnDimension
	value string
}

// rawLine is one parsed record. Only the members that are named in this file can
// reach the ledger: the others are content.
type rawLine struct{ jscan.Object }

// UnmarshalJSON makes a rawLine usable with encoding/json.
func (l *rawLine) UnmarshalJSON(b []byte) error {
	if !l.Parse(b) {
		return errors.New("claude-code: malformed record")
	}
	return nil
}

// recordContexts reads the attribution in a fixed order. A value that is not a
// string is ignored: it must not cost the usage of the record.
func recordContexts(l *rawLine) (out []turnContext) {
	for _, d := range [...]struct {
		key string
		dim model.TurnDimension
	}{
		{"attributionAgent", model.DimensionAgent},
		{"attributionSkill", model.DimensionSkill},
		{"attributionMcpTool", model.DimensionMCPTool},
		{"attributionMcpServer", model.DimensionMCPServer},
		{"attributionPlugin", model.DimensionPlugin},
	} {
		if v := strings.TrimSpace(l.Get(d.key).Text()); v != "" {
			out = append(out, turnContext{d.dim, v})
		}
	}
	return out
}

// record reads the records of a pass. It is reused, so that a record allocates
// only what the ledger keeps.
type record struct {
	rawLine
	data, msg, usage, block, sub jscan.Object

	bad   bool // a member has a wrong type
	null  bool // a member that must not be null is null
	words map[string]string
	audit []byte
	found []candidate
}

func present(v jscan.Value) bool { return len(v) > 0 && !v.Null() }

// word returns the string v. Transcripts repeat most strings, so equal ones
// share one copy.
func (r *record) word(v jscan.Value) string {
	if !present(v) || v[0] != '"' {
		r.bad = r.bad || present(v)
		return ""
	}
	w, ok := r.words[string(v)]
	if !ok {
		if len(r.words)%(1<<12) == 0 {
			r.words = make(map[string]string)
		}
		w = v.Text()
		r.words[string(v)] = w
	}
	return w
}

// guarded is word for a member that makes its record invalid when it is null.
func (r *record) guarded(v jscan.Value) string {
	r.null = r.null || v.Null()
	return r.word(v)
}

func (r *record) count(v jscan.Value) int64 {
	n, ok := v.Int()
	r.bad = r.bad || !ok && present(v)
	return n
}

func (r *record) flag(v jscan.Value) bool {
	r.bad = r.bad || present(v) && v[0] != 't' && v[0] != 'f'
	return len(v) > 0 && v[0] == 't'
}

func (r *record) object(v jscan.Value, o *jscan.Object) bool {
	ok := o.Parse(v)
	r.bad = r.bad || !ok && present(v)
	return ok
}

// file reads one transcript. ok is false after a read that must be repeated: the
// file was not read to its end, or its format is not known.
func (r *record) file(ctx context.Context, f transcript) (p parsedFile, ok bool) {
	in, err := os.Open(f.path) // read-only
	if err != nil {
		p.err = fmt.Errorf("claude-code: open %s: %w", f.path, err)
		return p, false
	}
	defer in.Close()
	lines := tail.New(in, 0, maxLine)
	defer lines.Close()
	var (
		errs                 []error
		nonempty, recognized bool
		session              = strings.TrimSuffix(filepath.Base(f.path), ".jsonl")
	)
	r.found, ok = r.found[:0], true
	for number := 1; lines.Next(ctx); number++ {
		line := lines.Raw
		if lines.Long {
			err = errors.New("token too long")
			break
		}
		if len(line) == 0 {
			continue
		}
		nonempty = true
		kind, usage := quickType(line), bytes.Contains(line, []byte(usageMarker))
		read := kind == nil || usage || string(kind) == `"assistant"` ||
			string(kind) == `"system"` && bytes.Contains(line, []byte(hookSummary))
		valid := read && r.Parse(line)
		if valid {
			kind = r.Get("type")
		}
		switch string(kind) {
		case "":
			if !valid {
				errs = append(errs, fmt.Errorf("claude-code: %s line %d: malformed record", f.path, number))
			}
		case `"assistant"`, `"user"`, `"system"`, `"progress"`, `"summary"`, `"file-history-snapshot"`, `"queue-operation"`:
			recognized = true
		}
		switch {
		case !valid:
		case usage || string(kind) == `"assistant"`:
			c, counts, err := r.candidate(line, f.path, f.segment, session)
			if err != nil {
				errs = append(errs, fmt.Errorf("claude-code: %s line %d: %w", f.path, number, err))
				ok = ok && !errors.Is(err, adapter.ErrSourceFormat)
			}
			if counts {
				recognized = true
				r.found = append(r.found, c)
			}
		case string(kind) == `"system"`:
			p.hooks = append(p.hooks, r.hooks(line, f.path, f.segment, session)...)
		}
	}
	p.candidates = slices.Clone(r.found)
	if err = errors.Join(err, lines.Err()); err != nil {
		errs = append(errs, fmt.Errorf("claude-code: read %s: %w", f.path, err))
		ok = false
	} else if nonempty && !recognized {
		errs = append(errs, fmt.Errorf("claude-code: %s: %w: no recognized transcript records", f.path, adapter.ErrSourceFormat))
		ok = false
	}
	p.err = errors.Join(errs...)
	return p, ok
}

// quickType returns the type of an object that has it before any nested value,
// or nil. It does not read the rest, which can be large.
func quickType(line []byte) []byte {
	const key = `"type":`
	head := line[:min(len(line), 400)]
	i := bytes.Index(head, []byte(key+`"`))
	if i < 1 || head[0] != '{' || bytes.IndexByte(head[1:i], '{') >= 0 {
		return nil
	}
	typ := head[i+len(key):]
	end := bytes.IndexByte(typ[1:], '"')
	if end < 0 {
		return nil
	}
	return typ[:end+2]
}

var records = sync.Pool{New: func() any { return new(record) }}

// parseLine reads one record. ok is false for a record without usage.
func parseLine(line []byte, path, segment, session string) (c candidate, ok bool, err error) {
	r := records.Get().(*record)
	defer records.Put(r)
	if !r.Parse(line) {
		return c, false, nil
	}
	return r.candidate(line, path, segment, session)
}

// counters are the token counts of a usage object. The first two are required.
var counters = [4]string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"}

// candidate reads the parsed record. A record of a known version that does not
// have the known shape is a format error, so that a change of the format does
// not look like zero usage. An older record without that shape is skipped.
func (r *record) candidate(line []byte, path, segment, session string) (c candidate, ok bool, err error) {
	format := func(what string) (candidate, bool, error) {
		return candidate{}, false, fmt.Errorf("%w: %s", adapter.ErrSourceFormat, what)
	}
	r.bad, r.null = false, false
	versioned := r.guarded(r.Get("version")) != ""
	if r.bad {
		return format("malformed producer version")
	}
	at := r.Get("timestamp")
	if present(at) && at[0] != '"' {
		return c, false, errors.New("usage record has malformed timestamp")
	}
	kind, cwd, sid := r.word(r.Get("type")), r.guarded(r.Get("cwd")), r.guarded(r.Get("sessionId"))
	c.requestID, c.isSidechain = r.guarded(r.Get("requestId")), r.flag(r.Get("isSidechain"))
	apiError, cost := r.Get("isApiErrorMessage"), r.Get("costUSD")
	r.flag(apiError)
	if present(cost) {
		c.cost, err = strconv.ParseFloat(string(cost), 64)
	}
	// A progress record has the message of its sub-agent in data.
	r.object(r.Get("data"), &r.data)
	inner := r.data.Get("message")
	hasMessage := r.object(r.Get("message"), &r.msg) || r.object(inner, &r.msg)
	hasUsage := r.object(r.msg.Get("usage"), &r.usage)
	c.messageID = r.guarded(r.msg.Get("id"))
	source, fast := r.guarded(r.msg.Get("model")), r.usage.Get("speed")
	mdl, speed := strings.TrimSpace(source), r.guarded(fast)
	var given [4]jscan.Value
	var n [4]int64
	for i, key := range counters {
		given[i] = r.usage.Get(key)
		n[i] = r.count(given[i])
	}
	c.calls = r.calls(line)
	switch {
	case r.bad || err != nil:
		if versioned {
			return format("malformed versioned assistant record")
		}
		return candidate{}, false, nil
	case !versioned || present(inner) || kind != "assistant" && !hasUsage:
	case kind != "assistant":
		return format("assistant usage requires type=assistant")
	case !hasMessage:
		return format("assistant record missing message")
	case mdl == syntheticModel:
	case strings.TrimSpace(c.messageID) == "":
		return format("assistant message missing id")
	case mdl == "":
		return format("assistant message missing model")
	case !present(given[0]) || !present(given[1]):
		return format("assistant message missing usage input/output tokens")
	}
	if !hasUsage || r.null || apiError.Null() || cost.Null() || given[2].Null() || given[3].Null() || mdl == "" || mdl == syntheticModel {
		return candidate{}, false, nil
	}
	stamp := at.Text()
	when := jscan.ParseTime(stamp)
	if when.IsZero() {
		return candidate{}, false, errors.New("usage record has missing or malformed timestamp")
	}
	if speed == "fast" {
		mdl += "-fast"
	}
	c.hasSpeed, c.contexts = fast != nil, recordContexts(&r.rawLine)

	// The audit has the counts of the provider, before negative ones are cut.
	tier := r.word(r.usage.Get("service_tier"))
	b := str(append(r.audit[:0], '{'), "timestamp", stamp)
	b = str(open(str(b, "requestId", c.requestID), "message"), "id", c.messageID)
	b = open(str(b, "model", source), "usage")
	for i, key := range counters {
		if present(given[i]) {
			b = num(b, key, n[i])
		}
		n[i] = max(n[i], 0)
		c.total += n[i]
	}
	b = str(str(b, "service_tier", tier), "speed", speed)
	var ttl [2]int64
	var thinking [1]int64 // a part of the output
	b = r.details(b, "cache_creation", ttl[:], "ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens")
	b = r.details(b, "output_tokens_details", thinking[:], "thinking_tokens")
	r.audit = shut(append(shut(append(shut(b), ',')), ','))
	c.event = model.UsageEvent{
		Tool: model.ToolClaudeCode, Model: mdl, Provider: model.ProviderAnthropic, ServiceTier: strings.TrimSpace(tier),
		SessionID: orElse(sid, session), Project: orElse(cwd, segment), EventTime: when,
		InputTokens: n[0], OutputTokens: n[1], CacheCreationTokens: n[2], CacheReadTokens: n[3],
		ReasoningTokens: max(thinking[0], 0), TotalTokens: c.total,
		CacheTTL:  model.CacheWriteTTL{Ephemeral5m: max(ttl[0], 0), Ephemeral1h: max(ttl[1], 0)},
		RequestID: c.requestID, MessageID: c.messageID, SourcePath: path, Kind: model.KindUsage,
		DedupKey: persistedKey(c.messageID, path, line), Raw: string(r.audit),
	}
	return c, true, nil
}

// details reads an optional object of counts into dst and adds it to the audit.
// Another shape reads as zero: it must not cost the usage of the record.
func (r *record) details(b []byte, key string, dst []int64, names ...string) []byte {
	v := r.usage.Get(key)
	if !present(v) {
		return b
	}
	r.sub.Parse(v)
	for i, name := range names {
		dst[i] = r.sub.Int(name)
	}
	if r.sub.Bad != "" {
		clear(dst)
	}
	b = open(b, key)
	for i, name := range names {
		b = num(b, name, dst[i])
	}
	return append(shut(b), ',')
}

// calls reads the tool calls of the message. A Skill call is named after the
// skill that it started.
func (r *record) calls(line []byte) (out []toolCall) {
	content, digest, index := r.msg.Get("content"), "", -1
	r.bad = r.bad || present(content) && content[0] != '['
	for item := range content.Items() {
		index++
		r.object(item, &r.block)
		r.object(r.block.Get("input"), &r.sub)
		c := toolCall{kind: model.ActivityTool, name: strings.TrimSpace(r.word(r.block.Get("name")))}
		id, skill := r.block.Get("id"), strings.TrimSpace(r.word(r.sub.Get("skill")))
		r.bad = r.bad || present(id) && id[0] != '"'
		if r.word(r.block.Get("type")) != "tool_use" || c.name == "" {
			continue
		}
		if c.name == "Skill" && skill != "" {
			c.kind, c.name = model.ActivitySkill, skill
		}
		if c.id = id.Text(); c.id == "" {
			digest = cmp.Or(digest, fmt.Sprintf("%x|", sha1.Sum(line)))
			c.fallback = digest + strconv.Itoa(index)
		}
		out = append(out, c)
	}
	return out
}

// hooks returns one row for each hook of a summary. No usage pays for a hook, so
// its row names none.
func (r *record) hooks(line []byte, path, segment, session string) (out []model.ActivityEvent) {
	r.bad = false
	infos, n := r.Get("hookInfos"), int64(0)
	for item := range infos.Items() {
		r.object(item, &r.sub)
		n++
	}
	if count := r.count(r.Get("hookCount")); n == 0 && count <= maxHooks {
		n = count
	}
	key := model.ToolClaudeCode + "|hook|"
	if id := r.word(r.Get("uuid")); id != "" {
		key += id
	} else {
		key += fmt.Sprintf("%s|%x", path, sha1.Sum(line))
	}
	a := model.ActivityEvent{
		Tool: model.ToolClaudeCode, Kind: model.ActivityHook, Name: hookEventName,
		SessionID: orElse(r.word(r.Get("sessionId")), session), Project: orElse(r.word(r.Get("cwd")), segment),
		EventTime: r.Get("timestamp").Time(), CallsInTurn: int(n), SourcePath: path,
	}
	if r.word(r.Get("subtype")) != hookSummary || r.bad || present(infos) && infos[0] != '[' || a.EventTime.IsZero() {
		return nil
	}
	for ; a.TurnSeq < a.CallsInTurn; a.TurnSeq++ {
		a.DedupKey = key + "|" + strconv.Itoa(a.TurnSeq)
		out = append(out, a)
	}
	return out
}

// persistedKey joins a message over all passes. A record without an id has only
// its place and its text.
func persistedKey(messageID, path string, line []byte) string {
	if messageID != "" {
		return model.ToolClaudeCode + "|" + messageID
	}
	return fmt.Sprintf("%s|%s|%x", model.ToolClaudeCode, path, sha1.Sum(line))
}

func orElse(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// These build a JSON object member by member, with the bytes of json.Marshal.
// Each member ends in a comma, which shut replaces.

func str(b []byte, key, s string) []byte {
	if s == "" {
		return b
	}
	return append(text(append(text(b, key), ':'), s), ',')
}

func num(b []byte, key string, n int64) []byte {
	return append(strconv.AppendInt(append(text(b, key), ':'), n, 10), ',')
}

func open(b []byte, key string) []byte { return append(text(b, key), ':', '{') }

func shut(b []byte) []byte { return append(bytes.TrimSuffix(b, []byte{','}), '}') }

func text(b []byte, s string) []byte {
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			quoted, _ := json.Marshal(s)
			return append(b, quoted...)
		}
	}
	return append(append(append(b, '"'), s...), '"')
}
