// Package clinecli reads the sessions of the Cline CLI. One assistant message with a
// metrics block in <sessions>/<session id>/<session id>.messages.json is one API response.
// The sidecar <session id>.json and the index <db>/sessions.db repeat the same tokens as
// running totals, so they give only projects and origins.
//
// Cline writes no reasoning tokens (left out of outputTokens since 3.0.66) and no usage of
// the request that summarizes a conversation, so both are missing here.
package clinecli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// DirEnv moves the Cline root directory (default <home>/.cline).
	DirEnv = "CLINE_DIR"
	// DataDirEnv moves the data directory (default <root>/data).
	DataDirEnv = "CLINE_DATA_DIR"
	// SessionDataDirEnv moves the sessions directory itself (default <data>/sessions),
	// NOT a parent of it.
	SessionDataDirEnv = "CLINE_SESSION_DATA_DIR"
	// DBDataDirEnv moves the directory of sessions.db (default <data>/db).
	DBDataDirEnv = "CLINE_DB_DATA_DIR"

	messagesSuffix, indexDBName, driverName = ".messages.json", "sessions.db", "sqlite"
	defaultAgent, defaultProject            = "lead", "cline" // lead is the main stream of a session

	// Source.Meta keys that carry the index row to Collect.
	metaSession, metaCwd, metaModel, metaProvider = "session", "cwd", "model", "provider"
)

// Adapter reads Cline CLI session message documents. Read-only.
type Adapter struct{}

// New returns a Cline CLI adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolCline }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Cline" }

// Capabilities declares computed cost and exact activity: a call is in the message that
// paid for it.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: model.ToolCline, Cost: model.CostComputed, Activity: model.ActivityExact,
		Reasoning: model.ReasoningReportFor(model.ToolCline), Tier: model.TierLive}
}

// layout is one Cline installation.
type layout struct{ sessions, db string }

// resolve follows the path chain of Cline. An override names the root or the data directory
// in it. A directory that nothing names stays empty, never relative.
func (Adapter) resolve(cfg adapter.DiscoverConfig) (l layout) {
	data := first(cfg.Overrides[model.ToolCline])
	if data == "" {
		data = first(os.Getenv(DataDirEnv), under(first(os.Getenv(DirEnv), under(cfg.Home, ".cline")), "data"))
		l = layout{first(os.Getenv(SessionDataDirEnv)), first(os.Getenv(DBDataDirEnv))}
	} else if !adapter.IsDir(filepath.Join(data, "sessions")) && !adapter.IsDir(filepath.Join(data, "db")) {
		data = find.Sub(data, "data")
	}
	return layout{first(l.sessions, under(data, "sessions")), first(l.db, under(data, "db"))}
}

func under(dir, name string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

// first returns the first value that is not blank, without surrounding space.
func first(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// Discover lists every document that the index names, then every document in
// <sessions>/*/ that it does not: a pruned index costs metadata, never usage.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	l := a.resolve(cfg)
	srcs := find.Sources{Tool: model.ToolCline, Class: model.EventLevel}
	add := func(row indexRow) {
		path, _ := filepath.Abs(first(row.path))
		if !find.IsFile(path) {
			return // the row is stale, or the entry is no document
		}
		meta := map[string]string{metaSession: first(row.sessionID), metaCwd: first(row.project), metaModel: first(row.model), metaProvider: first(row.provider)}
		maps.DeleteFunc(meta, func(_, v string) bool { return v == "" }) // so that Collect asks the sidecar
		srcs.Add(path, "cline session "+first(row.sessionID, filepath.Base(path)), meta)
	}
	for _, row := range indexRows(ctx, under(l.db, indexDBName)) {
		add(row)
	}
	names, _ := fs.Glob(os.DirFS(l.sessions), "*/*"+messagesSuffix) // it follows a linked directory
	for _, name := range names {
		add(indexRow{sessionID: strings.TrimSuffix(filepath.Base(name), messagesSuffix), path: filepath.Join(l.sessions, name)})
	}
	return srcs.List, ctx.Err()
}

type indexRow struct{ sessionID, path, project, model, provider string }

// indexRows reads the index. Every failure gives fewer rows, because the directories hold
// the same documents.
func indexRows(ctx context.Context, path string) (out []indexRow) {
	if !find.IsFile(path) {
		return nil
	}
	db, err := rodb.Open(path)
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(session_id, ''), messages_path,
		COALESCE(NULLIF(TRIM(cwd), ''), workspace_root, ''), COALESCE(model, ''), COALESCE(provider, '')
		FROM sessions WHERE TRIM(messages_path) != ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var r indexRow
		if rows.Scan(&r.sessionID, &r.path, &r.project, &r.model, &r.provider) == nil {
			out = append(out, r)
		}
	}
	return out
}

// Collect reads one session message document.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental skips an unchanged document, unless its sidecar changed: that can
// change which messages are copies. Cline writes the whole document on every save.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	size, mtime := rodb.File(src.Path)
	sideSize, sideMTime := rodb.File(sidecarPath(src.Path))
	state := `{"sidecarSize":` + strconv.FormatInt(max(sideSize, 0), 10) + `,"sidecarMtime":` + strconv.FormatInt(sideMTime, 10) + "}"
	if cp != nil && cp.Size == size && cp.MTimeNS == mtime && cp.State == state {
		return adapter.Observation{}, nil
	}
	var doc jscan.Object
	err := errors.Join(load(src.Path, &doc), ctx.Err())
	if list := doc.Get("messages"); err == nil && len(list) > 0 && list[0] != '[' && !list.Null() {
		err = adapter.ErrSourceFormat
	}
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("cline: read %s: %w", src.Path, err)
	}
	obs, final := build(&doc, src)
	if final {
		obs.Checkpoint = &model.SourceCheckpoint{Tool: model.ToolCline, SourcePath: src.Path, Size: size, MTimeNS: mtime, State: state}
	}
	return obs, nil
}

// load parses one file. One that is not regular counts as missing: a named pipe can block.
func load(path string, o *jscan.Object) error {
	if !find.IsFile(path) {
		return os.ErrNotExist
	}
	raw, err := os.ReadFile(path)
	if err == nil && !o.Parse(raw) {
		if err = errors.New("malformed JSON"); jscan.Valid(raw) {
			err = adapter.ErrSourceFormat
		}
	}
	return err
}

// build reports false while the origin of some messages is not known, so that no checkpoint
// hides them.
func build(doc *jscan.Object, src adapter.Source) (obs adapter.Observation, final bool) {
	base := strings.TrimSuffix(filepath.Base(src.Path), messagesSuffix)
	sessionID, agent := first(doc.Str("sessionId"), src.Meta[metaSession], base), first(doc.Str("agent"), defaultAgent)
	msgs, events, calls := decodeMessages(doc.Get("messages"))
	side, sideErr := readSidecar(sidecarPath(src.Path))
	project := first(src.Meta[metaCwd], side.file.Str("cwd"), side.file.Str("workspace_root"), defaultProject)
	// A subagent document holds only its own messages.
	if final = agent != defaultAgent; !final {
		var origin jscan.Object
		doc.Obj("origin", &origin)
		final = markCopies(msgs, sessionID, src.Path, origin.Str("mode"), side, sideErr)
	}
	obs.Events, obs.Activity = make([]model.UsageEvent, 0, events), make([]model.ActivityEvent, 0, calls)
	for _, m := range msgs {
		at := time.UnixMilli(m.TS).UTC()
		if m.TS <= 0 {
			at = jscan.ParseTime(doc.Str("updated_at"))
		}
		if m.ID == "" || m.copied || at.IsZero() {
			continue
		}
		key, usageKey, mdl := "cline|"+sessionID+"|"+agent+"|"+m.ID, "", first(m.ModelInfo.ID, src.Meta[metaModel])
		input, output := adapter.NonNeg(m.Metrics.InputTokens), adapter.NonNeg(m.Metrics.OutputTokens)
		read, write := adapter.NonNeg(m.Metrics.CacheReadTokens), adapter.NonNeg(m.Metrics.CacheWriteTokens)
		// Cline copies the counters of each provider verbatim: cache counts that fit in the
		// input are a part of it, and others are not.
		if read+write <= input {
			input -= read + write
		}
		if total := input + output + read + write; total > 0 {
			usageKey = key
			raw, _ := json.Marshal(m)
			obs.Events = append(obs.Events, model.UsageEvent{
				Tool: model.ToolCline, Model: mdl, Provider: first(m.ModelInfo.Provider, src.Meta[metaProvider]),
				SessionID: sessionID, Project: project, EventTime: at, MessageID: m.ID, SourcePath: src.Path,
				InputTokens: input, OutputTokens: output, CacheCreationTokens: write, CacheReadTokens: read, TotalTokens: total,
				DedupKey: key, Kind: model.KindUsage, Raw: string(raw)})
		}
		for seq, call := range m.calls {
			// Without an id, the position of the call survives a rewrite of the document.
			obs.Activity = append(obs.Activity, model.ActivityEvent{
				Tool: model.ToolCline, Kind: model.ActivityTool, Name: call.Name, SessionID: sessionID, Project: project, Model: mdl,
				EventTime: at, UsageDedupKey: usageKey, MessageID: m.ID, TurnSeq: seq, CallsInTurn: len(m.calls),
				SourcePath: src.Path, DedupKey: key + "|call|" + first(call.ID, "idx"+strconv.Itoa(seq))})
		}
	}
	return obs, final
}

// message is one answer; any other message keeps only its time. Its JSON is the audit payload.
type message struct {
	ID        string    `json:"id"`
	Role      string    `json:"role"`
	TS        int64     `json:"ts"`
	ModelInfo modelInfo `json:"modelInfo,omitzero"`
	Metrics   metrics   `json:"metrics,omitzero"`
	calls     []contentBlock
	copied    bool
}

type modelInfo struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
}

// metrics is the usage of one API response. Cline records no reasoning counter.
type metrics struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	CacheReadTokens  int64 `json:"cacheReadTokens"`
	CacheWriteTokens int64 `json:"cacheWriteTokens"`
}

// contentBlock is a tool call. Its input has no field here.
type contentBlock struct{ Type, ID, Name string }

// decodeMessages also counts the answers and the calls. A field of a wrong type reads as
// empty and costs only itself.
func decodeMessages(list jscan.Value) (msgs []message, events, calls int) {
	var o, sub jscan.Object
	for item := range list.Items() {
		o.Parse(item)
		m := message{TS: o.Int("ts")}
		if role := o.Str("role"); strings.EqualFold(strings.TrimSpace(role), "assistant") {
			m.ID, m.Role = first(o.Str("id")), role
			o.Obj("modelInfo", &sub)
			m.ModelInfo = modelInfo{sub.Str("id"), sub.Str("provider")}
			o.Obj("metrics", &sub)
			m.Metrics = metrics{sub.Int("inputTokens"), sub.Int("outputTokens"), sub.Int("cacheReadTokens"), sub.Int("cacheWriteTokens")}
			for block := range o.Get("content").Items() {
				sub.Parse(block)
				if c := (contentBlock{sub.Str("type"), sub.Str("id"), first(sub.Str("name"))}); c.Type == "tool_use" && c.Name != "" {
					m.calls = append(m.calls, c)
				}
			}
			events, calls = events+1, calls+len(m.calls)
		}
		msgs = append(msgs, m)
	}
	return msgs, events, calls
}

func sidecarPath(doc string) string { return strings.TrimSuffix(doc, messagesSuffix) + ".json" }

// sidecar is <session id>.json, with the parts that tell the origin of a session.
type sidecar struct{ file, metadata, fork, importedFrom jscan.Object }

func readSidecar(path string) (s sidecar, err error) {
	if err = load(path, &s.file); err != nil && !errors.Is(err, adapter.ErrSourceFormat) {
		return sidecar{}, err
	}
	s.file.Obj("metadata", &s.metadata)
	s.metadata.Obj("fork", &s.fork)
	s.metadata.Obj("importedFrom", &s.importedFrom)
	return s, nil
}

// markCopies marks the messages of a main document that are copies: their usage is counted
// elsewhere, and the new session id hides that from the dedup key. It reports false when the
// files do not settle the origin yet.
//
//   - A fork or a restore: the messages that the source document holds too.
//   - An import: messages with a bare nanoid, and messages without the "msg_" id of Cline
//     that are older than the import. An import without its mark waits for it.
//   - Any other case, also a lost source: the leading messages older than the session.
func markCopies(msgs []message, sessionID, path, mode string, side sidecar, sideErr error) (final bool) {
	created, since := sessionIDTime(sessionID), int64(0)
	var ids map[string]bool
	all, bare := false, false
	// A fork inherits the other marks of its source, so its own mark comes first.
	source, importedAt := first(side.fork.Str("forkedFromSessionId"), side.metadata.Str("restoredFromSessionId")), side.importedFrom.Str("importedAt")
	switch {
	case source != "" && source != sessionID:
		var err error
		ids, err = sourceMessageIDs(path, source)
		for _, stamp := range []string{side.fork.Str("forkedAt"), side.file.Str("started_at")} {
			if created == 0 {
				created = max(jscan.ParseTime(stamp).UnixMilli(), 0)
			}
		}
		if final = err == nil || errors.Is(err, os.ErrNotExist); err == nil {
			created = 0 // the ids are proof, and the times are none
		}
	case side.importedFrom.Str("tool")+importedAt != "":
		final, bare = true, true
		since = max(created, 1, jscan.ParseTime(importedAt).UnixMilli()) // an undated message is a copy
	case strings.EqualFold(first(mode), "import"):
		all = true
	case sideErr == nil:
		final = true
	default: // only the ids show an import: Cline 3.0.61 wrote no mode
		final, bare = errors.Is(sideErr, os.ErrNotExist), true
	}
	// An undated message belongs to the messages before it.
	older := len(msgs) > 0 && msgs[0].TS > 0
	for i := range msgs {
		m := &msgs[i]
		older = older && m.TS < created
		imported := bare && isBareNanoid(m.ID)
		m.copied = all || older || imported || ids[m.ID] || since > 0 && m.TS < since && !strings.HasPrefix(m.ID, "msg_")
		final = final && (since > 0 || older || !imported)
	}
	return final
}

// sourceMessageIDs reads the message ids of another session in the same directory.
func sourceMessageIDs(path, source string) (map[string]bool, error) {
	var doc, m jscan.Object
	ids := make(map[string]bool)
	if source != filepath.Base(source) || strings.Trim(source, ".") == "" {
		return nil, os.ErrNotExist // not a session id: never leave the directory
	}
	if err := load(filepath.Join(filepath.Dir(filepath.Dir(path)), source, source+messagesSuffix), &doc); err != nil {
		return nil, err
	}
	for item := range doc.Get("messages").Items() {
		m.Parse(item)
		ids[first(m.Str("id"))] = true
	}
	return ids, nil
}

// isBareNanoid reports the form of id that Cline gives a message without one.
func isBareNanoid(id string) bool {
	return len(id) == 21 && !strings.HasPrefix(id, "msg_") &&
		strings.Trim(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz-_") == ""
}

// sessionIDTime returns the unix milliseconds in <13 digits>_<random>, or zero.
func sessionIDTime(sessionID string) int64 {
	stamp, _, found := strings.Cut(sessionID, "_")
	if ms, err := strconv.ParseInt(stamp, 10, 64); found && len(stamp) == 13 && err == nil {
		return max(ms, 0)
	}
	return 0
}
