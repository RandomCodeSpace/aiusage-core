// Package opencode reads OpenCode databases and legacy JSON trees.
package opencode

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tokenutil"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// DataDirEnv lists OpenCode data directories.
	DataDirEnv = "OPENCODE_DATA_DIR"

	messageDirName, storageDirName, kindDB, kindJSON = "message", "storage", "db", "json"
)

// Adapter reads OpenCode usage.
type Adapter struct{}

// New returns an OpenCode adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the tool identifier.
func (Adapter) ID() string { return model.ToolOpenCode }

// DisplayName returns the tool name.
func (Adapter) DisplayName() string { return "opencode" }

// Capabilities describes the available usage data.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: a.ID(), Cost: model.CostComputed, Activity: model.ActivityExact,
		Reasoning: model.ReasoningReportFor(a.ID()), Tier: model.TierLive}
}

// Discover prefers the database when both sources have the same message.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	dirs := find.Roots(os.Getenv(DataDirEnv))
	if len(dirs) == 0 {
		def := ""
		if cfg.Home != "" {
			def = filepath.Join(cfg.Home, ".local", "share", "opencode")
		}
		dirs = []string{cfg.Root(a.ID(), def)}
	}
	sources := find.Sources{Tool: a.ID(), Class: model.EventLevel}
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return sources.List, ctx.Err()
		}
		if dir == "" {
			continue
		}
		if db := findDB(dir); db != "" {
			sources.Add(db, "opencode db "+filepath.Base(db), map[string]string{"kind": kindDB})
		}
		if path := filepath.Join(dir, storageDirName, messageDirName); adapter.IsDir(path) {
			sources.Add(path, "opencode messages "+dir, map[string]string{"kind": kindJSON})
		}
	}
	return sources.List, nil
}

func findDB(dir string) string {
	if p := filepath.Join(dir, "opencode.db"); find.IsFile(p) {
		return p
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "opencode-") && strings.HasSuffix(name, ".db") && adapter.WalkEntryIsFile(e, filepath.Join(dir, name)) {
			return filepath.Join(dir, name)
		}
	}
	return ""
}

// Collect reads the full source.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental resumes SQLite cursors. JSON files have no stable cursor.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	switch src.Meta["kind"] {
	case kindDB:
		return collectDB(ctx, src, cp)
	case kindJSON:
		return collectJSON(ctx, src)
	}
	return adapter.Observation{}, fmt.Errorf("opencode: unknown source kind for %s", src.Path)
}

func collectJSON(ctx context.Context, src adapter.Source) (obs adapter.Observation, err error) {
	match := func(name string) bool { return strings.EqualFold(filepath.Ext(name), ".json") }
	walk := find.Walk(ctx, src.Path, match, func(path string, _ fs.DirEntry) {
		raw, bad := os.ReadFile(path)
		if bad != nil {
			return
		}
		if ev, ok, bad := buildEvent(raw, "", "", path); ok {
			obs.Events = append(obs.Events, ev)
		} else if bad == errInvalidTimestamp {
			err = errors.Join(err, fmt.Errorf("opencode: %s: %w", path, bad))
		}
	})
	// A fork publishes its session before its messages. Check sessions last.
	created := map[string]int64{}
	damaged := map[string]bool{}
	sessions := filepath.WalkDir(filepath.Join(filepath.Dir(src.Path), "session"), func(path string, d fs.DirEntry, bad error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		id := ""
		if bad == nil {
			if !match(d.Name()) || !adapter.WalkEntryIsFile(d, path) {
				return nil
			}
			id = adapter.FileStem(path)
			var raw []byte
			raw, bad = os.ReadFile(path)
			if bad == nil {
				var s struct {
					ID   string
					Time struct{ Created int64 }
				}
				if json.Unmarshal(raw, &s) == nil && s.ID != "" && s.Time.Created > 0 {
					created[s.ID] = s.Time.Created
					return nil
				}
				bad = adapter.ErrSourceFormat
			}
		}
		if !errors.Is(bad, fs.ErrNotExist) {
			damaged[id] = true
			err = errors.Join(err, fmt.Errorf("opencode session %s: %w", path, bad))
		}
		return nil
	})
	if ctx.Err() != nil {
		return adapter.Observation{}, ctx.Err()
	}
	obs.Events = slices.DeleteFunc(obs.Events, func(e model.UsageEvent) bool {
		ts := created[e.SessionID]
		return e.EventTime.UnixMilli() < ts || ts == 0 && (damaged[e.SessionID] || damaged[""])
	})
	return obs, errors.Join(err, walk, sessions)
}

var errInvalidTimestamp = errors.New("missing or invalid creation timestamp")

type message struct{ body, clock, tokens, cache, details jscan.Object }

func buildEvent(raw []byte, id, session, path string) (model.UsageEvent, bool, error) {
	var m message
	if !m.body.Parse(raw) {
		return model.UsageEvent{}, false, adapter.ErrSourceFormat
	}
	m.body.Obj("time", &m.clock)
	return m.event(id, session, path, "", false)
}

func (m *message) event(id, session, path, project string, v2 bool) (ev model.UsageEvent, ok bool, err error) {
	b := &m.body
	var mdl, provider string
	if v2 {
		b.Obj("model", &m.details)
		mdl, provider = m.details.Str("id"), m.details.Str("providerID")
	} else {
		b.Obj("path", &m.details)
		project, mdl, provider = m.details.Str("cwd"), b.Str("modelID"), b.Str("providerID")
		id, session = cmp.Or(id, b.Str("id")), cmp.Or(session, b.Str("sessionID"))
	}
	b.Obj("tokens", &m.tokens)
	t := &m.tokens
	t.Obj("cache", &m.cache)
	input, output, total := max(0, t.Int("input")), max(0, t.Int("output")), max(0, t.Int("total"))
	read, write, reason := max(0, m.cache.Int("read")), max(0, m.cache.Int("write")), max(0, t.Int("reasoning"))
	created := m.clock.Int("created")
	if b.Bad == "time" || m.clock.Bad == "created" {
		return ev, false, errInvalidTimestamp
	}
	if b.Bad != "" || t.Bad != "" || m.cache.Bad != "" || m.details.Bad != "" {
		return ev, false, adapter.ErrSourceFormat
	}
	id, mdl = strings.TrimSpace(id), strings.TrimSpace(mdl)
	if id == "" || !v2 && mdl == "" || max(input, output, total, read, write, reason) == 0 {
		return ev, false, nil
	}
	if created <= 0 {
		return ev, false, errInvalidTimestamp
	}
	// Some writers include reasoning in output. Reconcile only an exact overlap.
	if reason > 0 && output >= reason && input <= total && write <= total-input && read <= total-input-write && output == total-input-write-read {
		output -= reason
	}
	output, extra := tokenutil.ApplyTotalFallback(input, output, write, read, reason, total)
	return model.UsageEvent{Tool: model.ToolOpenCode, Kind: model.KindUsage, Model: mdl, Provider: strings.TrimSpace(provider),
		SessionID: cmp.Or(strings.TrimSpace(session), "unknown"), Project: cmp.Or(strings.TrimSpace(project), "opencode"), EventTime: time.UnixMilli(created).UTC(),
		InputTokens: input, OutputTokens: output, CacheCreationTokens: write, CacheReadTokens: read, ReasoningTokens: reason,
		TotalTokens: max(total, input+output+write+read+extra), MessageID: id, SourcePath: path, DedupKey: "opencode|" + id}, true, nil
}

type dbState struct {
	Version int       `json:"version"`
	Pending []int64   `json:"pending,omitempty"`
	Legacy  bool      `json:"legacy,omitempty"`
	Files   *dbFiles  `json:"files,omitempty"`
	ID      string    `json:"id,omitempty"`
	V2      *v2Cursor `json:"v2,omitempty"`
}

type fileStamp struct {
	Present bool  `json:"present"`
	Size    int64 `json:"size"`
	MTime   int64 `json:"mtime"`
}

type dbFiles struct {
	DB  fileStamp `json:"db"`
	WAL fileStamp `json:"wal"`
}

type v2Cursor struct {
	RowID   int64   `json:"rowid"`
	ID      string  `json:"id,omitempty"`
	Pending []int64 `json:"pending,omitempty"`
}

func statDBFiles(path string) (files dbFiles, err error) {
	for i, dst := range []*fileStamp{&files.DB, &files.WAL} {
		p := path
		if i == 1 {
			p += "-wal"
		}
		fi, err := os.Stat(p)
		if i == 1 && errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return files, err
		}
		if !fi.Mode().IsRegular() {
			return files, fmt.Errorf("opencode: not a regular file: %s", p)
		}
		*dst = fileStamp{true, fi.Size(), fi.ModTime().UnixNano()}
	}
	return files, nil
}

func (c v2Cursor) valid() bool {
	var last int64
	for _, n := range c.Pending {
		if n <= last || n > c.RowID {
			return false
		}
		last = n
	}
	return c.RowID >= 0
}

const schema = `SELECT
 (SELECT count(*) FROM pragma_table_info('message') WHERE name IN ('time_created','time_updated')),
 (SELECT count(*)=2 FROM pragma_table_info('session') WHERE name IN ('id','directory')),
 (SELECT count(*)=2 FROM pragma_table_info('session') WHERE name IN ('id','time_created')),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE name='message'),
 (SELECT count(*)=2 FROM sqlite_schema WHERE type='table' AND name IN ('session_message','session_v2')),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE name='session_part')`

func collectDB(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	if ctx.Err() != nil {
		return obs, ctx.Err()
	}
	before, err := statDBFiles(src.Path)
	if err != nil {
		return obs, err
	}
	cp = cmp.Or(cp, &model.SourceCheckpoint{})
	var state dbState
	decoded := cp.State != "" && json.Unmarshal([]byte(cp.State), &state) == nil
	v1 := v2Cursor{cp.Watermark, state.ID, state.Pending}
	v2 := *cmp.Or(state.V2, &v2Cursor{})
	valid := decoded && state.Version == 1 && v1.valid() && v2.valid() && (!state.Legacy || len(state.Pending) == 0)
	anchored := (v1.ID != "" || v1.RowID == 0 || state.Legacy) && (v2.RowID == 0 || v2.ID != "")
	if valid && anchored && cp.Tool == model.ToolOpenCode && cp.SourcePath == src.Path && state.V2 != nil && state.Files != nil && *state.Files == before {
		return obs, nil
	}
	db, err := rodb.Open(src.Path)
	if err != nil {
		return obs, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return obs, err
	}
	defer tx.Rollback()
	var anchors int
	var changes, times, hasV1, hasV2, parts bool
	if err = tx.QueryRowContext(ctx, schema).Scan(&anchors, &changes, &times, &hasV1, &hasV2, &parts); err != nil {
		return obs, err
	}
	legacy := anchors == 0 && (!hasV2 || hasV1)
	switch {
	case anchors == 1:
		return obs, fmt.Errorf("%w: incomplete message schema in %s", adapter.ErrSourceFormat, src.Path)
	case legacy:
		v1.Pending = nil
	case cp.State == "" || valid && state.Legacy:
		v1, v2 = v2Cursor{}, v2Cursor{}
	case !valid:
		return obs, fmt.Errorf("%w: invalid checkpoint for %s", adapter.ErrSourceFormat, src.Path)
	}
	var diagnostics, failed error
	if hasV1 || !hasV2 {
		copied := "0"
		if !legacy && times {
			copied = "EXISTS (SELECT 1 FROM session s WHERE s.id=m.session_id AND " + forkCopy + ")"
		}
		q := "SELECT m.rowid,m.id,m.session_id,m.data," + copied + ",'','' FROM message m WHERE "
		diagnostics, failed = v1.read(ctx, tx, src, &obs, messageQuery{selectRows: q, legacy: legacy})
		if !legacy && changes {
			obs.CodeChanges, err = collectCodeChanges(ctx, tx, times)
			diagnostics = errors.Join(diagnostics, err)
		}
	} else {
		v1 = v2Cursor{}
	}
	if hasV2 {
		filter := " AND m.type IN ('assistant','compaction') AND NOT " + forkV2
		if hasV1 {
			filter += migrated
		}
		calls := inlineParts
		if parts {
			calls += " UNION ALL " + storedParts
		}
		_, err = v2.read(ctx, tx, src, &obs, messageQuery{selectRows: selectV2, filter: filter, parts: calls})
		failed = errors.Join(failed, err)
	} else {
		v2 = v2Cursor{}
	}
	if failed != nil {
		return obs, errors.Join(diagnostics, fmt.Errorf("opencode: %s: %w", src.Path, failed))
	}
	if err = errors.Join(tx.Commit(), db.Close()); err != nil {
		return obs, errors.Join(diagnostics, err)
	}
	state = dbState{Version: 1, Legacy: legacy, ID: v1.ID, Pending: v1.Pending, V2: &v2}
	if after, err := statDBFiles(src.Path); diagnostics == nil && err == nil && before == after {
		state.Files = &after
	}
	raw, _ := json.Marshal(state)
	if cp.Watermark != v1.RowID || cp.State != string(raw) {
		obs.Checkpoint = &model.SourceCheckpoint{Tool: model.ToolOpenCode, SourcePath: src.Path, Watermark: v1.RowID, State: string(raw)}
	}
	return obs, diagnostics
}

const forkCopy = `(typeof(m.time_created) = 'integer' AND typeof(s.time_created) = 'integer'
	AND m.time_created > 0 AND m.time_created < s.time_created)`

// The marker set is materialized once for both pending and appended rows.
const marked = `WITH marked AS MATERIALIZED (SELECT DISTINCT session_id FROM session_message
 WHERE rtrim(id,'0123456789') GLOB 'msg_?*_') `
const forkV2 = `CASE WHEN s.fork_session_id IS NULL THEN 0
 WHEN s.id IN marked THEN rtrim(m.id,'0123456789') GLOB 'msg_?*_' ELSE ` + forkCopy + ` END`
const migrated = ` AND NOT EXISTS (SELECT 1 FROM message o WHERE o.id=m.id AND
 (CASE WHEN json_valid(o.data) THEN json_extract(o.data,'$.time.completed') END>0 OR ` + forkCopy + `))`
const selectV2 = `SELECT m.rowid,m.id,m.session_id,m.data,0,m.type,coalesce(s.directory,'')
 FROM session_message m JOIN session_v2 s ON s.id=m.session_id WHERE `

type messageQuery struct {
	selectRows, filter, parts string
	legacy                    bool
}

func (c *v2Cursor) read(ctx context.Context, tx *sql.Tx, src adapter.Source, obs *adapter.Observation, q messageQuery) (diag, failed error) {
	v2, legacy := q.parts != "", q.legacy
	table := "message"
	if v2 {
		table = "session_message"
	}
	// Reverts can replace the row at the watermark with a different answer.
	if c.RowID > 0 && !legacy {
		var id sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE rowid=?", c.RowID).Scan(&id)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if c.ID == "" || id.String != c.ID {
			*c = v2Cursor{}
		}
	}
	args := []any{c.RowID}
	query := q.selectRows + "m.rowid > ?1" + q.filter
	if len(c.Pending) > 0 {
		ids, _ := json.Marshal(c.Pending)
		query = q.selectRows + "m.rowid IN (SELECT value FROM json_each(?2))" + q.filter + " UNION ALL " + query
		args = append(args, string(ids))
	}
	c.Pending = nil
	if v2 {
		query = marked + query
		err := tx.QueryRowContext(ctx, "SELECT rowid,id FROM session_message ORDER BY rowid DESC LIMIT 1").Scan(&c.RowID, &c.ID)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY 1", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	start := len(obs.Events)
	var completed []int64
	var m message
	var row int64
	var id, session sql.NullString
	var raw sql.RawBytes
	var role, dir string
	var copied bool
	for rows.Next() {
		if err := rows.Scan(&row, &id, &session, &raw, &copied, &role, &dir); err != nil {
			return diag, err
		}
		if row > c.RowID {
			c.RowID, c.ID = row, id.String
		}
		valid := m.body.Parse(raw)
		m.body.Obj("time", &m.clock)
		if !legacy {
			if !v2 {
				role = m.body.Get("role").Text()
			}
			if !valid || strings.TrimSpace(id.String) == "" || !v2 && role != "assistant" && role != "user" {
				failed = adapter.ErrSourceFormat
				continue
			}
			if role == "user" {
				continue
			}
			done := m.clock.Int("completed") > 0
			if role == "compaction" {
				status := m.body.Get("status").Text()
				done = status == "completed" || status == "failed"
			}
			if m.body.Bad != "" || m.clock.Bad != "" {
				failed = adapter.ErrSourceFormat
				continue
			}
			if copied {
				continue
			}
			if !done {
				c.Pending = append(c.Pending, row)
				continue
			}
		}
		if valid {
			ev, ok, bad := m.event(id.String, session.String, src.Path, dir, v2)
			if bad == errInvalidTimestamp && !v2 {
				diag = fmt.Errorf("opencode row %d in %s: %w", row, src.Path, bad)
			} else if bad != nil && !legacy {
				failed = fmt.Errorf("%w: row %d: %w", adapter.ErrSourceFormat, row, bad)
				continue
			}
			if ok {
				obs.Events = append(obs.Events, ev)
			}
		}
		completed = append(completed, row)
	}
	if err := rows.Err(); err != nil {
		return diag, err
	}
	if len(completed) > 0 {
		calls, err := collectActivity(ctx, tx, src, obs.Events[start:], completed, !legacy, q.parts)
		obs.Activity = append(obs.Activity, calls...)
		failed = errors.Join(failed, err)
	}
	return diag, failed
}

const inlineParts = `SELECT message_id,1,ordinal,part IS NULL,message_id||'|'||nullif(json_extract(part,'$.id'),''),
 json_extract(part,'$.time.created'),json_extract(part,'$.name')
 FROM (SELECT m.id message_id,c.key ordinal,CASE c.type WHEN 'object' THEN c.value END part
 FROM session_message m,json_each(m.data,'$.content') c WHERE m.rowid IN (SELECT value FROM json_each(?1)) AND c.type<>'null')
 WHERE part IS NULL OR json_extract(part,'$.type')='tool'`
const storedParts = `SELECT m.id,0,p.ordinal,json_valid(p.data) IS NOT 1,m.id||'|'||nullif(p.call_id,''),p.time_created,
 CASE WHEN json_valid(p.data) THEN json_extract(p.data,'$.name') END FROM session_message m JOIN session_part p ON p.message_id=m.id
 WHERE m.rowid IN (SELECT value FROM json_each(?1)) AND p.type='tool'`
const oldParts = `SELECT p.message_id,0,p.id,json_valid(p.data) IS NOT 1,p.id,p.time_created,
 CASE WHEN json_valid(p.data) THEN json_extract(p.data,'$.tool') END FROM part p JOIN message m ON m.id=p.message_id
 WHERE m.rowid IN (SELECT value FROM json_each(?1))
 AND CASE WHEN json_valid(p.data) THEN json_extract(p.data,'$.type')='tool' ELSE 1 END`

func collectActivity(ctx context.Context, tx *sql.Tx, src adapter.Source, events []model.UsageEvent, ids []int64, modern bool, parts ...string) (calls []model.ActivityEvent, err error) {
	raw, _ := json.Marshal(ids)
	v2 := len(parts) > 0 && parts[0] != ""
	query := oldParts
	if v2 {
		query = parts[0]
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY 1,2,3", string(raw))
	if err != nil {
		if strings.Contains(err.Error(), "no such table: part") {
			if !modern {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: missing part table", adapter.ErrSourceFormat)
		}
		return nil, err
	}
	defer rows.Close()
	var usage map[string]*model.UsageEvent
	var current string
	var msg, id, name sql.NullString
	var discard, ts any
	var bad bool
	start, seq := 0, 0
	finish := func() {
		for i := start; i < len(calls); i++ {
			calls[i].CallsInTurn = seq
		}
	}
	for rows.Next() {
		if rows.Scan(&msg, &discard, &discard, &bad, &id, &ts, &name) != nil || bad {
			err = adapter.ErrSourceFormat
			continue
		}
		var createdMS int64
		if ts != nil {
			var ok bool
			if createdMS, ok = ts.(int64); !ok && !v2 {
				err = adapter.ErrSourceFormat
				continue
			}
		}
		n := strings.TrimSpace(name.String)
		if id.String == "" || n == "" {
			continue
		}
		if usage == nil {
			usage = make(map[string]*model.UsageEvent, len(events))
			for i := range events {
				usage[events[i].MessageID] = &events[i]
			}
		}
		if current != msg.String {
			finish()
			current, start, seq = msg.String, len(calls), 0
		}
		call := model.ActivityEvent{Tool: model.ToolOpenCode, Kind: model.ActivityTool, Name: n, MessageID: current,
			TurnSeq: seq, SourcePath: src.Path, DedupKey: "opencode|part|" + id.String}
		seq++
		if u := usage[current]; u != nil {
			call.UsageDedupKey, call.SessionID, call.Project, call.Model, call.EventTime = u.DedupKey, u.SessionID, u.Project, u.Model, u.EventTime
		} else if createdMS > 0 {
			call.EventTime = time.UnixMilli(createdMS).UTC()
		} else {
			continue
		}
		calls = append(calls, call)
	}
	finish()
	return calls, errors.Join(err, rows.Err())
}

// Revisit mutable user summaries independently of the assistant watermark.
func collectCodeChanges(ctx context.Context, tx *sql.Tx, sessionTimes bool) (changes []model.CodeChange, err error) {
	copied := "0"
	if sessionTimes {
		copied = forkCopy
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id,m.session_id,s.directory,m.time_updated,
 coalesce(json_type(m.data,'$.summary.diffs') NOT IN ('array','null'),0),d.type IS NOT NULL AND NOT `+copied+`,
 CASE WHEN d.type='object' AND json_type(d.value,'$.additions')='integer' THEN json_extract(d.value,'$.additions') END,
 CASE WHEN d.type='object' AND json_type(d.value,'$.deletions')='integer' THEN json_extract(d.value,'$.deletions') END
 FROM message m JOIN session s ON s.id=m.session_id
 LEFT JOIN json_each(CASE WHEN json_type(m.data,'$.summary.diffs')='array' THEN m.data END,'$.summary.diffs') d
 WHERE CASE WHEN json_valid(m.data) THEN json_extract(m.data,'$.role') END='user' ORDER BY m.rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var current *model.CodeChange
	var invalid int
	var bad bool
	for rows.Next() {
		var c model.CodeChange
		var updated int64
		var malformed, present bool
		var added, removed any
		if err := rows.Scan(&c.ChangeID, &c.SessionID, &c.Project, &updated, &malformed, &present, &added, &removed); err != nil {
			return nil, err
		}
		if current == nil || current.ChangeID != c.ChangeID {
			c.Tool, c.UpdatedAt = model.ToolOpenCode, time.UnixMilli(updated).UTC()
			changes = append(changes, c)
			current, bad = &changes[len(changes)-1], false
		}
		if bad || !present && !malformed {
			continue
		}
		a, okA := added.(int64)
		r, okR := removed.(int64)
		if malformed || !okA || !okR || a < 0 || r < 0 || a > math.MaxInt64-current.LinesAdded || r > math.MaxInt64-current.LinesRemoved {
			current.Known, current.LinesAdded, current.LinesRemoved = false, 0, 0
			bad = true
			invalid++
			continue
		}
		current.Known = true
		current.LinesAdded += a
		current.LinesRemoved += r
	}
	if invalid > 0 {
		err = fmt.Errorf("opencode: invalid line-count snapshots in %d user messages", invalid)
	}
	return changes, errors.Join(err, rows.Err())
}
