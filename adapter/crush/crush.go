// Package crush reads growth in root session charges.
package crush

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/find"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// GlobalDataEnv selects the global data directory.
	GlobalDataEnv = "CRUSH_GLOBAL_DATA"
	// XDGDataHomeEnv selects the XDG data directory.
	XDGDataHomeEnv = "XDG_DATA_HOME"
	// PriceSourceReported identifies a charge recorded by Crush.
	PriceSourceReported = "crush-session-cost"

	appName, projectsFile, dbName, driverName = "crush", "projects.json", "crush.db", "sqlite"
)

// Adapter reads Crush usage.
type Adapter struct{}

// New returns a Crush adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the tool identifier.
func (Adapter) ID() string { return model.ToolCrush }

// DisplayName returns the tool name.
func (Adapter) DisplayName() string { return "Crush" }

// Capabilities describes the available usage data.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: a.ID(), Cost: model.CostVendor, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(a.ID()), Tier: model.TierLive}
}

type project struct {
	Path    string `json:"path"`
	DataDir string `json:"data_dir"`
}

type projectIndex struct {
	Projects []project `json:"projects"`
}

// Discover reads the project index and checks each database once.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) (sources []adapter.Source, err error) {
	def := ""
	if xdg := strings.TrimSpace(os.Getenv(XDGDataHomeEnv)); filepath.IsAbs(xdg) {
		def = filepath.Join(xdg, appName)
	} else if cfg.Home != "" {
		def = filepath.Join(cfg.Home, ".local", "share", appName)
	}
	dir := cmp.Or(strings.TrimSpace(os.Getenv(GlobalDataEnv)), cfg.Root(a.ID(), def))
	if dir == "" {
		return nil, nil
	}
	index := filepath.Join(dir, projectsFile)
	raw, err := os.ReadFile(index)
	if os.IsNotExist(err) {
		return nil, nil
	}
	var idx projectIndex
	if err == nil {
		err = json.Unmarshal(raw, &idx)
	}
	if err != nil {
		return nil, fmt.Errorf("crush: project index %s: %w", index, err)
	}
	seen := map[string]bool{}
	for _, p := range idx.Projects {
		if ctx.Err() != nil {
			return sources, ctx.Err()
		}
		root, data := strings.TrimSpace(p.Path), strings.TrimSpace(p.DataDir)
		if data == "" || !filepath.IsAbs(data) && root == "" {
			continue
		}
		if !filepath.IsAbs(data) {
			data = filepath.Join(root, data)
		}
		db := filepath.Join(data, dbName)
		if seen[db] {
			continue
		}
		seen[db] = true
		if find.IsFile(db) {
			sources = append(sources, adapter.Source{Tool: a.ID(), Class: model.EventLevel, Path: db,
				Label: "Crush sessions: " + db, Meta: map[string]string{"project": root, "dataDir": data}})
		}
	}
	return sources, nil
}

// Reuse a validated immutable state string. Keep at most one per adapter.
type verified struct {
	stamp rodb.Stamp
	state string
}

var last atomic.Value // verified

type ckptState struct {
	rodb.Stamp
	Cost map[string]int64 `json:"cost"`
}

type rawPayload struct {
	CostUSD                  float64 `json:"cost_usd"`
	CostMicroUSD             int64   `json:"cost_micro_usd"`
	CostDeltaMicroUSD        int64   `json:"cost_delta_micro_usd"`
	Model                    string  `json:"model,omitempty"`
	Provider                 string  `json:"provider,omitempty"`
	ModelsSeen               int     `json:"models_seen"`
	PromptTokensAssigned     int64   `json:"session_prompt_tokens_assigned"`
	CompletionTokensAssigned int64   `json:"session_completion_tokens_assigned"`
}

const sessionsQuery = `SELECT id,coalesce(parent_session_id,''),coalesce(prompt_tokens,0),coalesce(completion_tokens,0),
 coalesce(cost,0),coalesce(created_at,0),coalesce(updated_at,0) FROM sessions ORDER BY created_at,id`
const modelsQuery = `SELECT DISTINCT session_id,coalesce(provider,''),model FROM messages WHERE model IS NOT NULL`

func openReadOnly(path string) (*sql.DB, error) { return rodb.Open(path) }

// Collect reads the full source.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental charges only growth above the previous high water mark.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	stamp := rodb.Stat(src.Path)
	if cp != nil && last.Load() == (verified{stamp, cp.State}) {
		return obs, nil
	}
	gate := ckptState{Stamp: stamp}
	var prev ckptState
	if cp != nil && cp.State != "" {
		raw := []byte(cp.State)
		if head, ok := strings.CutPrefix(cp.State, `{"v1":`); ok {
			sum, body, _ := strings.Cut(head, ",")
			if strconv.FormatUint(uint64(crc32.ChecksumIEEE(raw[len(raw)-len(body):])), 10) != sum {
				return obs, fmt.Errorf("crush: corrupt checkpoint for %s", src.Path)
			}
			header, _ := json.Marshal(gate)
			if stamp.DBSize > 0 && strings.HasPrefix(body, strings.TrimSuffix(string(header[1:]), "null}")) {
				last.Store(verified{stamp, cp.State})
				return obs, nil
			}
		}
		if json.Unmarshal(raw, &prev) != nil || prev.DBSize <= 0 {
			return obs, fmt.Errorf("crush: invalid checkpoint for %s", src.Path)
		}
		if prev.Stamp == gate.Stamp {
			return obs, nil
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
	rows, err := tx.QueryContext(ctx, sessionsQuery)
	if err != nil {
		return obs, err
	}
	defer rows.Close()
	type charge struct {
		id   string
		when time.Time
		raw  rawPayload
	}
	var charges []charge
	parents := map[string]string{}
	growing := map[string]int{}
	gate.Cost = make(map[string]int64, len(prev.Cost))
	skipped := 0
	var id, parent string
	var created, updated int64
	var r rawPayload
	for rows.Next() {
		if rows.Scan(&id, &parent, &r.PromptTokensAssigned, &r.CompletionTokensAssigned, &r.CostUSD, &created, &updated) != nil || strings.TrimSpace(id) == "" {
			skipped++
			continue
		}
		id, parent = strings.TrimSpace(id), strings.TrimSpace(parent)
		parents[id] = parent
		if parent != "" {
			continue
		}
		old := prev.Cost[id]
		cur, ok := microUSD(r.CostUSD)
		if high := max(old, cur); high > 0 {
			gate.Cost[id] = high
		}
		switch {
		case !ok:
			skipped++
		case cur > old:
			end, _ := unixStamp(updated)
			start, _ := unixStamp(created)
			r.CostMicroUSD, r.CostDeltaMicroUSD = cur, cur-old
			r.PromptTokensAssigned, r.CompletionTokensAssigned = max(0, r.PromptTokensAssigned), max(0, r.CompletionTokensAssigned)
			growing[id] = len(charges)
			charges = append(charges, charge{id, cmp.Or(end, start, time.Now().UTC()), r})
		}
	}
	if err = rows.Err(); err != nil {
		return obs, err
	}
	if skipped > 0 {
		for id, v := range prev.Cost {
			if _, ok := parents[id]; !ok && v > 0 {
				gate.Cost[id] = v
			}
		}
	}
	query := modelsQuery + " LIMIT 0"
	var args []any
	if len(charges) > 0 {
		var ids []string
		for id := range parents {
			if _, ok := growing[rootOf(parents, id)]; ok {
				ids = append(ids, id)
			}
		}
		data, _ := json.Marshal(ids)
		query = modelsQuery + " AND session_id IN (SELECT value FROM json_each(?))"
		args = []any{string(data)}
	}
	rows, err = tx.QueryContext(ctx, query, args...)
	if err != nil {
		return obs, err
	}
	defer rows.Close()
	type pair struct{ root, model, provider string }
	seen := map[pair]bool{}
	var provider, mdl string
	for rows.Next() {
		if rows.Scan(&id, &provider, &mdl) != nil || strings.TrimSpace(mdl) == "" {
			continue
		}
		key := pair{rootOf(parents, strings.TrimSpace(id)), strings.TrimSpace(mdl), strings.TrimSpace(provider)}
		if index, ok := growing[key.root]; ok && !seen[key] {
			seen[key] = true
			attr := &charges[index].raw
			attr.ModelsSeen++
			attr.Model, attr.Provider = key.model, key.provider
		}
	}
	if err = rows.Err(); err != nil {
		return obs, err
	}
	if err = tx.Commit(); err != nil {
		return obs, err
	}
	for _, c := range charges {
		if c.raw.ModelsSeen > 1 {
			c.raw.Model, c.raw.Provider = "", ""
		}
		raw, _ := json.Marshal(c.raw)
		// Keep the model in the audit only, so repricing cannot erase this charge.
		ev := model.UsageEvent{Tool: a.ID(), Kind: model.KindUsage, Provider: c.raw.Provider, SessionID: c.id, Project: src.Meta["project"],
			EventTime: c.when, SourcePath: src.Path, Raw: string(raw), DedupKey: "crush|cost|" + c.id + "|" + strconv.FormatInt(c.raw.CostMicroUSD, 10)}
		ev.SetCost(c.raw.CostDeltaMicroUSD, PriceSourceReported)
		obs.Events = append(obs.Events, ev)
	}
	state, _ := json.Marshal(gate)
	encoded := fmt.Sprintf(`{"v1":%d,%s`, crc32.ChecksumIEEE(state[1:]), state[1:])
	obs.Checkpoint = &model.SourceCheckpoint{Tool: a.ID(), SourcePath: src.Path, State: encoded}
	last.Store(verified{stamp, encoded})
	if skipped > 0 {
		err = fmt.Errorf("crush: skipped %d malformed session row(s) in %s", skipped, src.Path)
	}
	return obs, err
}

func rootOf(parents map[string]string, id string) string {
	for i := 0; i < 32 && parents[id] != ""; i++ {
		id = parents[id]
	}
	return id
}

func microUSD(cost float64) (int64, bool) {
	micro := math.Round(cost * 1e6)
	if !(cost >= 0 && micro <= math.MaxInt64/2) {
		return 0, false
	}
	return int64(micro), true
}

func unixStamp(v int64) (time.Time, bool) {
	if v <= 0 {
		return time.Time{}, false
	}
	if v >= 100_000_000_000 {
		return time.UnixMilli(v).UTC(), true
	}
	return time.Unix(v, 0).UTC(), true
}
