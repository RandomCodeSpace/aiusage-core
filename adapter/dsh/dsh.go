// Package dsh reads the session logs of DSH, the DeepSeek Harness:
// sessions/<project>/<session>/session[.vN].jsonl[.zstd] below DSH_HOME (default
// ~/.dsh). A compressed log is a series of independent zstd frames.
//
// When a new DSH continues an old session, it writes the history again to a file
// of its own format and keeps the old one. A fork starts with a copy of the log of
// its parent. All files are read, because the keys come from message ids, which
// the copies keep.
//
// DSH reports the usage of a call two times: in a stream chunk and in the
// assistant message. Only the message counts. A failed call has no message, so the
// last usage chunk of its attempt counts.
//
// The token counts are disjoint, and reasoning is a part of the output. A step is
// one model call with the tools it asked for, so a tool call and the usage that
// paid for it share their (turn, step).
package dsh

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// HomeEnv names the variable that moves the DSH home. It can be a list.
const HomeEnv = "DSH_HOME"

const (
	defaultHomeDir  = ".dsh"
	dirSessions     = "sessions"
	transcriptPlain = "session.jsonl"
	transcriptZstd  = "session.jsonl.zstd"

	maxDecoded = 1 << 30   // bytes of one decompressed log
	maxWindow  = 128 << 20 // the largest zstd window that DSH itself reads
	maxLine    = 64 << 20
)

// versionedTranscript matches the names from format 1 on.
var versionedTranscript = regexp.MustCompile(`^session\.v[1-9][0-9]*\.jsonl(\.zstd)?$`)

// Adapter reads DSH session logs. Read-only.
type Adapter struct{}

// New returns a DSH adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolDSH }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "DSH" }

// Capabilities declares exact activity: a call and its usage share their step.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool: model.ToolDSH, Cost: model.CostComputed, Activity: model.ActivityExact,
		Reasoning: model.ReasoningReportFor(model.ToolDSH), Tier: model.TierLive,
	}
}

// Discover lists the logs of every home. The name of a project directory is a
// shortened path, so the project comes from the header of the log.
func (Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	homes := find.Roots(os.Getenv(HomeEnv))
	if len(homes) == 0 {
		def := ""
		if cfg.Home != "" {
			def = filepath.Join(cfg.Home, defaultHomeDir)
		}
		homes = []string{cfg.Root(model.ToolDSH, def)}
	}
	srcs := find.Sources{Tool: model.ToolDSH, Class: model.EventLevel}
	match := func(name string) bool {
		return name == transcriptPlain || name == transcriptZstd || versionedTranscript.MatchString(name)
	}
	for _, home := range homes {
		if home != "" {
			root := find.Sub(home, dirSessions)
			_ = find.Walk(ctx, root, match, func(path string, _ fs.DirEntry) {
				srcs.Add(path, "dsh session "+filepath.Base(filepath.Dir(path)), map[string]string{"root": root})
			})
		}
	}
	slices.SortFunc(srcs.List, func(a, b adapter.Source) int { return strings.Compare(a.Path, b.Path) })
	return srcs.List, nil
}

// Collect reads one log in full.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged log and reads any other in full: DSH can
// encode the end of a log again, so an offset into it does not stay valid.
func (Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	if tail.UnchangedPath(cp, src.Path) {
		return adapter.Observation{}, nil
	}
	return tail.Open("dsh", src.Path, func(f io.ReadSeeker, fi os.FileInfo) (adapter.Observation, error) {
		var r io.Reader = f
		if strings.HasSuffix(src.Path, ".zstd") {
			dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
			if err != nil {
				return adapter.Observation{}, fmt.Errorf("dsh: read %s: %w", src.Path, err)
			}
			defer dec.Close()
			r = &boundedReader{r: dec, left: maxDecoded}
		}
		t := transcript{path: src.Path, mtime: fi.ModTime().UTC(), steps: map[step]*anchor{}, usageSeqs: map[int64]bool{}}
		unread := t.read(ctx, r)
		var errs []error
		if t.format != nil {
			errs = append(errs, fmt.Errorf("dsh: %s: %w", src.Path, t.format))
		}
		if unread != nil {
			errs = append(errs, fmt.Errorf("dsh: partial read of %s: %w", src.Path, unread))
		}
		if len(errs) == 0 {
			t.obs.Checkpoint = tail.Checkpoint(model.ToolDSH, src.Path, fi, 0, "")
		}
		if t.skipped > 0 {
			errs = append(errs, fmt.Errorf("dsh: skipped %d unparseable record(s) in %s", t.skipped, src.Path))
		}
		return t.obs, errors.Join(errs...)
	})
}

var errTooLarge = fmt.Errorf("decompressed transcript exceeds %d bytes", int64(maxDecoded))

// boundedReader ends a stream that is too large with an error. An end of file
// would look like a complete read.
type boundedReader struct {
	r    io.Reader
	left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errTooLarge
	}
	n, err := b.r.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}

// The types below are the complete list of what is read. They have no member for
// a text, an argument, a result or a prompt, so none of these becomes a value.

type header struct {
	version, createdAt, seedLength int64
	id, cwd, agentPreset, parent   string
	// A fork starts with copied records: seedLength of them in formats 0 and 1.
	// Later formats set isSeeded, and session/end-seed ends the copy.
	isSeeded bool
}

type envelope struct {
	kind   string
	seq    int64 // -1 without a number
	time   int64
	data   jscan.Value
	chunks seqRanges // the stream chunks that a message replaces
}

// step names one model call of a session.
type step struct{ turn, step int64 }

type messageSource struct{ provider, model, responseModel, responseID string }

type assistantData struct {
	step
	id       string
	source   messageSource
	usage    tokenUsage
	stream   tokenUsage // the last usage chunk of the embedded stream, which is final
	streamAt int64
}

type toolCallData struct {
	step
	id, name string
}

type summaryData struct {
	id, provider, model string
	usage               tokenUsage
}

type (
	attemptData    = assistantData // without a message
	requestCtxData = summaryData   // only provider and model
	auditUsage     = tokenUsage
)

// tokenUsage has the counts in the order of usageKeys.
type tokenUsage struct {
	given bool // there is a usage object
	has   [5]bool
	n     [5]int64
}

var usageKeys = [5]string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "reasoningTokens"}

// reported tells whether the counters that DSH always writes are there. Without
// this check a renamed counter would read as zero.
func (u tokenUsage) reported() bool { return u.has[0] && u.has[1] }

// counts returns the counts without negative ones.
func (u tokenUsage) counts() (n [5]int64) {
	for i := range n {
		n[i] = max(u.n[i], 0)
	}
	return n
}

// seqRanges is a list of record numbers. DSH writes three or more in a row as one
// [first, last] pair. A pair is not expanded: a damaged one can name any number.
type seqRanges [][2]int64

// UnmarshalJSON accepts numbers and ascending pairs.
func (r *seqRanges) UnmarshalJSON(b []byte) error {
	if b[0] == 'n' {
		return nil
	}
	*r = seqRanges{}
	ok := b[0] == '['
	for item := range jscan.Value(b).Items() {
		pair := []jscan.Value{item, item}
		if item[0] == '[' {
			pair = slices.Collect(item.Items())
		}
		if ok = len(pair) == 2; ok {
			first, isInt := pair[0].Int()
			last, isInt2 := pair[1].Int()
			ok = isInt && isInt2 && first >= 0 && first <= last
			*r = append(*r, [2]int64{first, last})
		}
		if !ok {
			break
		}
	}
	if !ok {
		return errors.New("sourceEventSeqs entry is not a seq or an ascending pair")
	}
	return nil
}

// MarshalJSON writes the form that DSH uses.
func (r seqRanges) MarshalJSON() ([]byte, error) {
	out := make([]any, len(r))
	for i, pair := range r {
		out[i] = pair
		if pair[0] == pair[1] {
			out[i] = pair[0]
		}
	}
	return json.Marshal(out)
}

// containsAny reports whether the list names one of the seqs.
func (r seqRanges) containsAny(seqs map[int64]bool) bool {
	for seq := range seqs {
		if slices.ContainsFunc(r, func(pair [2]int64) bool { return seq >= pair[0] && seq <= pair[1] }) {
			return true
		}
	}
	return false
}

// auditRecord is the complete list of what UsageEvent.Raw keeps.
type auditRecord struct {
	step
	id     string
	source messageSource
	usage  auditUsage
}

func (a auditRecord) text(env envelope) string {
	var w, usage jscan.Writer
	w.Int("seq", env.seq)
	w.Opt("time", env.time)
	w.Opt("turn", a.turn)
	w.Opt("step", a.step.step)
	w.Str("messageId", a.id)
	w.Str("provider", a.source.provider)
	w.Str("model", a.source.model)
	w.Str("responseModel", a.source.responseModel)
	w.Str("responseId", a.source.responseID)
	for i, key := range usageKeys {
		if a.usage.has[i] {
			usage.Int(key, a.usage.n[i])
		}
	}
	w.Any("usage", json.RawMessage(usage.String()))
	if a.id != "" && len(env.chunks) > 0 {
		w.Any("sourceEventSeqs", env.chunks)
	}
	return w.String()
}

// transcript is the state of one read. Its objects are reused.
type transcript struct {
	path   string
	mtime  time.Time
	header header

	obs        adapter.Observation
	format     error
	skipped    int
	recognized bool
	seedEnded  bool

	provider, model string // of the last request, for a message that names none
	usageSeqs       map[int64]bool
	steps           map[step]*anchor
	calls           []call

	line, data, message, source, replay, response, item, chunk, counters jscan.Object
}

// anchor is the assistant message of a step. With two of them the step does not
// say which one paid, so its calls stay unattributed.
type anchor struct {
	count                      int
	messageID, model, usageKey string
}

// call waits for the end of the file, because its message can come after it.
type call struct {
	toolCallData
	seq       int64
	when      time.Time
	inherited bool // copied from the parent of a fork
}

// read reads the log and returns the error that ended it early.
func (t *transcript) read(ctx context.Context, r io.Reader) error {
	lines := tail.New(r, 0, maxLine)
	defer lines.Close()
	first, torn := true, false
	for !torn && lines.Next(ctx) {
		raw := lines.Raw
		switch torn = len(raw) > 0 && lines.Torn(); {
		case torn || len(raw) == 0 && !lines.Long:
			continue
		case first && !lines.Long && t.start(raw):
			t.recognized = true
		case first || lines.Long || !t.record(raw):
			t.skipped++
		}
		first = false
	}
	err := lines.Err()
	if torn {
		err = io.ErrUnexpectedEOF
	}
	if !first && !t.recognized && err == nil {
		t.drift("no recognized session records")
	}
	if t.header.isSeeded && !t.seedEnded {
		t.endSeed() // the marker precedes the first record of the child
	}
	t.addCalls()
	return err
}

// start reads the first line.
func (t *transcript) start(raw []byte) bool {
	o := &t.line
	if !o.Parse(raw) {
		return false
	}
	h := header{
		version: o.Int("version"), createdAt: o.Int("createdAt"), seedLength: o.Int("seedLength"), id: o.Str("id"),
		cwd: o.Str("cwd"), agentPreset: o.Str("agentPreset"), parent: o.Str("parentSession"),
	}
	seeded := string(o.Get("isSeeded"))
	h.isSeeded = seeded == "true"
	if o.Str("type") != "session" || o.Bad != "" || !h.isSeeded && seeded != "" && seeded != "false" && seeded != "null" {
		return false
	}
	t.header = h
	return true
}

func (t *transcript) drift(reason string) {
	t.format = errors.Join(t.format, fmt.Errorf("%w: %s", adapter.ErrSourceFormat, reason))
}

// ignored reports a record that cannot change the result, by its type alone. A
// record that names a usage chunk is not ignored: it can be a message under a new
// type name.
func (t *transcript) ignored(raw []byte) bool {
	rest, ok := bytes.CutPrefix(raw, []byte(`{"type":"`))
	typ, _, whole := bytes.Cut(rest, []byte{'"'})
	switch string(typ) {
	case "assistant/message", "assistant/attempt", "compaction/summary", "tool/call", "request/context", "session/end-seed":
		return false
	}
	return ok && whole && !bytes.Contains(raw, []byte(`"usage"`)) &&
		(len(t.usageSeqs) == 0 || !bytes.Contains(raw, []byte("sourceEventSeqs")))
}

// record reads one line after the header. It returns false for a line that cannot
// be decoded.
func (t *transcript) record(raw []byte) bool {
	if t.ignored(raw) {
		return true
	}
	if !t.line.Parse(raw) {
		return string(raw) == "null"
	}
	env := envelope{kind: t.line.Str("type"), seq: -1, time: t.line.Int("time"), data: t.line.Get("data")}
	if present(t.line.Get("seq")) {
		env.seq = t.line.Int("seq")
	}
	bad := t.line.Bad != ""
	if chunks := t.line.Get("sourceEventSeqs"); chunks != nil {
		bad = env.chunks.UnmarshalJSON(chunks) != nil || bad
	}
	isMessage := env.kind == "assistant/message"
	// Such a message must be complete, or the format has changed.
	expected := env.chunks.containsAny(t.usageSeqs)
	strict := env.chunks != nil && (isMessage || expected) || isMessage && t.header.version >= 2
	switch {
	case bad:
		if strict {
			t.rejectMessage(env, "malformed collapsed assistant record")
		}
		return false
	case strict && (!isMessage || env.seq < 0 || env.time <= 0):
		t.rejectMessage(env, "collapsed assistant record missing type, seq or time")
		return true
	}
	t.fits() // a mark of the last record can be left
	valid := t.data.Parse(env.data) || env.data.Null()
	switch env.kind {
	case "assistant/chunk":
		if t.data.Obj("chunk", &t.chunk); env.seq >= 0 && t.chunk.Str("type") == "usage" && t.usage(&t.chunk).given && t.fits() {
			t.usageSeqs[env.seq] = true
		}
	case "request/context":
		t.recognized = true
		if d := t.route(); t.fits() {
			t.model, t.provider = cmp.Or(d.model, t.model), cmp.Or(d.provider, t.provider)
		}
	case "tool/call":
		t.recognized = true
		c := call{toolCallData{t.step(), t.data.Str("callId"), t.data.Str("name")}, env.seq, t.when(env.time), false}
		if !valid || !t.fits() {
			return false
		}
		if c.name != "" {
			t.calls = append(t.calls, c)
		}
	case "session/end-seed":
		if t.header.version >= 2 && string(t.data.Get("inherited")) == "true" {
			t.endSeed()
		}
	case "assistant/message":
		t.recognized = true
		return t.answer(env, valid, strict, expected)
	case "assistant/attempt":
		return t.attempt(env, valid)
	case "compaction/summary":
		return t.header.version < 1 || t.summary(env, valid)
	}
	return true
}

func present(v jscan.Value) bool { return len(v) > 0 && !v.Null() }

// fits reports whether every member of the last payload had its type. It clears
// the marks, because an object that a record does not have keeps the old one.
func (t *transcript) fits() bool {
	ok := true
	for _, o := range [...]*jscan.Object{&t.data, &t.message, &t.source, &t.replay, &t.response, &t.item, &t.chunk} {
		ok = ok && o.Bad == ""
		o.Bad = ""
	}
	return ok
}

func (t *transcript) step() step { return step{t.data.Int("turn"), t.data.Int("step")} }

func (t *transcript) route() requestCtxData {
	return requestCtxData{provider: t.data.Str("provider"), model: t.data.Str("model")}
}

func (t *transcript) usage(of *jscan.Object) (u tokenUsage) {
	u.given = of.Obj("usage", &t.counters)
	for i, key := range usageKeys {
		if present(t.counters.Get(key)) {
			u.has[i], u.n[i] = true, t.counters.Int(key)
		}
	}
	if t.counters.Bad != "" {
		of.Bad = "usage" // the next usage object clears the mark
	}
	return u
}

// payload reads the data of a message or an attempt.
func (t *transcript) payload() (d assistantData) {
	d.step, d.usage = t.step(), t.usage(&t.data)
	t.data.Obj("message", &t.message)
	d.id, d.source = t.message.Str("id"), t.origin()
	stream := t.data.Get("stream")
	if present(stream) && stream[0] != '[' {
		t.data.Bad = "stream"
	}
	for item := range stream.Items() {
		if !bytes.Contains(item, []byte(`"usage"`)) {
			continue
		}
		if !t.item.Parse(item) {
			t.data.Bad = "stream"
		}
		t.item.Obj("chunk", &t.chunk)
		u, at := t.usage(&t.chunk), t.item.Int("time")
		if t.chunk.Str("type") == "usage" {
			d.stream, d.streamAt = u, at
			d.stream.given = true // without counters it is empty, not absent
		}
		if t.item.Bad+t.chunk.Bad != "" {
			t.data.Bad = "stream"
		}
	}
	return d
}

// origin reads who answered: the route, and what the provider said.
func (t *transcript) origin() messageSource {
	t.message.Obj("source", &t.source)
	t.source.Obj("replayState", &t.replay)
	t.replay.Obj("response", &t.response) // one level deeper since 0.1.0-rc.7
	s := messageSource{t.source.Str("provider"), t.source.Str("model"), t.response.Str("responseModel"), t.response.Str("responseId")}
	if older := (messageSource{s.provider, s.model, t.replay.Str("responseModel"), t.replay.Str("responseId")}); s.responseModel+s.responseID == "" {
		return older
	}
	return s
}

func (t *transcript) answer(env envelope, valid, strict, expected bool) bool {
	d := t.payload()
	switch {
	case !t.fits() || !valid:
		if strict {
			t.rejectMessage(env, "malformed collapsed assistant data")
		}
		return false
	case strict && strings.TrimSpace(d.id) == "":
		t.rejectMessage(env, "collapsed assistant message missing id")
		return true
	case strict && (!d.usage.given && (expected || d.stream.given) || d.usage.given && !d.usage.reported()):
		// A provider can report no usage, but not after a usage chunk.
		t.rejectMessage(env, "collapsed assistant message missing reported input/output usage")
		return true
	}
	mdl := cmp.Or(d.source.model, t.model)
	a := t.anchor(d.step, d.id, mdl)
	if d.usage.counts() == [5]int64{} {
		return true
	}
	// The id is the same in the copies of a fork. A record of another writer can
	// have none.
	a.usageKey = model.ToolDSH + "|msg|" + d.id
	if d.id == "" {
		a.usageKey = model.ToolDSH + "|" + t.header.id + "|seq|" + strconv.FormatInt(env.seq, 10)
	}
	t.add(env, a.usageKey, mdl, cmp.Or(d.source.provider, t.provider), auditRecord{d.step, d.id, d.source, d.usage})
	return true
}

// attempt counts a failed call. It has no id, but its usage chunk keeps its time
// and counts in a fork and in a new format, so these are the key.
func (t *transcript) attempt(env envelope, valid bool) bool {
	d := t.payload()
	n := d.stream.counts()
	switch {
	case !t.fits() || !valid:
		t.drift("malformed assistant attempt data")
		return false
	case d.stream.given && (!d.stream.reported() || d.streamAt <= 0):
		t.drift("assistant attempt usage missing input, output or time")
	case n != [5]int64{}:
		key := fmt.Sprintf("%s|attempt|%d|%d|%d|%d|%d|%d|%d", model.ToolDSH, d.streamAt, d.turn, d.step.step, n[0], n[1], n[2], n[3])
		t.add(env, key, t.model, t.provider, auditRecord{step: d.step, usage: d.stream})
	}
	return true
}

// summary counts the call that wrote the summary of a compaction. Format 0 did not
// report all of them.
func (t *transcript) summary(env envelope, valid bool) bool {
	d := t.route()
	d.id, d.usage = t.data.Str("compactionId"), t.usage(&t.data)
	switch {
	case !t.fits() || !valid:
		t.drift("malformed compaction summary data")
		return false
	case d.usage.given && (strings.TrimSpace(d.id) == "" || !d.usage.reported()):
		t.drift("compaction summary usage missing compactionId, input or output")
	case d.usage.counts() != [5]int64{}:
		t.add(env, model.ToolDSH+"|compaction|"+d.id, d.model, d.provider,
			auditRecord{source: messageSource{provider: d.provider, model: d.model}, usage: d.usage})
	}
	return true
}

// anchor counts a message for its step.
func (t *transcript) anchor(at step, messageID, mdl string) *anchor {
	a := t.steps[at]
	if a == nil {
		a = &anchor{messageID: messageID, model: mdl}
		t.steps[at] = a
	}
	a.count++
	return a
}

// rejectMessage reports a message of an unknown format. It still counts for its
// step: the calls must not go to another message, and they must keep their keys
// when the message can be read later.
func (t *transcript) rejectMessage(env envelope, reason string) {
	t.drift(reason)
	valid := t.data.Parse(env.data)
	at := t.step()
	if !valid || t.data.Bad != "" || at.turn <= 0 || at.step <= 0 {
		return
	}
	t.data.Obj("message", &t.message)
	id, mdl := t.message.Str("id"), t.origin().model
	if !t.fits() || strings.TrimSpace(id) == "" {
		id, mdl = "", ""
	}
	t.anchor(at, id, mdl)
}

// add stores one model call, and the agent that made it. A record that a fork
// copied has the agent of the parent, which only the log of the parent knows.
func (t *transcript) add(env envelope, key, mdl, provider string, a auditRecord) {
	n := a.usage.counts()
	ev := model.UsageEvent{
		Tool: model.ToolDSH, Model: mdl, Provider: provider, SessionID: t.header.id, Project: t.header.cwd,
		EventTime: t.when(env.time), InputTokens: n[0], OutputTokens: n[1], CacheReadTokens: n[2], CacheCreationTokens: n[3],
		ReasoningTokens: min(n[4], n[1]), TotalTokens: n[0] + n[1] + n[2] + n[3], MessageID: a.id,
		RequestID: a.source.responseID, SourcePath: t.path, DedupKey: key, Kind: model.KindUsage, Raw: a.text(env),
	}
	t.obs.Events = append(t.obs.Events, ev)
	if t.header.agentPreset == "" || t.header.seedLength > 0 && env.seq < t.header.seedLength {
		return
	}
	t.obs.TurnContexts = append(t.obs.TurnContexts, model.TurnContext{
		UsageDedupKey: key, Tool: model.ToolDSH, Dimension: model.DimensionAgent, Value: t.header.agentPreset,
		SessionID: ev.SessionID, Project: ev.Project, Model: mdl, EventTime: ev.EventTime, SourcePath: t.path,
	})
}

// endSeed ends the copied part of a fork. All records before it are those of the
// parent, and must name it: the log that is read first gives a row its session.
func (t *transcript) endSeed() {
	t.seedEnded, t.obs.TurnContexts = true, nil
	for i := range t.calls {
		t.calls[i].inherited = true
	}
	for i := range t.obs.Events {
		t.obs.Events[i].SessionID = cmp.Or(t.header.parent, t.obs.Events[i].SessionID)
	}
}

// addCalls joins each call to the message of its step.
func (t *transcript) addCalls() {
	total, seen := map[step]int{}, map[step]int{}
	for _, c := range t.calls {
		total[c.step]++
	}
	for _, c := range t.calls {
		a := t.steps[c.step]
		if a == nil || a.count != 1 {
			a = &anchor{}
		}
		session, seq := t.header.id, strconv.FormatInt(c.seq, 10)
		if c.inherited {
			session = cmp.Or(t.header.parent, session)
		}
		// The id of a call is unique only within its message.
		key := model.ToolDSH + "|call|" + a.messageID + "|" + cmp.Or(c.id, "#"+seq)
		if a.messageID == "" {
			key = model.ToolDSH + "|call|" + session + "|seq|" + seq
		}
		t.obs.Activity = append(t.obs.Activity, model.ActivityEvent{
			Tool: model.ToolDSH, Kind: model.ActivityTool, Name: c.name, SessionID: session, Project: t.header.cwd,
			Model: a.model, EventTime: c.when, UsageDedupKey: a.usageKey, MessageID: a.messageID, TurnSeq: seen[c.step],
			CallsInTurn: total[c.step], SourcePath: t.path, DedupKey: key,
		})
		seen[c.step]++
	}
}

// when falls back to the start of the session, then to the time of the file.
func (t *transcript) when(ms int64) time.Time {
	if ms = cmp.Or(max(ms, 0), max(t.header.createdAt, 0)); ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	return t.mtime
}
