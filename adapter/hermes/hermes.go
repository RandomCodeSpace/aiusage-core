// Package hermes merges cumulative session and auxiliary usage across profiles.
package hermes

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/fnv"
	"maps"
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
	// HomeEnv selects one or more comma-separated Hermes homes.
	HomeEnv = "HERMES_HOME"

	dbName, driverName, metaProject = "state.db", "sqlite", "hermes"
)

// Adapter reads Hermes usage.
type Adapter struct{}

// New returns a Hermes adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the tool identifier.
func (Adapter) ID() string { return model.ToolHermes }

// DisplayName returns the tool name.
func (Adapter) DisplayName() string { return "Hermes" }

// Capabilities describes the available usage data.
func (a Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{Tool: a.ID(), Cost: model.CostComputed, Activity: model.ActivityNone,
		Reasoning: model.ReasoningReportFor(a.ID()), Tier: model.TierLive}
}

// Discover folds configured profiles into their enclosing homes.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	homes := find.Roots(os.Getenv(HomeEnv))
	if len(homes) == 0 {
		def := ""
		if cfg.Home != "" {
			def = filepath.Join(cfg.Home, ".hermes")
		}
		homes = []string{cfg.Root(a.ID(), def)}
	}
	configured := map[string]bool{}
	for _, home := range homes {
		configured[filepath.Clean(home)] = true
	}
	sources := find.Sources{Tool: a.ID(), Class: model.Aggregate}
	for _, home := range homes {
		parent := filepath.Dir(filepath.Clean(home))
		if home == "" || filepath.Base(parent) == "profiles" && configured[filepath.Dir(parent)] {
			continue
		}
		path := filepath.Join(home, dbName)
		if find.IsFile(path) || len(profiles(home)) > 0 {
			sources.Add(path, "Hermes sessions: "+path, map[string]string{"home": home})
		}
	}
	return sources.List, ctx.Err()
}

func profiles(home string) (paths []string) {
	dir := filepath.Join(home, "profiles")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if path := filepath.Join(dir, e.Name(), dbName); !strings.HasPrefix(e.Name(), ".") && find.IsFile(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// Reuse a validated immutable state string. Keep at most one per adapter.
type verified struct {
	state string
	files map[string][4]int64
}

var last atomic.Pointer[verified]

func dbStamp(path string) [4]int64 {
	st := rodb.Stat(path)
	return [4]int64{st.DBSize, st.DBMTime, st.WALSize, st.WALMTime}
}

type ckptState struct {
	Files    map[string][4]int64 `json:"files"`
	Sessions map[string]string   `json:"sessions,omitempty"`
	Cells    map[string]cellMark `json:"cells,omitempty"`
}

type cellMark struct {
	DB     string   `json:"db"`
	Tokens [5]int64 `json:"n"`
	Shared bool     `json:"shared,omitempty"`
}
type cell struct {
	key, session, model, provider, first, last, db, rel string
	n                                                   [5]int64
	shared                                              bool
}

func (c *cell) size() int64 { return max(0, c.n[0]) + max(0, c.n[1]) + max(0, c.n[2]) + max(0, c.n[3]) }

func fileStamp(path string) (int64, int64)      { return rodb.File(path) }
func openReadOnly(path string) (*sql.DB, error) { return rodb.Open(path) }

// Collect reads the full source.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental compares the manifest before reading per-session marks.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	home := filepath.Dir(src.Path)
	dbs := profiles(home)
	stamp := dbStamp(src.Path)
	root := filepath.Base(src.Path)
	cached := last.Load()
	known := cp != nil && cached != nil && cached.state == cp.State
	if known && len(dbs) == 0 && len(cached.files) == 1 && cached.files[root] == stamp {
		return obs, nil
	}
	gate := ckptState{Files: make(map[string][4]int64, len(dbs)+1)}
	for _, path := range dbs {
		rel, _ := filepath.Rel(home, path)
		gate.Files[rel] = dbStamp(path)
	}
	if len(dbs) == 0 || stamp[0] >= 0 && find.IsFile(src.Path) {
		dbs = append([]string{src.Path}, dbs...)
		gate.Files[root] = stamp
	}
	if known && maps.Equal(cached.files, gate.Files) {
		return obs, nil
	}
	var prev ckptState
	if cp != nil && cp.State != "" {
		raw := []byte(cp.State)
		corrupt := false
		if head, ok := strings.CutPrefix(cp.State, `{"v1":`); ok {
			sum, body, ok := strings.Cut(head, ",")
			if !ok || strconv.FormatUint(uint64(crc32.ChecksumIEEE(raw[len(raw)-len(body):])), 10) != sum {
				corrupt = true
			} else {
				header, _ := json.Marshal(gate)
				if strings.HasPrefix(body, strings.TrimSuffix(string(header[1:]), "}")) {
					last.Store(&verified{cp.State, gate.Files})
					return obs, nil
				}
			}
		}
		if !corrupt {
			if json.Unmarshal(raw, &prev) != nil {
				prev = ckptState{}
			} else if maps.Equal(prev.Files, gate.Files) {
				return obs, nil
			}
		}
	}

	byKey := map[string]*cell{}
	var order []*cell
	merge := func(c cell) {
		m := byKey[c.key]
		if m == nil {
			byKey[c.key] = &c
			order = append(order, &c)
			return
		}
		if c.size() > m.size() {
			*m, c = c, *m
		}
		for i := range m.n {
			m.n[i] = max(m.n[i], c.n[i])
		}
		m.shared = true
	}
	for _, path := range dbs {
		if bad := readDatabase(ctx, home, path, merge); bad != nil {
			err = errors.Join(err, fmt.Errorf("hermes: %s: %w", path, bad))
		}
	}
	gate.Cells = prev.Cells
	if gate.Cells == nil {
		gate.Cells = make(map[string]cellMark, len(order))
	}
	gate.Sessions = make(map[string]string, len(order))
	now := time.Now().UTC()
	for _, c := range order {
		if old, ok := gate.Cells[c.key]; ok && (c.shared || old.Shared || old.DB != c.rel) {
			c.shared = true
			for i := range c.n {
				c.n[i] = max(c.n[i], old.Tokens[i])
			}
		}
		gate.Cells[c.key] = cellMark{c.rel, c.n, c.shared}
		hash := c.hash()
		gate.Sessions[c.key] = hash
		if prev.Sessions[c.key] == hash {
			continue
		}
		raw, _ := json.Marshal(struct {
			Provider string `json:"billing_provider"`
			Started  string `json:"started_at"`
		}{c.provider, c.first})
		obs.Snapshots = append(obs.Snapshots, model.AggregateSnapshot{Tool: a.ID(), Key: c.key, Model: c.model, Provider: strings.TrimSpace(c.provider),
			SessionID: c.session, Project: metaProject, ObservedTime: cmp.Or(parseTime(c.last), parseTime(c.first), now),
			InputTokens: max(0, c.n[0]), OutputTokens: max(0, c.n[1]), CacheReadTokens: max(0, c.n[2]), CacheCreationTokens: max(0, c.n[3]),
			ReasoningTokens: max(0, c.n[4]), TotalTokens: c.size(), SourcePath: c.db, Raw: string(raw)})
	}
	if err != nil {
		if len(dbs) == 1 {
			return obs, err
		}
		gate.Files = nil // Retain healthy copy marks but retry every database.
	}
	state, _ := json.Marshal(gate)
	encoded := fmt.Sprintf(`{"v1":%d,%s`, crc32.ChecksumIEEE(state[1:]), state[1:])
	obs.Checkpoint = &model.SourceCheckpoint{Tool: a.ID(), SourcePath: src.Path, State: encoded}
	if err == nil {
		last.Store(&verified{encoded, gate.Files})
	}
	return obs, err
}

const sessionsQuery = `SELECT id,model,coalesce(billing_provider,''),coalesce(started_at,''),coalesce(ended_at,''),'',0,
 coalesce(input_tokens,0),coalesce(output_tokens,0),coalesce(cache_read_tokens,0),coalesce(cache_write_tokens,0),coalesce(reasoning_tokens,0)
 FROM sessions WHERE trim(model)!=''`

const auxQuery = `SELECT coalesce(session_id,''),coalesce(model,''),coalesce(billing_provider,''),'',coalesce(max(last_seen),''),task,
 max(typeof(input_tokens) NOT IN ('integer','null') OR typeof(output_tokens) NOT IN ('integer','null')
 OR typeof(cache_read_tokens) NOT IN ('integer','null') OR typeof(cache_write_tokens) NOT IN ('integer','null')
 OR typeof(reasoning_tokens) NOT IN ('integer','null')),coalesce(sum(input_tokens),0),coalesce(sum(output_tokens),0),
 coalesce(sum(cache_read_tokens),0),coalesce(sum(cache_write_tokens),0),coalesce(sum(reasoning_tokens),0)
 FROM session_model_usage WHERE task NOT IN ('','voice_chat') GROUP BY session_id,task,model,billing_provider`

func readDatabase(ctx context.Context, home, path string, merge func(cell)) error {
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	rel, _ := filepath.Rel(home, path)
	skipped := 0
	for _, q := range []string{sessionsQuery, auxQuery} {
		if q == auxQuery {
			var hasTask bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('session_model_usage') WHERE name='task')`).Scan(&hasTask); err != nil {
				return err
			}
			if !hasTask {
				break
			}
		}
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			if strings.Contains(err.Error(), "no such ") {
				return fmt.Errorf("%w: %w", adapter.ErrSourceFormat, err)
			}
			return err
		}
		c := cell{db: path, rel: rel}
		var task string
		var bad bool
		for rows.Next() {
			if rows.Scan(&c.session, &c.model, &c.provider, &c.first, &c.last, &task, &bad, &c.n[0], &c.n[1], &c.n[2], &c.n[3], &c.n[4]) != nil ||
				bad || strings.TrimSpace(c.session) == "" || task == "" && strings.TrimSpace(c.model) == "" {
				skipped++
				continue
			}
			c.session = strings.TrimSpace(c.session)
			c.key = c.session
			if task != "" {
				parts, _ := json.Marshal([3]string{task, c.provider, c.model})
				c.key += "/aux/" + string(parts)
			}
			c.model = strings.TrimSpace(c.model)
			merge(c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if skipped > 0 {
		return fmt.Errorf("%w: skipped %d malformed row(s)", adapter.ErrSourceFormat, skipped)
	}
	return nil
}

func (c *cell) hash() string {
	h := fnv.New64a()
	for _, s := range []string{c.key, c.model, c.provider, c.first, c.last} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	var buf [21]byte
	for _, n := range c.n {
		h.Write(append(strconv.AppendInt(buf[:0], n, 10), 0))
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if seconds, err := strconv.ParseFloat(s, 64); err == nil && seconds >= -62135596800 && seconds < 253402300800 {
		whole, fraction := math.Modf(seconds)
		return time.Unix(int64(whole), int64(fraction*1e9)).UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	t, _ := time.Parse(time.DateTime, s)
	return t.UTC()
}
