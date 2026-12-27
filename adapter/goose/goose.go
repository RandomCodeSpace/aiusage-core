// Package goose reads Goose ledger entries and assistant tool requests.
package goose

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// PathRootEnv selects the Goose installation root.
	PathRootEnv = "GOOSE_PATH_ROOT"
	// DataHomeEnv selects the XDG data directory.
	DataHomeEnv = "XDG_DATA_HOME"

	sessionsDirName, dbName, dataSubdir, driverName = "sessions", "sessions.db", "data", "sqlite"
)

const usageQuery = `SELECT l.id,l.session_id,l.created_timestamp,l.model,l.input_tokens,l.output_tokens,
 l.total_tokens,l.cache_read_tokens,l.cache_write_tokens,l.cost,l.cost_source,l.is_compaction,s.working_dir,s.provider_name
 FROM usage_ledger l LEFT JOIN sessions s ON s.id=l.session_id WHERE l.id>? ORDER BY l.id`

// Adapter reads Goose usage.
type Adapter struct{}

// New returns a Goose adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the tool identifier.
func (Adapter) ID() string { return model.ToolGoose }

// DisplayName returns the tool name.
func (Adapter) DisplayName() string { return "Goose" }

// Capabilities describes the available usage data.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: a.ID(), Cost: model.CostVendor, Activity: model.ActivityUnattributed,
		Reasoning: model.ReasoningReportFor(a.ID()), Tier: model.TierLive}
}

// Discover locates the sessions database.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	var dir string
	if xdg := strings.TrimSpace(os.Getenv(DataHomeEnv)); filepath.IsAbs(xdg) {
		dir = filepath.Join(xdg, "goose")
	} else if cfg.Home != "" {
		dir = filepath.Join(cfg.Home, ".local", "share", "goose")
	}
	dir = cfg.Root(a.ID(), dir)
	if root := strings.TrimSpace(os.Getenv(PathRootEnv)); filepath.IsAbs(root) {
		dir = filepath.Join(root, dataSubdir)
	}
	path := filepath.Join(dir, sessionsDirName, dbName)
	if ctx.Err() != nil || dir == "" || !find.IsFile(path) {
		return nil, ctx.Err()
	}
	return []adapter.Source{{Tool: a.ID(), Class: model.EventLevel, Path: path, Label: "Goose sessions: " + path, Meta: map[string]string{"dataDir": dir}}}, nil
}

type ckptState struct {
	rodb.Stamp
	Messages int64 `json:"messages,omitempty"`
}

func openReadOnly(path string) (*sql.DB, error) { return rodb.Open(path) }

// Collect reads the full source.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental reads both watermarks against the same snapshot.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	gate := ckptState{Stamp: rodb.Stat(src.Path)}
	var mark int64
	if cp != nil {
		mark = cp.Watermark
		var prev ckptState
		if json.Unmarshal([]byte(cp.State), &prev) == nil {
			if gate.Stamp == prev.Stamp && gate.DBSize > 0 {
				return obs, nil
			}
			gate.Messages = prev.Messages
		}
	}
	db, err := openReadOnly(src.Path)
	if err != nil {
		return obs, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return obs, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, usageQuery, mark)
	if err != nil {
		return obs, fmt.Errorf("goose: query %s: %w", src.Path, err)
	}
	defer rows.Close()
	clean, skipped, next := true, 0, mark
	var r ledgerRow
	for rows.Next() {
		if rows.Scan(&r.id, &r.sessionID, &r.createdTS, &r.model, &r.input, &r.output, &r.total, &r.cacheRead, &r.cacheWrite,
			&r.cost, &r.costSource, &r.isCompaction, &r.workingDir, &r.provider) != nil {
			clean = false
			continue
		}
		if ev, ok, usable := buildEvent(r, src.Path); ok {
			obs.Events = append(obs.Events, ev)
		} else if !usable {
			skipped++
		}
		next = r.id
	}
	if err = rows.Err(); err != nil {
		return obs, err
	}
	obs.Activity, gate.Messages, err = collectActivity(ctx, tx, src.Path, gate.Messages, mark)
	if err != nil {
		return obs, fmt.Errorf("goose: activity %s: %w", src.Path, err)
	}
	if clean {
		if err = tx.Commit(); err != nil {
			return obs, err
		}
		// Opening a WAL database can create an empty sidecar.
		if gate.WALSize < 0 {
			if size, mtime := rodb.File(src.Path + "-wal"); size == 0 {
				gate.WALSize, gate.WALMTime = size, mtime
			}
		}
		state, _ := json.Marshal(gate)
		obs.Checkpoint = &model.SourceCheckpoint{Tool: a.ID(), SourcePath: src.Path, Watermark: next, State: string(state)}
	}
	if skipped > 0 {
		return obs, fmt.Errorf("goose: skipped %d unusable ledger row(s) in %s", skipped, src.Path)
	}
	return obs, nil
}

type ledgerRow struct {
	id, createdTS                                             int64
	sessionID                                                 string
	model, costSource, workingDir, provider                   sql.NullString
	input, output, total, cacheRead, cacheWrite, isCompaction sql.NullInt64
	cost                                                      sql.NullFloat64
}

func seconds(ts int64) int64 {
	if ts > 10_000_000_000 {
		return ts / 1000
	}
	return ts
}

func buildEvent(r ledgerRow, path string) (ev model.UsageEvent, ok, usable bool) {
	input, output, total := max(0, r.input.Int64), max(0, r.output.Int64), max(0, r.total.Int64)
	if input == 0 && output == 0 && total == 0 {
		return ev, false, true
	}
	total = cmp.Or(total, input+output)
	ts := seconds(r.createdTS)
	if ts <= 0 {
		return ev, false, false
	}
	read, write := max(0, r.cacheRead.Int64), max(0, r.cacheWrite.Int64)
	raw, _ := json.Marshal(rawUsage{r.id, r.sessionID, r.createdTS, nullable(r.model.String, r.model.Valid),
		nullable(r.input.Int64, r.input.Valid), nullable(r.output.Int64, r.output.Valid), nullable(r.total.Int64, r.total.Valid),
		nullable(r.cacheRead.Int64, r.cacheRead.Valid), nullable(r.cacheWrite.Int64, r.cacheWrite.Valid),
		nullable(r.cost.Float64, r.cost.Valid), nullable(r.costSource.String, r.costSource.Valid), r.isCompaction.Int64 != 0, nullable(r.provider.String, r.provider.Valid)})
	ev = model.UsageEvent{Tool: model.ToolGoose, Kind: model.KindUsage, Model: strings.TrimSpace(r.model.String),
		Provider: strings.TrimSpace(r.provider.String), SessionID: r.sessionID, Project: strings.TrimSpace(r.workingDir.String),
		EventTime: time.Unix(ts, 0).UTC(), InputTokens: max(0, max(0, input-read)-write), OutputTokens: output,
		CacheCreationTokens: write, CacheReadTokens: read, TotalTokens: total, SourcePath: path, Raw: string(raw),
		DedupKey: model.ToolGoose + "|" + r.sessionID + "|" + strconv.FormatInt(r.id, 10) + "|" + strconv.FormatInt(ts, 10)}
	if micro := math.Round(r.cost.Float64 * 1e6); r.cost.Valid && r.cost.Float64 >= 1e-6 && micro < float64(math.MaxInt64) {
		source := model.ToolGoose
		if s := strings.TrimSpace(r.costSource.String); s != "" {
			source += "-" + s
		}
		ev.SetCost(int64(micro), source)
	}
	return ev, true, true
}

func nullable[T any](v T, valid bool) *T {
	if valid {
		return &v
	}
	return nil
}

type rawUsage struct {
	ID           int64    `json:"id"`
	SessionID    string   `json:"session_id"`
	CreatedTS    int64    `json:"created_timestamp"`
	Model        *string  `json:"model"`
	InputTokens  *int64   `json:"input_tokens"`
	OutputTokens *int64   `json:"output_tokens"`
	TotalTokens  *int64   `json:"total_tokens"`
	CacheRead    *int64   `json:"cache_read_tokens"`
	CacheWrite   *int64   `json:"cache_write_tokens"`
	Cost         *float64 `json:"cost"`
	CostSource   *string  `json:"cost_source"`
	IsCompaction bool     `json:"is_compaction"`
	Provider     *string  `json:"provider"`
}

// Older rows supply only signatures for possible forks. Rewritten sessions
// have no old rows but can still have ledger entries before the usage mark.
const messageSecond = `CASE WHEN m.created_timestamp>10000000000 THEN m.created_timestamp/1000 ELSE m.created_timestamp END`
const early = messageSecond + ` <= CAST(strftime('%s',s.created_at) AS INTEGER)`
const messageColumns = `SELECT m.id,coalesce(m.message_id,''),m.session_id,m.created_timestamp,m.content_json,
 coalesce(s.working_dir,''),coalesce(julianday(s.created_at),0),coalesce(s.rowid,0),`
const activityQuery = messageColumns + `coalesce(m.message_id!='' AND ` + early + `,0),
 CASE WHEN ?2>0 AND NOT EXISTS (SELECT 1 FROM messages p WHERE p.session_id=m.session_id AND p.id<=?1)
 THEN ` + messageSecond + `<=coalesce((SELECT l.created_timestamp FROM usage_ledger l
 WHERE l.session_id=m.session_id AND l.id<=?2 ORDER BY l.id DESC LIMIT 1),0) ELSE 0 END
 FROM messages m LEFT JOIN sessions s ON s.id=m.session_id WHERE m.id>?1 AND m.role = 'assistant'
 UNION ALL ` + messageColumns + `0,1 FROM messages m JOIN sessions s ON s.id=m.session_id
 WHERE ?1>0 AND m.id<=?1 AND m.role = 'assistant' AND m.message_id IN (
 SELECT m.message_id FROM messages m JOIN sessions s ON s.id=m.session_id
 WHERE m.id>?1 AND m.role = 'assistant' AND m.message_id!='' AND ` + early + `)
 ORDER BY 1`

type contentBlock struct {
	Type, ID string
	ToolCall *toolCall  `json:"toolCall"`
	Meta     *blockMeta `json:"_meta"`
}

func (b contentBlock) isRequest() bool {
	return b.Type == "toolRequest" || b.Type == "frontendToolRequest"
}

type toolCall struct {
	Status string `json:"status"`
	Value  *struct {
		Name string `json:"name"`
	} `json:"value"`
}

type blockMeta struct {
	Extension string `json:"goose_extension"`
}

type signature struct {
	message   string
	timestamp int64
	requests  string
}
type origin struct {
	session string
	created float64
	row     int64
}
type candidate struct {
	signature
	id               int64
	session, project string
	names            []string
	early            bool
}

func collectActivity(ctx context.Context, tx *sql.Tx, path string, mark, usage int64) ([]model.ActivityEvent, int64, error) {
	rows, err := tx.QueryContext(ctx, activityQuery, mark, usage)
	if err != nil {
		if strings.Contains(err.Error(), "no such table: messages") {
			return nil, mark, nil
		}
		return nil, mark, err
	}
	defer rows.Close()
	oldest := map[signature]origin{}
	var candidates []candidate
	var key []byte
	var raw sql.RawBytes
	var m candidate
	var owner origin
	var known bool
	next := mark
	for rows.Next() {
		m = candidate{}
		if err := rows.Scan(&m.id, &m.message, &owner.session, &m.timestamp, &raw, &m.project, &owner.created, &owner.row, &m.early, &known); err != nil {
			return nil, mark, err
		}
		next = max(next, m.id)
		var blocks []contentBlock
		if m.timestamp <= 0 || json.Unmarshal(raw, &blocks) != nil {
			continue
		}
		key = key[:0]
		for _, b := range blocks {
			if !b.isRequest() {
				continue
			}
			if m.message != "" && owner.created != 0 {
				name := ""
				if b.ToolCall != nil && b.ToolCall.Value != nil {
					name = b.ToolCall.Value.Name
				}
				key = strconv.AppendQuote(strconv.AppendQuote(key, b.ID), name)
			}
			if name, ok := callName(b); !known && ok {
				m.names = append(m.names, name)
			}
		}
		if len(key) > 0 {
			m.requests = string(key)
			old, ok := oldest[m.signature]
			if !ok || owner.created < old.created || owner.created == old.created && owner.row < old.row {
				oldest[m.signature] = owner
			}
		}
		if len(m.names) > 0 {
			m.session = owner.session
			candidates = append(candidates, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, mark, err
	}
	var calls []model.ActivityEvent
	for _, m := range candidates {
		if o, ok := oldest[m.signature]; m.early && ok && o.session != m.session {
			continue
		}
		for i, name := range m.names {
			calls = append(calls, model.ActivityEvent{Tool: model.ToolGoose, Kind: model.ActivityTool, Name: name, SessionID: m.session,
				Project: strings.TrimSpace(m.project), EventTime: time.Unix(seconds(m.timestamp), 0).UTC(), MessageID: m.message,
				TurnSeq: i, CallsInTurn: len(m.names), SourcePath: path, DedupKey: "goose|call|" + m.session + "|" + strconv.FormatInt(m.id, 10) + "|" + strconv.Itoa(i)})
		}
	}
	return calls, next, nil
}

func callName(b contentBlock) (string, bool) {
	if !b.isRequest() || b.ToolCall == nil || b.ToolCall.Value == nil {
		return "", false
	}
	name := strings.TrimSpace(b.ToolCall.Value.Name)
	if name == "" {
		return "", false
	}
	ext := ""
	if b.Meta != nil {
		ext = strings.TrimSpace(b.Meta.Extension)
	}
	if ext != "" && !strings.HasPrefix(name, ext+"__") {
		name = ext + "__" + name
	}
	return name, true
}
