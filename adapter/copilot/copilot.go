// Package copilot reads the GitHub Copilot CLI. It writes three sources, and
// each one is used for one fact only, so that nothing counts twice:
//
//   - otel/**/*.jsonl and the file of COPILOT_OTEL_FILE_EXPORTER_PATH: tokens and
//     tool calls. The user must turn this export on.
//   - session-store.db: the cost of sub-agent calls, which the export omits.
//   - session-state/<id>/events.jsonl: skills and hooks. It also has the tool
//     calls, under other ids, and running cost totals. Those are not read.
//
// It only reads. It takes no lock and changes nothing below ~/.copilot.
package copilot

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tokenutil"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// ExporterEnv names the variable with the path of a single export file. It is
// the only variable that moves a Copilot source.
const ExporterEnv = "COPILOT_OTEL_FILE_EXPORTER_PATH"

// PriceSourceAIU labels a cost that Copilot itself put on a call.
const PriceSourceAIU = "copilot-nano-aiu"

const (
	copilotDirName  = ".copilot"
	otelDirName     = "otel"
	costDBName      = "session-store.db"
	sessionStateDir = "session-state"
	eventsFileName  = "events.jsonl"

	// Members of Source.Meta. The cost database is not a source of its own: a cost
	// is a field of a usage row, and a second row would count the call again.
	metaKind    = "kind"
	metaCostDB  = "cost_db"
	metaSession = "session"
	kindOTEL    = "otel"
	kindEvents  = "events"

	driverName   = "sqlite"
	maxLineBytes = 16 << 20
	// eventsState marks a checkpoint that knows skill.invoked_ref. A file without
	// it is read once more. Change it when a new record type is read.
	eventsState = "skill-ref"
	// nanoAIUPerMicroUSD: 1e9 nano-AIU are one AI credit, which is 0.01 USD.
	nanoAIUPerMicroUSD = 100_000
)

// Adapter reads the exports and session events of the Copilot CLI.
type Adapter struct{}

// New returns a Copilot adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolCopilot }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "GitHub Copilot" }

// Capabilities declares a vendor cost, and unattributed activity: a tool span is
// a sibling of the chat spans, so nothing names the turn that paid for it.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool: model.ToolCopilot, Cost: model.CostVendor, Activity: model.ActivityUnattributed,
		Reasoning: model.ReasoningReportFor(model.ToolCopilot), Tier: model.TierLive,
	}
}

// Discover lists the exports, the archives of a rolled-over export and the event
// file of each session. All of them are optional.
func (Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	srcs := find.Sources{Tool: model.ToolCopilot, Class: model.EventLevel}
	dir := cfg.Root(model.ToolCopilot, "")
	if dir != "" {
		dir = absolute(filepath.Join(dir, copilotDirName))
	}
	export := func(path string, _ fs.DirEntry) {
		meta := map[string]string{metaKind: kindOTEL}
		if db := filepath.Join(dir, costDBName); dir != "" && find.IsFile(db) {
			meta[metaCostDB] = db
		}
		srcs.Add(path, "GitHub Copilot OTEL: "+path, meta)
	}
	if dir != "" {
		jsonl := func(name string) bool { return strings.HasSuffix(name, ".jsonl") }
		_ = find.Walk(ctx, filepath.Join(dir, otelDirName), jsonl, export)
	}
	if env := strings.TrimSpace(os.Getenv(ExporterEnv)); env != "" {
		env = absolute(env)
		if find.IsFile(env) { // to open a named pipe would block
			export(env, nil)
		}
		for _, path := range archives(env) {
			export(path, nil)
		}
	}
	if dir == "" {
		return srcs.List, nil
	}
	sessions, _ := os.ReadDir(filepath.Join(dir, sessionStateDir))
	for _, d := range sessions {
		path := filepath.Join(dir, sessionStateDir, d.Name(), eventsFileName)
		if d.IsDir() && find.IsFile(path) {
			srcs.Add(path, "GitHub Copilot session events: "+path, map[string]string{
				metaKind: kindEvents, metaSession: d.Name(), adapter.MetaNoUsage: sessionStateDir,
			})
		}
	}
	return srcs.List, nil
}

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

func kindOf(src adapter.Source) string {
	return cmp.Or(strings.TrimSpace(src.Meta[metaKind]), kindOTEL)
}

func costDBOf(src adapter.Source) string { return strings.TrimSpace(src.Meta[metaCostDB]) }

// Collect reads one file in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged file and reads any other in full: a later
// record can name the model or the session of an earlier one. The keys come from
// the records, so known rows collapse. A missing file is not an error.
func (Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	read, state := readExport, ""
	if kindOf(src) == kindEvents {
		read, state = readEvents, eventsState
	}
	if cp != nil && (state == "" || cp.State == state) && tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	obs, err := tail.Open("copilot", src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		obs, skipped, err := read(ctx, src, f, fi.ModTime().UTC())
		if err != nil {
			return adapter.Observation{}, err // a part of a file can count a call twice
		}
		obs.Checkpoint = tail.Checkpoint(model.ToolCopilot, src.Path, fi, 0, state)
		return obs, skipped
	})
	if errors.Is(err, fs.ErrNotExist) || state != "" && errors.Is(err, fs.ErrPermission) {
		return adapter.Observation{}, nil
	}
	return obs, err
}

// eachLine calls visit for each line. A line that is too long does not hide the
// others: skipped reports it, and err only an incomplete read.
func eachLine(ctx context.Context, path string, r io.Reader, visit func(line []byte)) (skipped, err error) {
	lines := tail.New(r, 0, maxLineBytes)
	defer lines.Close()
	long := 0
	for lines.Next(ctx) {
		if lines.Long {
			long++
		} else if len(lines.Raw) > 0 {
			visit(lines.Raw)
		}
	}
	if long > 0 {
		skipped = fmt.Errorf("copilot: skipped %d oversized record(s) in %s", long, path)
	}
	if err = cmp.Or(lines.Err(), ctx.Err()); err != nil {
		err = fmt.Errorf("copilot: read %s: %w", path, err)
	}
	return skipped, err
}

// eventNames gives the member of data that names the skill or the hook. The CLI
// writes the short form skill.invoked_ref for a repeated invocation. A hook
// counts when it starts, because it can fail to end.
var eventNames = map[string]struct {
	kind   model.ActivityKind
	member string
}{
	"skill.invoked":     {model.ActivitySkill, "name"},
	"skill.invoked_ref": {model.ActivitySkill, "name"},
	"hook.start":        {model.ActivityHook, "hookType"},
}

// readEvents reads the skills and hooks of one session. The other records hold
// prompts and commands, so they are not even parsed.
func readEvents(ctx context.Context, src adapter.Source, r io.Reader, mtime time.Time) (obs adapter.Observation, skipped, err error) {
	session := cmp.Or(strings.TrimSpace(src.Meta[metaSession]), filepath.Base(filepath.Dir(src.Path)))
	var line, data jscan.Object
	var started time.Time
	skipped, err = eachLine(ctx, src.Path, r, func(raw []byte) {
		if typ, ok := bytes.CutPrefix(raw, []byte(`{"type":"`)); ok && !bytes.HasPrefix(typ, []byte("skill.invoked")) &&
			!bytes.HasPrefix(typ, []byte("hook.start")) && !bytes.HasPrefix(typ, []byte("session.start")) {
			return
		}
		if !line.Parse(raw) {
			return
		}
		typ, id, at := line.Str("type"), strings.TrimSpace(line.Str("id")), jscan.ParseTime(line.Str("timestamp"))
		if line.Bad != "" {
			return
		}
		// A fork copies the records of its parent behind its own session.start.
		if typ == "session.start" && started.IsZero() {
			started = at
		}
		if at.IsZero() {
			at = mtime
		}
		line.Obj("data", &data)
		event := eventNames[typ]
		name := strings.TrimSpace(data.Get(event.member).Text())
		if id == "" || name == "" || at.Before(started) {
			return
		}
		obs.Activity = append(obs.Activity, model.ActivityEvent{
			Tool: model.ToolCopilot, Kind: event.kind, Name: name, SessionID: session, EventTime: at, CallsInTurn: 1,
			SourcePath: src.Path, DedupKey: model.ToolCopilot + "|" + string(event.kind) + "|" + session + ":" + id,
		})
	})
	return obs, skipped, err
}

// microUSDFromNanoAIU cuts the fraction, so that a sum never exceeds the total of
// the vendor.
func microUSDFromNanoAIU(nano int64) int64 { return max(nano, 0) / nanoAIUPerMicroUSD }

// loadSubAgentCosts sums the cost of the sub-agent calls by the tool call that
// started them. The rows of other calls name nothing that the export also names.
func loadSubAgentCosts(path string) (map[string]int64, error) {
	db, err := rodb.Open(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT parent_tool_call_id, SUM(total_nano_aiu) FROM assistant_usage_events
		WHERE TRIM(parent_tool_call_id) <> '' AND total_nano_aiu > 0 GROUP BY parent_tool_call_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	costs := make(map[string]int64)
	for rows.Next() {
		var id string
		var nano int64
		if err := rows.Scan(&id, &nano); err != nil {
			return nil, err
		}
		costs[id] = nano
	}
	return costs, rows.Err()
}

// archiveOf returns the export that path can be an archive of, and its number, or
// 0. A full export is renamed to <stem>.<n>.<ext>, or to <stem>.<n> without an
// extension. The number proves nothing: otel-1.0.129.jsonl also has one.
func archiveOf(path string) (string, uint64) {
	number := func(ext string) uint64 {
		n, err := strconv.ParseUint(strings.TrimPrefix(ext, "."), 10, 63)
		if err != nil {
			return 0
		}
		return n
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	if n := number(ext); n > 0 {
		return stem, n
	}
	num := filepath.Ext(stem)
	return strings.TrimSuffix(stem, num) + ext, number(num)
}

// archives lists the archives beside an export, the oldest first.
func archives(export string) (out []string) {
	dir := filepath.Dir(export)
	entries, _ := os.ReadDir(dir)
	for _, d := range entries {
		path := filepath.Join(dir, d.Name())
		if of, n := archiveOf(path); n > 0 && of == filepath.Clean(export) && adapter.WalkEntryIsFile(d, path) {
			out = append(out, path)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		_, x := archiveOf(a)
		_, y := archiveOf(b)
		return cmp.Compare(x, y)
	})
	return out
}

// earlierFiles lists the files of an export that were full before path, the newest
// first.
func earlierFiles(path string) []string {
	out := archives(path)
	if export, n := archiveOf(path); n > 0 {
		for _, file := range archives(export) {
			if _, m := archiveOf(file); m < n {
				out = append(out, file)
			}
		}
	}
	slices.Reverse(out)
	return out
}

// The shapes of a record that matter. One model call can have a record of each of
// the first four, and the first that exists counts.
const (
	chatSpan = iota
	inferenceLog
	turnLog
	agentSpan
	callSpan
	other
)

// shapes tells them apart: a span by its operation or its name, a log by its
// event name or its body. A metric is no shape. It repeats a running count at each
// interval, so its data points are not calls.
var shapes = [other]struct {
	span       bool
	op, prefix string
}{
	chatSpan:     {true, "chat", "chat "},
	inferenceLog: {false, "gen_ai.client.inference.operation.details", "GenAI inference:"},
	turnLog:      {false, "copilot_chat.agent.turn", "copilot_chat.agent.turn"},
	agentSpan:    {true, "invoke_agent", "invoke_agent "},
	callSpan:     {true, "execute_tool", "execute_tool "},
}

const nanoAIUAttr = "github.copilot.nano_aiu"

// rawAttrKeys is the complete list of attributes that UsageEvent.Raw keeps. An
// exporter can write prompts under any other key. The order is that of the audit.
var rawAttrKeys = []string{
	"copilot_chat.chat_session_id",
	"copilot_chat.session_id",
	"copilot_chat.turn.index",
	"event.name",
	"gen_ai.conversation.id",
	"gen_ai.operation.name",
	"gen_ai.provider.name",
	"gen_ai.request.model",
	"gen_ai.response.id",
	"gen_ai.response.model",
	"gen_ai.system",
	"gen_ai.usage.cache_creation.input_tokens",
	"gen_ai.usage.cache_read.input_tokens",
	"gen_ai.usage.cache_write.input_tokens",
	"gen_ai.usage.input_tokens",
	"gen_ai.usage.output_tokens",
	"gen_ai.usage.reasoning.output_tokens",
	"gen_ai.usage.reasoning_tokens",
	"gen_ai.usage.total.token_count",
	"gen_ai.usage.total_tokens",
	"github.copilot.interaction_id",
	nanoAIUAttr,
	"session.id",
	"turn.index",
}

// sessionAttrs is in order of preference. The first four are equally good for the
// session of a trace, and the first record that has one of them sets it.
var sessionAttrs = []string{
	"gen_ai.conversation.id", "copilot_chat.session_id", "copilot_chat.chat_session_id", "session.id",
	"github.copilot.interaction_id", "gen_ai.response.id",
}

// record is what the ledger can need of one export record.
type record struct {
	is                  [other]bool // by shape
	shape, index        int
	trace, span, parent string
	model, session      string
	at                  time.Time // zero if the record has no time
	event               model.UsageEvent
	nano                int64
	stamp               string // hash of a record that has neither ids nor a time
	turn                string
	agent, tool, call   string
}

// export reads one file. Its objects are reused, so a metric allocates nothing
// that stays.
type export struct {
	line, attrs, context jscan.Object

	count  int
	usage  []*record
	tools  []*record
	spans  map[string]*record
	traces map[string]*trace
}

// trace holds what the records of one trace say for those that say nothing.
type trace struct {
	model, session string
	rank           int
}

func (x *export) attr(keys ...string) string {
	for _, key := range keys {
		if s := text(x.attrs.Get(key)); s != "" {
			return s
		}
	}
	return ""
}

// counter returns the first positive count.
func (x *export) counter(keys ...string) int64 {
	for _, key := range keys {
		if n, ok := number(x.attrs.Get(key)); ok && n > 0 {
			return n
		}
	}
	return 0
}

func text(v jscan.Value) string { return strings.TrimSpace(v.Text()) }

func number(v jscan.Value) (int64, bool) {
	if len(v) == 0 {
		return 0, false
	}
	n, ok := v.Loose()
	return max(n, 0), ok && n >= 0
}

// numberValue is number for a decoded value.
func numberValue(v any) (int64, bool) { return number(jscan.Value(fmt.Sprint(v))) }

// read adds one line.
func (x *export) read(raw []byte) {
	if !bytes.Contains(raw, []byte(`"attributes"`)) || !x.line.Parse(raw) {
		return
	}
	hasAttrs, _ := x.line.Obj("attributes", &x.attrs), x.line.Obj("spanContext", &x.context)
	if x.line.Bad != "" {
		return
	}
	x.count++
	typ, name := text(x.line.Get("type")), text(x.line.Get("name"))
	r := record{index: x.count - 1, shape: other}
	r.trace = cmp.Or(text(x.line.Get("traceId")), text(x.context.Get("traceId")))
	isSpan := typ == "span" || typ == "" && name != "" && (text(x.line.Get("spanId")) != "" || text(x.line.Get("traceId")) != "" ||
		x.line.Get("startTime") != nil || x.line.Get("endTime") != nil || x.line.Get("duration") != nil || x.line.Get("kind") != nil)
	if !isSpan && !hasAttrs {
		return
	}
	r.span = cmp.Or(text(x.line.Get("spanId")), text(x.context.Get("spanId")))
	r.parent = text(x.line.Get("parentSpanId"))
	op, label := x.attr("event.name"), cmp.Or(text(x.line.Get("body")), text(x.line.Get("_body")))
	if isSpan {
		op, label = x.attr("gen_ai.operation.name"), name
		if r.span != "" {
			x.spans[r.span] = &r
		}
	}
	for i := callSpan; i >= chatSpan; i-- {
		s := shapes[i]
		if r.is[i] = s.span == isSpan && (op == s.op || strings.HasPrefix(label, s.prefix)); r.is[i] {
			r.shape = i
		}
	}
	r.agent, r.call = x.attr("gen_ai.agent.name"), x.attr("gen_ai.tool.call.id")
	r.model = x.attr("gen_ai.response.model", "gen_ai.request.model")
	rank := 0
	for i, key := range sessionAttrs {
		if r.session = x.attr(key); r.session != "" {
			rank = min(len(sessionAttrs)-i, 3)
			break
		}
	}
	if hasAttrs && r.trace != "" {
		t := x.traces[r.trace]
		if t == nil {
			t = &trace{}
			x.traces[r.trace] = t
		}
		t.model = cmp.Or(t.model, r.model)
		if rank > t.rank {
			t.session, t.rank = r.session, rank
		}
	}
	switch {
	case !hasAttrs:
	case r.shape < callSpan && x.tokens(&r, raw):
		x.usage = append(x.usage, &r)
	case r.is[callSpan]:
		if r.tool = x.attr("gen_ai.tool.name"); r.tool == "" {
			return
		}
		r.at = x.time()
		start := x.line.Get("startTime") // a call is dated by its start
		if t, ok := pair(start); ok {
			r.at = t
		} else if t, ok := scalar(start); ok {
			r.at = t
		}
		x.tools = append(x.tools, &r)
	}
}

// tokens reads the usage of a record. ok is false if it has none.
func (x *export) tokens(r *record, raw []byte) (ok bool) {
	in, out := x.counter("gen_ai.usage.input_tokens"), x.counter("gen_ai.usage.output_tokens")
	read := x.counter("gen_ai.usage.cache_read.input_tokens")
	write := x.counter("gen_ai.usage.cache_write.input_tokens", "gen_ai.usage.cache_creation.input_tokens")
	reasoning := x.counter("gen_ai.usage.reasoning.output_tokens", "gen_ai.usage.reasoning_tokens")
	total := x.counter("gen_ai.usage.total_tokens", "gen_ai.usage.total.token_count")
	// The input includes the cache. Only a total that has room for the cache writes
	// beside the input shows an exporter that keeps them apart.
	in = max(in-read, 0)
	if write <= in && (total <= 0 || in+read+write+out > total) {
		in -= write
	}
	out, reasoning = tokenutil.ApplyTotalFallback(in, out, write, read, reasoning, total)
	if total = cmp.Or(total, in+out+write+read); total == 0 { // reasoning is a part of the output
		return false
	}
	r.at, r.nano = x.time(), x.counter(nanoAIUAttr)
	if r.at.IsZero() && (r.trace == "" || r.span == "") {
		r.stamp = contentStamp(raw)
	}
	if n, ok := number(x.attrs.Get("turn.index")); ok {
		r.turn = strconv.FormatInt(n, 10)
	} else if n, ok := number(x.attrs.Get("copilot_chat.turn.index")); ok {
		r.turn = strconv.FormatInt(n, 10)
	}
	r.event = model.UsageEvent{
		Tool: model.ToolCopilot, Provider: model.ProviderGitHub, Kind: model.KindUsage,
		InputTokens: in, OutputTokens: out, CacheCreationTokens: write, CacheReadTokens: read,
		ReasoningTokens: reasoning, TotalTokens: total, RequestID: x.attr("gen_ai.response.id"), Raw: x.audit(r),
	}
	return true
}

// audit keeps the listed attributes as the exporter wrote them.
func (x *export) audit(r *record) string {
	attrs := []byte{'{'}
	for _, key := range rawAttrKeys {
		if v := x.attrs.Get(key); v != nil {
			attrs = append(append(append(append(attrs, '"'), key...), '"', ':'), v...)
			attrs = append(attrs, ',')
		}
	}
	var w jscan.Writer
	w.Str("traceId", r.trace)
	w.Str("spanId", r.span)
	if !r.at.IsZero() {
		w.Str("timestamp", r.at.Format(time.RFC3339Nano))
	}
	w.Any("attributes", json.RawMessage(append(bytes.TrimSuffix(attrs, []byte{','}), '}')))
	return w.String()
}

// contentStamp hashes a record that has no time, for its key. The time of the file
// would give a new key at each append. The stored keys hash the sorted members.
func contentStamp(raw []byte) string {
	var v map[string]any
	_ = json.Unmarshal(raw, &v) // the line is valid
	b, _ := json.Marshal(v)
	sum := sha1.Sum(b)
	return fmt.Sprintf("c%x", sum[:8])
}

// time returns the time of the record, or the zero time. A span counts when it
// ends.
func (x *export) time() time.Time {
	for _, key := range [...]string{"endTime", "startTime", "hrTime", "_hrTime", "time"} {
		if t, ok := pair(x.line.Get(key)); ok {
			return t
		}
	}
	for _, key := range [...]string{"timestamp", "observedTimestamp"} {
		if t, ok := scalar(x.line.Get(key)); ok {
			return t
		}
	}
	if n, _ := number(x.line.Get("timeUnixNano")); n > 0 {
		return time.UnixMilli(n / 1e6).UTC()
	}
	return time.Time{}
}

// pair reads the [seconds, nanoseconds] form of a time.
func pair(v jscan.Value) (time.Time, bool) {
	var n [2]int64
	i := 0
	for item := range v.Items() {
		if i < len(n) {
			var ok bool
			if n[i], ok = number(item); !ok {
				return time.Time{}, false
			}
		}
		i++
	}
	return time.UnixMilli(n[0]*1000 + n[1]/1e6).UTC(), i >= len(n)
}

// scalar reads a time whose unit follows from its size.
func scalar(v jscan.Value) (time.Time, bool) {
	n, ok := number(v)
	switch {
	case n >= 1e17:
		n /= 1e6
	case n >= 1e14:
		n /= 1e3
	case n < 1e11:
		n *= 1e3
	}
	return time.UnixMilli(n).UTC(), ok
}

// key identifies a call. It needs the index of the record only without ids.
func (r *record) key() string {
	at, index := r.stamp, strconv.Itoa(r.index)
	if !r.at.IsZero() {
		at = strconv.FormatInt(r.at.UnixMilli(), 10)
	}
	kind := "span:"
	switch {
	case r.shape == turnLog && r.trace != "":
		return "agent-turn:" + r.trace + ":" + cmp.Or(r.turn, "idx-"+index)
	case r.shape == turnLog:
		return "agent-turn:" + r.session + ":" + cmp.Or(r.turn, "idx-"+index) + ":" + index
	case r.shape == inferenceLog && r.trace != "" && r.span != "":
		return "log:" + r.trace + ":" + r.span
	case r.trace != "" && r.span != "":
		return r.trace + ":" + r.span
	case r.shape == inferenceLog:
		kind = "log:"
	}
	return kind + r.session + ":" + at + ":" + index
}

// readExport reads the usage and the tool calls of one export file.
func readExport(ctx context.Context, src adapter.Source, f io.Reader, mtime time.Time) (obs adapter.Observation, skipped, err error) {
	x := export{spans: map[string]*record{}, traces: map[string]*trace{}}
	if skipped, err = eachLine(ctx, src.Path, f, x.read); err != nil {
		return obs, nil, err
	}
	for _, r := range slices.Concat(x.usage, x.tools) {
		t := x.traces[r.trace]
		if t == nil {
			t = &trace{}
		}
		r.model = cmp.Or(r.model, t.model, "unknown")
		r.session = cmp.Or(r.session, t.session, r.trace, "unknown-session")
	}
	calls, err := dropArchivedRepeats(ctx, dropRepeats(x.usage, nil), src.Path)
	if err != nil {
		return obs, nil, fmt.Errorf("copilot: read archives of %s: %w", src.Path, err)
	}
	x.addSubAgentCosts(calls, costDBOf(src))
	for _, r := range calls {
		ev := r.event
		ev.Model, ev.SessionID, ev.EventTime, ev.SourcePath = r.model, r.session, r.at, src.Path
		ev.DedupKey = model.ToolCopilot + "|" + r.key()
		if ev.EventTime.IsZero() {
			ev.EventTime = mtime
		}
		// A call without a cost has no price. A zero would say that it was free.
		if cost := microUSDFromNanoAIU(r.nano); cost > 0 {
			ev.SetCost(cost, PriceSourceAIU)
		}
		obs.Events = append(obs.Events, ev)
		// The agent of the session itself has no name.
		if agent := x.above(r, agentSpan); agent != nil && agent.agent != "" {
			obs.TurnContexts = append(obs.TurnContexts, model.TurnContext{
				UsageDedupKey: ev.DedupKey, Tool: model.ToolCopilot, Dimension: model.DimensionAgent, Value: agent.agent,
				SessionID: ev.SessionID, Model: ev.Model, EventTime: ev.EventTime, SourcePath: src.Path,
			})
		}
	}
	for _, r := range x.tools {
		key := r.trace + ":" + r.span
		if r.trace == "" || r.span == "" {
			if key = "call:" + r.call; r.call == "" {
				continue // it has no stable identity
			}
		}
		if r.at.IsZero() {
			r.at = mtime
		}
		obs.Activity = append(obs.Activity, model.ActivityEvent{
			Tool: model.ToolCopilot, Kind: model.ActivityTool, Name: r.tool, SessionID: r.session, EventTime: r.at,
			CallsInTurn: 1, SourcePath: src.Path, DedupKey: model.ToolCopilot + "|tool|" + key,
		})
	}
	return obs, skipped, nil
}

// dropRepeats drops each record that a better shape of the same call makes
// redundant. The records of earlier files take part, but are not returned.
func dropRepeats(calls, earlier []*record) []*record {
	best := make(map[string]int) // by trace and by response, one more than the shape
	keys := func(r *record) [2]string { return [2]string{"t" + r.trace, "r" + r.event.RequestID} }
	for _, r := range slices.Concat(earlier, calls) {
		for _, key := range keys(r) {
			if b := best[key]; len(key) > 1 && (b == 0 || r.shape < b-1) {
				best[key] = r.shape + 1
			}
		}
	}
	return slices.DeleteFunc(calls, func(r *record) bool {
		for _, key := range keys(r) {
			if b := best[key]; b > 0 && b-1 < r.shape {
				return true
			}
		}
		return false
	})
}

// dropArchivedRepeats also drops the repeats of calls in the earlier files of a
// rolled-over export. The CLI writes a summary after its chat spans, so an earlier
// file is read only for a summary without them.
//
// A rollover can also cut the spans above a sub-agent call. The call then has no
// cost and no agent, but its tokens are correct.
func dropArchivedRepeats(ctx context.Context, calls []*record, path string) ([]*record, error) {
	repeat := func(r *record) bool { return r.shape != chatSpan }
	if !slices.ContainsFunc(calls, repeat) {
		return calls, nil
	}
	for _, file := range earlierFiles(path) {
		f, err := os.Open(file) // read-only
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		x := export{spans: map[string]*record{}, traces: map[string]*trace{}}
		_, err = eachLine(ctx, file, f, x.read)
		f.Close()
		if err != nil {
			return nil, err
		}
		if calls = dropRepeats(calls, x.usage); !slices.ContainsFunc(calls, repeat) {
			break
		}
	}
	return calls, nil
}

// maxSpanWalk ends the walk in a cyclic export. A real chain has two links.
const maxSpanWalk = 8

// above returns r, or the nearest span above it, that has the shape.
func (x *export) above(r *record, shape int) *record {
	for hop := 0; r != nil && hop <= maxSpanWalk; hop++ {
		if r.is[shape] {
			return r
		}
		r = x.spans[r.parent]
	}
	return nil
}

// addSubAgentCosts adds the cost of the session store to the calls of sub-agents.
// The tool span above such a call has the id that the store names. When several
// calls are below one tool span, the store does not say how to split the cost, so
// they get none. Without a readable store the calls have no price.
func (x *export) addSubAgentCosts(calls []*record, db string) {
	owned := make(map[string][]*record)
	for _, r := range calls {
		if r.nano > 0 || r.shape != chatSpan {
			continue
		}
		if agent := x.above(r, agentSpan); agent != nil && agent.agent != "" {
			if tool := x.above(agent, callSpan); tool != nil && tool.call != "" {
				owned[tool.call] = append(owned[tool.call], r)
			}
		}
	}
	if db == "" || len(owned) == 0 {
		return
	}
	costs, err := loadSubAgentCosts(db)
	for id, below := range owned {
		if err == nil && len(below) == 1 {
			below[0].nano = costs[id]
		}
	}
}
