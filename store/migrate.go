package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

type migration struct {
	version    int
	statements []string
}

const rollupV4TableDDL = `CREATE TABLE IF NOT EXISTS usage_rollup (
  bucket_start_unix     INTEGER NOT NULL,
  tool                  TEXT    NOT NULL,
  model                 TEXT    NOT NULL DEFAULT '',
  project               TEXT    NOT NULL DEFAULT '',
  input_tokens          INTEGER NOT NULL DEFAULT 0,
  output_tokens         INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens      INTEGER NOT NULL DEFAULT 0,
  total_tokens          INTEGER NOT NULL DEFAULT 0,
  events                INTEGER NOT NULL DEFAULT 0,
  cost_micro_usd        INTEGER NOT NULL DEFAULT 0,
  unpriced_events       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (bucket_start_unix, tool, model, project)
) WITHOUT ROWID`

func skillContextV6Statements() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS usage_skill_context (
  usage_dedup_key    TEXT    NOT NULL PRIMARY KEY,
  tool               TEXT    NOT NULL,
  skill              TEXT    NOT NULL,
  session_id         TEXT    NOT NULL DEFAULT '',
  project            TEXT    NOT NULL DEFAULT '',
  model              TEXT    NOT NULL DEFAULT '',
  event_time_unix    INTEGER NOT NULL,
  observed_time_unix INTEGER NOT NULL,
  source_path        TEXT    NOT NULL DEFAULT '',
  CHECK (usage_dedup_key <> ''),
  CHECK (skill <> '')
)`,
		`CREATE INDEX IF NOT EXISTS idx_skillctx_skill_time ON usage_skill_context(skill, event_time_unix)`,
		`CREATE INDEX IF NOT EXISTS idx_skillctx_event_time ON usage_skill_context(event_time_unix)`,
		`CREATE INDEX IF NOT EXISTS idx_skillctx_session    ON usage_skill_context(session_id)`,
		`CREATE TRIGGER IF NOT EXISTS trg_skillctx_no_update
BEFORE UPDATE ON usage_skill_context
BEGIN SELECT RAISE(ABORT, 'usage_skill_context is append-only: UPDATE forbidden'); END`,
		`CREATE TRIGGER IF NOT EXISTS trg_skillctx_no_delete
BEFORE DELETE ON usage_skill_context
BEGIN SELECT RAISE(ABORT, 'usage_skill_context is append-only: DELETE forbidden'); END`,
	}
}

// Keep these sections frozen when adding migrations that replace a table.
func schemaSection(table string) string {
	_, rest, ok := strings.Cut(schemaSQL, "-- table "+table)
	if !ok {
		panic("store: missing schema section " + table)
	}
	ddl, _, _ := strings.Cut(rest, "\n-- table ")
	return strings.TrimSpace(ddl)
}

func activityV5Statements() []string { return []string{schemaSection("activity_events")} }

func turnContextV7Statements() []string {
	return []string{schemaSection("usage_turn_context"), `DROP TABLE IF EXISTS usage_skill_context`,
		`DELETE FROM source_checkpoints WHERE tool = '` + model.ToolClaudeCode + `'`}
}

var migrations = []migration{
	{2, []string{schemaSection("source_checkpoints")}},
	{3, []string{
		`ALTER TABLE usage_events ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_events ADD COLUMN service_tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE usage_events ADD COLUMN cost_micro_usd INTEGER`,
		`ALTER TABLE usage_events ADD COLUMN price_source TEXT NOT NULL DEFAULT ''`,
	}},
	{4, []string{rollupV4TableDDL}},
	{5, activityV5Statements()},
	{6, skillContextV6Statements()},
	{7, turnContextV7Statements()},
	{8, []string{`DROP TABLE IF EXISTS usage_rollup`, schemaSection("usage_rollup"),
		`DELETE FROM schema_meta WHERE key='rollup_watermark'`,
		`DROP TABLE IF EXISTS activity_usage_counts`, schemaSection("activity_usage_counts"), rebuildActivityUsageCountsSQL}},
	{9, []string{schemaSection("code_changes")}},
}

const stampVersion = `INSERT INTO schema_meta(key,value) VALUES('schema_version',?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`

func ensureSchema(ctx context.Context, db *sql.DB, path string) error {
	return checkSchema(ctx, db, path, false, false)
}

func checkSchema(ctx context.Context, db *sql.DB, path string, readOnly, backup bool) error {
	version, err := databaseVersion(ctx, db)
	switch {
	case err != nil || version == SchemaVersion:
		return err
	case version > SchemaVersion:
		return newerSchema(path, version)
	case readOnly:
		return fmt.Errorf("store: %s records schema v%d, need v%d. Open read-write once to migrate it", path, version, SchemaVersion)
	case version == 0:
		return createSchema(ctx, db, path)
	case backup:
		return migrateWithBackup(ctx, db, path, version)
	default:
		return applyMigrations(ctx, db, version, SchemaVersion, migrations)
	}
}

func createSchema(ctx context.Context, db *sql.DB, path string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("store: apply schema: %w", err)
	}
	if err = verifyEventColumns(ctx, tx, path); err != nil {
		return err
	}
	// Do not overwrite a stamp from another opener that won the write lock.
	if v, err := readSchemaVersion(ctx, tx); err != nil || v != 0 {
		if v > SchemaVersion {
			return newerSchema(path, v)
		}
		if v != 0 && v != SchemaVersion {
			return fmt.Errorf("store: concurrent initialization at v%d", v)
		}
		return err
	}
	return stampSchema(ctx, tx, SchemaVersion)
}

func stampSchema(ctx context.Context, tx *sql.Tx, version int) error {
	if _, err := tx.ExecContext(ctx, stampVersion, version); err != nil {
		return fmt.Errorf("store: stamp schema version v%d: %w", version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit schema v%d: %w", version, err)
	}
	return nil
}

func applyMigrations(ctx context.Context, db *sql.DB, from, to int, steps []migration) error {
	next := from + 1
	for _, m := range steps {
		if m.version <= from {
			continue
		}
		if m.version > to {
			break
		}
		if m.version != next {
			return fmt.Errorf("store: migration to v%d missing (next step is v%d)", next, m.version)
		}
		if err := applyMigration(ctx, db, m); err != nil {
			return err
		}
		next++
	}
	if next != to+1 {
		return fmt.Errorf("store: no migration path from v%d to v%d", from, to)
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration v%d: %w", m.version, err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`UPDATE schema_meta SET value=value WHERE key='schema_version'`); err != nil {
		return fmt.Errorf("store: lock for migration v%d: %w", m.version, err)
	}
	cur, err := readSchemaVersion(ctx, tx)
	if err != nil {
		return fmt.Errorf("store: re-read schema version for v%d: %w", m.version, err)
	}
	if cur >= m.version {
		return nil // another process already ran this step; deferred Rollback releases the lock
	}
	if cur != m.version-1 {
		return fmt.Errorf("store: migration v%d expected database at v%d, found v%d", m.version, m.version-1, cur)
	}

	for _, stmt := range m.statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: migration v%d: %w", m.version, err)
		}
	}
	return stampSchema(ctx, tx, m.version)
}

var eventColumns = strings.Fields("id dedup_key tool model session_id project event_time_unix observed_time_unix " +
	tokenColumns + " request_id message_id source_path kind raw provider service_tier cost_micro_usd price_source")

func verifyEventColumns(ctx context.Context, db *sql.Tx, path string) error {
	have, err := columnSet(ctx, db, "usage_events")
	if err != nil {
		return err
	}
	var missing []string
	for _, c := range eventColumns {
		if !have[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_events)`).Scan(&exists); err != nil {
		return err
	}
	advice := "The table is empty. To start again, delete it together with its -wal and -shm sidecars."
	if exists {
		advice = "It contains recorded events. Keep the file with its -wal and -shm sidecars and do NOT delete it."
	}
	return fmt.Errorf("store: %s has unversioned usage_events missing columns %s. %s", path, strings.Join(missing, ", "), advice)
}

func columnSet(ctx context.Context, db rowsQuerier, table string) (map[string]bool, error) {
	var name string
	out := map[string]bool{}
	err := scanRows(ctx, db, "SELECT name FROM pragma_table_info(?)", []any{table}, func() { out[name] = true }, &name)
	if err != nil {
		return nil, fmt.Errorf("store: read columns of %s: %w", table, err)
	}
	return out, nil
}

func tableExists(ctx context.Context, db rowQuerier, name string) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, name).Scan(&found)
	return found, err
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type rowsQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func databaseVersion(ctx context.Context, db *sql.DB) (int, error) {
	v, err := readSchemaVersion(ctx, db)
	if err == nil {
		return v, nil
	}
	if hasMeta, terr := tableExists(ctx, db, "schema_meta"); terr == nil {
		if !hasMeta {
			return 0, nil
		}
		return readSchemaVersion(ctx, db)
	}
	return 0, err
}

func readSchemaVersion(ctx context.Context, q rowQuerier) (int, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM schema_meta WHERE key='schema_version'`).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("unrecognized schema_version %q", v)
	}
	return n, nil
}
