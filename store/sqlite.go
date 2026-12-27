package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

//go:embed schema.sql
var schemaSQL string

// SchemaVersion is the current ledger schema.
const SchemaVersion = 9

// Reader serves queries and can run alongside a WAL writer.
type Reader struct {
	db             *sql.DB
	path, absolute string
	mu             sync.Mutex
	closed         bool
	checkpoint     *sql.Stmt
	cache          *readerCache
}

type readerCache struct {
	observer       *sql.DB
	watch          *sql.Conn
	version        *sql.Stmt
	last           int64
	clean          bool
	syncedRevision string
	cacheBytes     int
	checkpoints    map[[2]string]model.SourceCheckpoint
}

// Ledger adds writes to a Reader.
type Ledger struct{ *Reader }

// Open creates or migrates a ledger with WAL and synchronous=FULL.
func Open(path string) (*Ledger, error) {
	if path == "" {
		return nil, fmt.Errorf("store: empty database path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	r, err := openReader(path, false)
	if err != nil {
		return nil, err
	}
	restrictPerms(path)
	return &Ledger{r}, nil
}

// OpenReadOnly requires an existing ledger at exactly SchemaVersion.
func OpenReadOnly(path string) (*Reader, error) { return openReader(path, true) }

func openReader(path string, readOnly bool) (*Reader, error) {
	if path == "" {
		return nil, fmt.Errorf("store: empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	var backup string
	if !readOnly {
		backup, err = prepareMigration(ctx, path, abs)
		if err != nil {
			return nil, fmt.Errorf("store: open %s: %w", path, err)
		}
	}
	db, err := sql.Open("sqlite", sqliteFileURI(abs, readOnly))
	if err != nil {
		return nil, err
	}
	if err := checkSchema(ctx, db, path, readOnly, backup == ""); err != nil {
		if backup != "" {
			err = migrationFailure(ctx, db, path, backup, err)
		}
		db.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if backup != "" {
		if err := verifyCompletedMigration(ctx, path, backup); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: open %s: %w", path, err)
		}
	}
	return &Reader{db: db, path: path, absolute: abs}, nil
}

func newerSchema(path string, version int) error {
	return fmt.Errorf("%w: %s records v%d, this binary's is v%d. Upgrade aiusage to open it", ErrSchemaNewer, path, version, SchemaVersion)
}

func restrictPerms(path string) {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
}

// Close releases the reader and its cached statements.
func (s *Reader) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.checkpoint != nil {
		s.checkpoint.Close()
	}
	s.closeCache()
	return s.db.Close()
}

func (s *Reader) closeCache() {
	if c := s.cache; c != nil {
		c.version.Close()
		c.watch.Close()
		c.observer.Close()
		s.cache = nil
	}
}

// data_version only compares commits from other connections. Keep one
// read-only connection out of the pool, even when the writer is replaced.
// Sample before reading so a concurrent commit invalidates the next lookup.
func (s *Reader) refresh(ctx context.Context) error {
	if s.closed {
		return sql.ErrConnDone
	}
	if s.cache == nil {
		path := s.absolute
		if path == "" {
			path = s.path
		}
		db, _, err := openRecoveryReadOnly(ctx, path)
		if err != nil {
			return err
		}
		watch, err := db.Conn(ctx)
		if err != nil {
			db.Close()
			return err
		}
		version, err := watch.PrepareContext(ctx, "PRAGMA data_version")
		if err != nil {
			watch.Close()
			db.Close()
			return err
		}
		s.cache = &readerCache{observer: db, watch: watch, version: version}
	}
	c := s.cache
	var v int64
	if err := c.version.QueryRowContext(ctx).Scan(&v); err != nil {
		s.closeCache()
		return err
	}
	if v != c.last {
		c.clean, c.syncedRevision = false, ""
		c.checkpoints, c.cacheBytes, c.last = nil, 0, v
	}
	return nil
}

// Checkpoint returns the last committed cursor, or nil for an unknown source.
func (s *Reader) Checkpoint(ctx context.Context, tool, sourcePath string) (*model.SourceCheckpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(ctx); err != nil {
		return nil, err
	}
	c := s.cache
	key := [2]string{tool, sourcePath}
	if cp, ok := c.checkpoints[key]; ok {
		return &cp, nil
	}
	if s.checkpoint == nil {
		stmt, err := s.db.PrepareContext(ctx, `SELECT size_bytes,mtime_ns,read_offset,watermark,COALESCE(state,'')
 FROM source_checkpoints WHERE tool=? AND source_path=?`)
		if err != nil {
			return nil, err
		}
		s.checkpoint = stmt
	}
	cp := model.SourceCheckpoint{Tool: tool, SourcePath: sourcePath}
	err := s.checkpoint.QueryRowContext(ctx, tool, sourcePath).Scan(&cp.Size, &cp.MTimeNS, &cp.Offset, &cp.Watermark, &cp.State)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: checkpoint %s/%s: %w", tool, sourcePath, err)
	}
	// Limit retained paths and parser state for large source trees.
	size := len(tool) + len(sourcePath) + len(cp.State)
	if len(c.checkpoints) < 4096 && size <= 1<<20-c.cacheBytes {
		if c.checkpoints == nil {
			c.checkpoints = make(map[[2]string]model.SourceCheckpoint)
		}
		c.cacheBytes += size
		c.checkpoints[key] = cp
	}
	return &cp, nil
}

func upsertCheckpoint(ctx context.Context, db execer, cp model.SourceCheckpoint) error {
	if cp.Tool == "" || cp.SourcePath == "" {
		return fmt.Errorf("store: checkpoint missing tool/source path (%q/%q)", cp.Tool, cp.SourcePath)
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO source_checkpoints (
			tool, source_path, size_bytes, mtime_ns, read_offset, watermark, state
		) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(tool, source_path) DO UPDATE SET
			size_bytes=excluded.size_bytes, mtime_ns=excluded.mtime_ns,
			read_offset=excluded.read_offset, watermark=excluded.watermark,
			state=excluded.state`,
		cp.Tool, cp.SourcePath, cp.Size, cp.MTimeNS, cp.Offset, cp.Watermark, nullString(cp.State),
	)
	if err != nil {
		return fmt.Errorf("store: upsert checkpoint %s/%s: %w", cp.Tool, cp.SourcePath, err)
	}
	return nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullCost(e model.UsageEvent) any {
	if c, ok := e.Cost(); ok {
		return c
	}
	return nil
}

// LastState returns the last counters for an accumulator, or nil when absent.
func (s *Reader) LastState(ctx context.Context, tool, key string) (*model.AggregateSnapshot, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT model, session_id, project, observed_time_unix,
		       input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
		       reasoning_tokens, total_tokens, source_path, COALESCE(raw,'')
		FROM aggregate_state WHERE tool=? AND acc_key=?`, tool, key)

	out := model.AggregateSnapshot{Tool: tool, Key: key}
	var observed int64
	err := row.Scan(
		&out.Model, &out.SessionID, &out.Project, &observed,
		&out.InputTokens, &out.OutputTokens, &out.CacheCreationTokens, &out.CacheReadTokens,
		&out.ReasoningTokens, &out.TotalTokens, &out.SourcePath, &out.Raw,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: last state %s/%s: %w", tool, key, err)
	}
	out.ObservedTime = time.Unix(observed, 0).UTC()
	return &out, nil
}

// UpsertState replaces the counters for an accumulator.
func (l *Ledger) UpsertState(ctx context.Context, st model.AggregateSnapshot) error {
	return upsertState(ctx, l.db, st)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func upsertState(ctx context.Context, db execer, st model.AggregateSnapshot) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO aggregate_state (
			tool, acc_key, model, session_id, project, observed_time_unix,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
			reasoning_tokens, total_tokens, source_path, raw
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(tool, acc_key) DO UPDATE SET
			model=excluded.model, session_id=excluded.session_id, project=excluded.project,
			observed_time_unix=excluded.observed_time_unix,
			input_tokens=excluded.input_tokens, output_tokens=excluded.output_tokens,
			cache_creation_tokens=excluded.cache_creation_tokens,
			cache_read_tokens=excluded.cache_read_tokens,
			reasoning_tokens=excluded.reasoning_tokens, total_tokens=excluded.total_tokens,
			source_path=excluded.source_path, raw=excluded.raw`,
		st.Tool, st.Key, st.Model, st.SessionID, st.Project, st.ObservedTime.UTC().Unix(),
		st.InputTokens, st.OutputTokens, st.CacheCreationTokens, st.CacheReadTokens,
		st.ReasoningTokens, st.TotalTokens, st.SourcePath, nullString(st.Raw),
	)
	if err != nil {
		return fmt.Errorf("store: upsert state %s/%s: %w", st.Tool, st.Key, err)
	}
	return nil
}

const eventColumnsNoRaw = `id, tool, model, session_id, project, event_time_unix, observed_time_unix,
	input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
	reasoning_tokens, total_tokens, request_id, message_id, source_path, kind,
	dedup_key, provider, service_tier, cost_micro_usd, price_source`

// ListEvents lists events in time and ID order unless WithKeyset selects ID order.
func (s *Reader) ListEvents(ctx context.Context, f Filter, opts ...ListOption) ([]model.UsageEvent, error) {
	var lo listOptions
	for _, fn := range opts {
		fn(&lo)
	}
	where, args := usageWhere(f, "event_time_unix")
	cols := eventColumnsNoRaw
	if lo.includeRaw {
		cols += ", COALESCE(raw,'')"
	}
	order := " ORDER BY event_time_unix, id"

	if lo.keyset {
		order = " ORDER BY id"
		if lo.afterID > 0 {
			where = and(where, "id > ?")
			args = append(args, lo.afterID)
		}
	} else if lo.afterID > 0 {
		where = and(where, "(event_time_unix, id) > (?, ?)")
		args = append(args, lo.afterEventTime.Unix(), lo.afterID)
	}
	q := "SELECT " + cols + " FROM usage_events" + where + order
	if lo.limit > 0 {
		q += " LIMIT ?"
		args = append(args, lo.limit)
	}
	return readEvents(ctx, s.db, q, args, lo.includeRaw, lo.limit)
}

// Each scan replaces the event fields. A non-null cost needs its own pointer.
type eventScan struct {
	e               model.UsageEvent
	stamp, observed int64
	kind            string
	cost            sql.NullInt64
}

func (s *eventScan) dest(raw bool) []any {
	e := &s.e
	dest := []any{&e.ID, &e.Tool, &e.Model, &e.SessionID, &e.Project, &s.stamp, &s.observed,
		&e.InputTokens, &e.OutputTokens, &e.CacheCreationTokens, &e.CacheReadTokens, &e.ReasoningTokens, &e.TotalTokens,
		&e.RequestID, &e.MessageID, &e.SourcePath, &s.kind, &e.DedupKey, &e.Provider, &e.ServiceTier, &s.cost, &e.PriceSource, &e.Raw}
	if raw {
		return dest
	}
	return dest[:len(dest)-1]
}

func (s *eventScan) event() model.UsageEvent {
	e := s.e
	e.EventTime = time.Unix(s.stamp, 0).UTC()
	e.ObservedTime = time.Unix(s.observed, 0).UTC()
	e.Kind = model.EventKind(s.kind)
	if s.cost.Valid {
		e.SetCost(s.cost.Int64, e.PriceSource)
	}
	return e
}

func readEvents(ctx context.Context, db rowsQuerier, q string, args []any, raw bool, limit int) ([]model.UsageEvent, error) {
	var out []model.UsageEvent
	var scan eventScan
	err := scanRows(ctx, db, q, args, func() {
		if out == nil && limit > 0 {
			out = make([]model.UsageEvent, 0, min(limit, 4096))
		}
		out = append(out, scan.event())
	}, scan.dest(raw)...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	return out, nil
}

// IngestWatermark returns the observation time of the last inserted event.
func (s *Reader) IngestWatermark(ctx context.Context) (time.Time, error) {
	var observed int64
	err := s.db.QueryRowContext(ctx,
		`SELECT observed_time_unix FROM usage_events ORDER BY id DESC LIMIT 1`).Scan(&observed)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("store: read ingest watermark: %w", err)
	}
	return time.Unix(observed, 0).UTC(), nil
}

// LastEventTimes returns the latest event time for each tool using index seeks.
func (s *Reader) LastEventTimes(ctx context.Context) (map[string]time.Time, error) {
	var tool string
	var last int64
	out := make(map[string]time.Time)
	err := scanRows(ctx, s.db, `WITH RECURSIVE tools(tool) AS (
 SELECT MIN(tool) FROM usage_events UNION ALL
 SELECT (SELECT MIN(tool) FROM usage_events WHERE tool > tools.tool) FROM tools WHERE tools.tool IS NOT NULL)
 SELECT tool,(SELECT MAX(event_time_unix) FROM usage_events WHERE tool=tools.tool) FROM tools WHERE tool IS NOT NULL`,
		nil, func() { out[tool] = time.Unix(last, 0).UTC() }, &tool, &last)
	return out, err
}

// SourceStats lists event counts and models per tool.
func (s *Reader) SourceStats(ctx context.Context) ([]SourceStat, error) {
	var out []SourceStat
	var st SourceStat
	var first, last, observed int64
	err := scanRows(ctx, s.db, `SELECT tool,COUNT(*),COUNT(DISTINCT NULLIF(session_id,'')),SUM(total_tokens),
 MIN(event_time_unix),MAX(event_time_unix),MAX(observed_time_unix)
 FROM usage_events GROUP BY tool ORDER BY SUM(total_tokens) DESC`, nil, func() {
		st.FirstEvent = time.Unix(first, 0).UTC()
		st.LastEvent = time.Unix(last, 0).UTC()
		st.LastObserved = time.Unix(observed, 0).UTC()
		out = append(out, st)
	}, &st.Tool, &st.Events, &st.Sessions, &st.Total, &first, &last, &observed)
	if err != nil {
		return nil, fmt.Errorf("store: source stats: %w", err)
	}
	byTool := make(map[string]*SourceStat, len(out))
	for i := range out {
		byTool[out[i].Tool] = &out[i]
	}
	var tool, m string
	err = scanRows(ctx, s.db, `SELECT DISTINCT tool,model FROM usage_events WHERE model<>'' ORDER BY tool,model`, nil, func() {
		if stat := byTool[tool]; stat != nil {
			stat.Models = append(stat.Models, m)
		}
	}, &tool, &m)
	if err != nil {
		return nil, fmt.Errorf("store: distinct models: %w", err)
	}
	return out, nil
}

// Stats returns database size, coverage and row counts.
func (s *Reader) Stats(ctx context.Context) (DBStats, error) {
	st := DBStats{Path: s.path, SchemaVersion: SchemaVersion}
	var first, last sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(DISTINCT tool),COUNT(DISTINCT NULLIF(model,'')),
 MIN(event_time_unix),MAX(event_time_unix),(SELECT COUNT(*) FROM aggregate_state)
 FROM usage_events`).Scan(&st.Events, &st.DistinctTools, &st.DistinctModel, &first, &last, &st.Snapshots)
	if err != nil {
		return DBStats{}, fmt.Errorf("store: stats: %w", err)
	}
	if first.Valid {
		st.EarliestEvent = time.Unix(first.Int64, 0).UTC()
		st.LatestEvent = time.Unix(last.Int64, 0).UTC()
	}
	if v, err := readSchemaVersion(ctx, s.db); err == nil && v > 0 {
		st.SchemaVersion = v
	}
	if fi, err := os.Stat(s.path); err == nil {
		st.SizeBytes = fi.Size()
	}
	return st, nil
}
