// Package hermes implements an AGGREGATE adapter for the Hermes CLI.
//
// Hermes records per-session token counters in a SQLite database at
// <home>/state.db. A single session's columns GROW as the session runs across
// many polls, so this adapter is aggregate: it emits one AggregateSnapshot per
// session row (the current cumulative totals) keyed by the session id. The
// collector compares each snapshot against the last stored state and appends a
// positive delta as an immutable event, so totals never undercount and survive
// a later deletion of the source row.
//
// Auxiliary calls (title generation, compression, vision, background review and
// so on) are not in the session counters. Hermes records them only in
// session_model_usage, so the adapter emits one more snapshot for each
// (session, task, model, provider) there.
//
// Named profiles keep their own database at <home>/profiles/<name>/state.db.
// One source covers a home and its profiles, because one session can be in more
// than one of these databases: before Hermes 0.17.0, "profile create
// --clone-all" copied the history. No stored value tells a copy from the
// original. So a session is one cell, with the highest value of each counter,
// and a cell that was in two databases never decreases. The result can be too
// low, but not too high:
//   - If two copies of a session grow, only the growth above the highest value
//     counts.
//   - A counter reset of a session with copies is not seen.
//
// One case can count usage again: a session that left its database before this
// version first read it, while an old copy of it remains.
//
// CRITICAL: strictly read-only. The SQLite database is opened with mode=ro so a
// poll can never create, lock for writing, or modify the agent's state.
package hermes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // register the pure-Go "sqlite" driver

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	// HomeEnv may hold a comma-separated list of Hermes home directories.
	HomeEnv = "HERMES_HOME"
	// dbName is the SQLite state database within a Hermes home.
	dbName = "state.db"
	// driverName is the modernc.org/sqlite database/sql driver name.
	driverName = "sqlite"
	// metaProject preserves the adapter's established session project label.
	metaProject = "hermes"
)

// sessionsQuery selects every session that has a model attributed. The token
// columns are cumulative running totals that grow as the session continues.
const sessionsQuery = `SELECT id, model, billing_provider, started_at, ended_at,
	input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens
	FROM sessions
	WHERE model IS NOT NULL AND TRIM(model) != ''`

// auxQuery selects the usage that is only in session_model_usage. Rows with an
// empty task repeat the session counters. voice_chat is a main-loop route: its
// calls are in the session counters too.
// SUM reads text as zero, so the last column finds damaged counters.
const auxQuery = `SELECT session_id, task, model, billing_provider, MAX(last_seen),
	SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens), SUM(cache_write_tokens), SUM(reasoning_tokens),
	MAX(typeof(input_tokens) NOT IN ('integer', 'null') OR typeof(output_tokens) NOT IN ('integer', 'null')
		OR typeof(cache_read_tokens) NOT IN ('integer', 'null') OR typeof(cache_write_tokens) NOT IN ('integer', 'null')
		OR typeof(reasoning_tokens) NOT IN ('integer', 'null'))
	FROM session_model_usage
	WHERE task NOT IN ('', 'voice_chat')
	GROUP BY session_id, task, model, billing_provider`

// Adapter reads the Hermes state database. Read-only.
type Adapter struct{}

// New returns a Hermes adapter.
func New() adapter.Adapter { return Adapter{} }

// ID returns the stable tool identifier.
func (Adapter) ID() string { return model.ToolHermes }

// DisplayName returns the human-friendly name.
func (Adapter) DisplayName() string { return "Hermes" }

// Capabilities declares what this project can say about Hermes.
//
// Cost is COMPUTED and there is NO activity at all: this adapter references
// model.ActivityEvent nowhere, so its surface exposes usage and nothing else.
//
// The live session captures and the exact writer accounting evidence are
// recorded in testdata/live-1.1.1.provenance.md and
// testdata/live-2026.9.11.provenance.md.
func (Adapter) Capabilities() model.ToolCapability {
	return model.ToolCapability{
		Tool:      model.ToolHermes,
		Cost:      model.CostComputed,
		Activity:  model.ActivityNone,
		Reasoning: model.ReasoningReportFor(model.ToolHermes),
		Tier:      model.TierLive,
	}
}

// homes returns the configured Hermes home directories. HERMES_HOME may be a
// comma-separated list; otherwise the discovery root (override or ~/.hermes).
func (a Adapter) homes(cfg adapter.DiscoverConfig) []string {
	if env := strings.TrimSpace(os.Getenv(HomeEnv)); env != "" {
		var out []string
		for _, p := range strings.Split(env, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	def := ""
	if cfg.Home != "" {
		def = filepath.Join(cfg.Home, ".hermes")
	}
	return []string{cfg.Root(model.ToolHermes, def)}
}

// Discover returns one source for each home that has a state.db, in the home
// or in one of its profiles. The source path is <home>/state.db, also when only
// profiles have a database.
func (a Adapter) Discover(ctx context.Context, cfg adapter.DiscoverConfig) ([]adapter.Source, error) {
	homes := a.homes(cfg)
	configured := make(map[string]bool, len(homes))
	for _, home := range homes {
		configured[filepath.Clean(home)] = true
	}
	seen := make(map[string]bool)
	var srcs []adapter.Source
	for _, home := range homes {
		if home == "" {
			continue
		}
		// The source of an enclosing home already reads this profile.
		if parent := filepath.Dir(filepath.Clean(home)); filepath.Base(parent) == "profiles" && configured[filepath.Dir(parent)] {
			continue
		}
		db := filepath.Join(home, dbName)
		if seen[db] || !isFile(databases(db)[0]) {
			continue
		}
		seen[db] = true
		srcs = append(srcs, adapter.Source{
			Tool:  model.ToolHermes,
			Class: model.Aggregate,
			Path:  db,
			Label: "Hermes sessions: " + db,
			Meta:  map[string]string{"home": home},
		})
	}
	return srcs, nil
}

// databases returns the state databases of a source: the one of the home, then
// those of its profiles. Without any profile database it returns path alone, so
// that a missing file stays an error.
func databases(path string) []string {
	var dbs []string
	profiles := filepath.Join(filepath.Dir(path), "profiles")
	entries, _ := os.ReadDir(profiles) // sorted by name; absent means none
	for _, e := range entries {
		if db := filepath.Join(profiles, e.Name(), dbName); !strings.HasPrefix(e.Name(), ".") && isFile(db) {
			dbs = append(dbs, db)
		}
	}
	if isFile(path) || len(dbs) == 0 {
		dbs = append([]string{path}, dbs...)
	}
	return dbs
}

// ckptState is the incremental gate persisted in the checkpoint. Level 1: the
// db + WAL file stamps of every database of the source — every Hermes commit
// touches one of them, so equal stamps mean there is no new data and nothing is
// opened. Level 2: a content hash per cell — session rows GROW IN PLACE across
// polls (a rowid watermark is inapplicable), so an unchanged hash skips the
// cell's snapshot and with it the collector's per-cell state read/write.
// A checkpoint of an older format has no Files, so it causes one full read.
type ckptState struct {
	Files    map[string][4]int64 `json:"files,omitempty"`
	Sessions map[string]string   `json:"sessions,omitempty"`
	Cells    map[string]cellMark `json:"cells,omitempty"`
}

// cellMark is what the last read saw of one cell. It stays after the row is
// gone, so that an older copy of the row does not look like a counter reset.
type cellMark struct {
	DB     string   `json:"db"`               // database, relative to the home
	Tokens [5]int64 `json:"n"`                // counters in cell order
	Shared bool     `json:"shared,omitempty"` // seen in more than one database
}

// cell is one session row, or one auxiliary usage group, of one database.
type cell struct {
	key, session, model, provider string
	aux                           bool
	first, last                   string   // started_at and ended_at, or last_seen
	n                             [5]int64 // input, output, cache read, cache write, reasoning
	db                            string
}

func (c cell) size() int64 {
	return adapter.NonNeg(c.n[0]) + adapter.NonNeg(c.n[1]) + adapter.NonNeg(c.n[2]) + adapter.NonNeg(c.n[3])
}

func (c cell) snapshot(now time.Time) model.AggregateSnapshot {
	// Prefer the row's real timestamps so a delta accrued while the daemon
	// was down lands inside the session's window, not as a spike at the
	// restart second: ended_at or last_seen first, then started_at, poll time
	// last.
	observed := now
	if ts := parseTime(c.last); !ts.IsZero() {
		observed = ts
	} else if ts := parseTime(c.first); !ts.IsZero() {
		observed = ts
	}
	startedAt := c.first
	if c.aux {
		startedAt = ""
	}
	s := model.AggregateSnapshot{
		Tool:                model.ToolHermes,
		Key:                 c.key,
		Model:               c.model,
		Provider:            strings.TrimSpace(c.provider),
		SessionID:           c.session,
		Project:             metaProject,
		ObservedTime:        observed,
		InputTokens:         adapter.NonNeg(c.n[0]),
		OutputTokens:        adapter.NonNeg(c.n[1]),
		CacheReadTokens:     adapter.NonNeg(c.n[2]),
		CacheCreationTokens: adapter.NonNeg(c.n[3]), // cache_write_tokens
		ReasoningTokens:     adapter.NonNeg(c.n[4]),
		SourcePath:          c.db,
		Raw:                 rawJSON(c.provider, startedAt),
	}
	// Hermes v2026.9.11 CanonicalUsage separates the cache input buckets and
	// reads reasoning from output-token details. Its total_tokens includes
	// output once; see the versioned capture provenance.
	s.TotalTokens = c.size()
	return s
}

// fileStamp returns (size, mtimeNS) for path, or (-1, 0) when absent — a WAL
// appearing or vanishing must break gate equality.
func fileStamp(path string) (int64, int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, 0
	}
	return fi.Size(), fi.ModTime().UnixNano()
}

// Collect reads the state databases of a source read-only and emits one
// AggregateSnapshot per cell. A damaged row or database is skipped; the others
// are still read and a non-fatal error describes what was skipped.
func (a Adapter) Collect(ctx context.Context, src adapter.Source) (adapter.Observation, error) {
	return a.CollectIncremental(ctx, src, nil)
}

// CollectIncremental applies the two-level gate described on ckptState. A nil
// cp is a full read.
func (a Adapter) CollectIncremental(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	home := filepath.Dir(src.Path)
	dbs := databases(src.Path)
	gate := ckptState{Files: make(map[string][4]int64, len(dbs)), Sessions: map[string]string{}, Cells: map[string]cellMark{}}
	for _, db := range dbs {
		var st [4]int64
		st[0], st[1] = fileStamp(db)
		st[2], st[3] = fileStamp(db + "-wal")
		gate.Files[relative(home, db)] = st
	}

	var prev ckptState
	if cp != nil && cp.State != "" {
		if err := json.Unmarshal([]byte(cp.State), &prev); err != nil {
			prev = ckptState{}
		} else if maps.Equal(prev.Files, gate.Files) {
			return adapter.Observation{}, nil // untouched: skip, keep stored checkpoint
		}
	}
	maps.Copy(gate.Cells, prev.Cells)

	// Merge the copies of a cell: highest value of each counter, and the other
	// attributes from the largest copy. A tie keeps the first database.
	type merged struct {
		cell
		copies int
	}
	var order []*merged
	byKey := make(map[string]*merged)
	var errs []error
	for _, db := range dbs {
		cells, err := readDatabase(ctx, db)
		if err != nil {
			errs = append(errs, err)
		}
		for _, c := range cells {
			m := byKey[c.key]
			if m == nil {
				m = &merged{cell: c, copies: 1}
				byKey[c.key] = m
				order = append(order, m)
				continue
			}
			high := m.n
			for i := range high {
				high[i] = max(high[i], c.n[i])
			}
			if c.size() > m.size() {
				m.cell = c
			}
			m.n, m.copies = high, m.copies+1
		}
	}

	now := time.Now().UTC()
	var snaps []model.AggregateSnapshot
	for _, m := range order {
		db := relative(home, m.db)
		mark, known := prev.Cells[m.key]
		shared := m.copies > 1 || known && (mark.Shared || mark.DB != db)
		if known && shared {
			for i := range m.n {
				m.n[i] = max(m.n[i], mark.Tokens[i])
			}
		}
		gate.Cells[m.key] = cellMark{DB: db, Tokens: m.n, Shared: shared}
		hash := rowHash(m.key, m.model, m.provider, m.first, m.last, m.n[0], m.n[1], m.n[2], m.n[3], m.n[4])
		gate.Sessions[m.key] = hash
		if prev.Sessions[m.key] == hash {
			continue // unchanged since the last applied cycle
		}
		snaps = append(snaps, m.snapshot(now))
	}

	obs := adapter.Observation{Snapshots: snaps}
	failed := errors.Join(errs...)
	if failed != nil {
		if len(dbs) == 1 {
			// No checkpoint: the next cycle reads everything again.
			return obs, failed
		}
		// Keep the cell marks of the healthy databases, but no file stamps,
		// so that the next cycle still reads everything again.
		gate.Files = nil
	}
	if stateJSON, err := json.Marshal(gate); err == nil {
		obs.Checkpoint = &model.SourceCheckpoint{
			Tool: model.ToolHermes, SourcePath: src.Path, State: string(stateJSON),
		}
	}
	return obs, failed
}

// relative names a database in the checkpoint.
func relative(home, db string) string {
	if rel, err := filepath.Rel(home, db); err == nil {
		return rel
	}
	return db
}

// readDatabase returns the cells of one state database. With an error it still
// returns the cells that it could read.
func readDatabase(ctx context.Context, path string) ([]cell, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return nil, fmt.Errorf("hermes: open %s: %w", path, err)
	}
	defer db.Close()

	var cells []cell
	var skipped int
	query := func(q string, scan func(*sql.Rows) (cell, bool)) error {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			if strings.Contains(err.Error(), "no such table: sessions") || strings.Contains(err.Error(), "no such column:") {
				err = fmt.Errorf("%w: %w", adapter.ErrSourceFormat, err)
			}
			return fmt.Errorf("hermes: query %s: %w", path, err)
		}
		defer rows.Close()
		for rows.Next() {
			if c, ok := scan(rows); ok {
				c.db = path
				cells = append(cells, c)
			} else {
				skipped++
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("hermes: iterate %s: %w", path, err)
		}
		return nil
	}

	if err := query(sessionsQuery, scanSession); err != nil {
		return cells, err
	}
	// A database without the task column (before Hermes 0.19.0) has no
	// auxiliary usage.
	var hasTask bool
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM pragma_table_info('session_model_usage') WHERE name = 'task'`).Scan(&hasTask); err != nil {
		return cells, fmt.Errorf("hermes: inspect %s: %w", path, err)
	}
	if hasTask {
		if err := query(auxQuery, scanAux); err != nil {
			return cells, err
		}
	}
	if skipped > 0 {
		return cells, fmt.Errorf("hermes: %w: skipped %d malformed row(s) in %s", adapter.ErrSourceFormat, skipped, path)
	}
	return cells, nil
}

func scanSession(rows *sql.Rows) (cell, bool) {
	var (
		id, mdl                      string
		provider, startedAt, endedAt sql.NullString
		n                            [5]sql.NullInt64
	)
	// The query order is input, output, cache read, cache write, reasoning.
	if err := rows.Scan(&id, &mdl, &provider, &startedAt, &endedAt, &n[0], &n[1], &n[2], &n[3], &n[4]); err != nil {
		return cell{}, false
	}
	c := cell{session: strings.TrimSpace(id), model: strings.TrimSpace(mdl), provider: provider.String,
		first: startedAt.String, last: endedAt.String}
	c.key = c.session
	for i := range n {
		c.n[i] = n[i].Int64
	}
	return c, c.session != "" && c.model != ""
}

func scanAux(rows *sql.Rows) (cell, bool) {
	var (
		id, task, mdl, provider, lastSeen sql.NullString
		n                                 [5]sql.NullInt64
		damaged                           bool
	)
	if err := rows.Scan(&id, &task, &mdl, &provider, &lastSeen, &n[0], &n[1], &n[2], &n[3], &n[4], &damaged); err != nil {
		return cell{}, false
	}
	c := cell{session: strings.TrimSpace(id.String), model: strings.TrimSpace(mdl.String), provider: provider.String,
		aux: true, last: lastSeen.String}
	// A JSON array keeps the parts apart: models and providers can hold "/".
	parts, err := json.Marshal([]string{task.String, provider.String, mdl.String})
	c.key = c.session + "/aux/" + string(parts)
	for i := range n {
		c.n[i] = n[i].Int64
	}
	return c, err == nil && !damaged && c.session != ""
}

// rowHash fingerprints one session row's read columns. FNV-1a is sufficient:
// a collision only skips one poll of one row until the row next changes.
func rowHash(id, mdl, provider, startedAt, endedAt string, nums ...int64) string {
	h := fnv.New64a()
	for _, s := range []string{id, mdl, provider, startedAt, endedAt} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	for _, n := range nums {
		h.Write([]byte(strconv.FormatInt(n, 10)))
		h.Write([]byte{0})
	}
	return strconv.FormatUint(h.Sum64(), 16)
}

// openReadOnly opens a SQLite database strictly read-only. mode=ro prevents
// create/write/lock; query_only additionally refuses any write statement on
// the connection; busy_timeout keeps a transient lock from failing the poll.
// immutable=1 is deliberately NOT used: state.db is written concurrently by
// Hermes, and SQLite documents wrong results when an immutable-flagged file
// changes — a stale read below the stored baseline trips the collector's
// reset branch and re-adds the full current value as new usage, forever.
func openReadOnly(path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	dsn := u.String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// parseTime accepts Hermes's Unix seconds and legacy textual timestamps.
// A naked SQLite datetime carries no zone and is taken as UTC.
func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateTime} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	if seconds, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds >= -62135596800 && seconds < 253402300800 {
		whole, fraction := math.Modf(seconds)
		return time.Unix(int64(whole), int64(fraction*1e9)).UTC()
	}
	return time.Time{}
}

// rawJSON builds the audit blob carrying provider + start time. Built by hand
// (no encoding/json) since both values are short, controlled strings.
func rawJSON(provider, startedAt string) string {
	var b strings.Builder
	b.WriteString(`{"billing_provider":`)
	b.WriteString(quote(provider))
	b.WriteString(`,"started_at":`)
	b.WriteString(quote(startedAt))
	b.WriteByte('}')
	return b.String()
}

// quote returns a minimally-escaped JSON string literal.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// isFile reports whether path exists and is a regular file.
func isFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}
