package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// VerificationState is the stable result of a read-only database check.
type VerificationState string

const (
	VerificationOK           VerificationState = "ok"
	VerificationRepairable   VerificationState = "repairable"
	VerificationIncompatible VerificationState = "incompatible"
	VerificationCorrupt      VerificationState = "corrupt"
)

// Verification describes a complete read-only check of one database.
type Verification struct {
	Path                string            `json:"path"`
	State               VerificationState `json:"state"`
	Reason              string            `json:"reason,omitempty"`
	SchemaVersion       int               `json:"schema_version"`
	Compatible          bool              `json:"compatible"`
	IntegrityOK         bool              `json:"integrity_ok"`
	ForeignKeysOK       bool              `json:"foreign_keys_ok"`
	ApplicationSchemaOK bool              `json:"application_schema_ok"`
	// RollupChecked covers both derived usage rollup and activity counts.
	RollupChecked bool `json:"rollup_checked"`
	// RollupStale is true when either derived table disagrees with its ledger.
	RollupStale      bool             `json:"rollup_stale"`
	IntegrityErrors  []string         `json:"integrity_errors,omitempty"`
	ForeignKeyErrors []string         `json:"foreign_key_errors,omitempty"`
	SchemaErrors     []string         `json:"schema_errors,omitempty"`
	RowCounts        map[string]int64 `json:"row_counts,omitempty"`
}

// StateError returns nil for OK and wraps ErrSchemaNewer for a newer schema.
func (v Verification) StateError() error {
	if v.State == VerificationOK {
		return nil
	}
	if v.SchemaVersion > SchemaVersion {
		return fmt.Errorf("%w: %s", ErrSchemaNewer, v.Reason)
	}
	return errors.New(v.Reason)
}

// RecordedSchemaVersion reads the version without migration and returns zero for an unknown format.
func RecordedSchemaVersion(ctx context.Context, path string) (int, error) {
	db, absolute, err := openRecoveryReadOnly(ctx, path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	version, _, err := recordedSchemaVersion(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("store: read schema version from %s: %w", absolute, err)
	}
	return version, nil
}

func prepareMigration(ctx context.Context, path, abs string) (string, error) {
	info, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: inspect database before open %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", nil
	}
	version, err := RecordedSchemaVersion(ctx, abs)
	if err != nil {
		return "", err
	}
	if version > SchemaVersion {
		return "", newerSchema(path, version)
	}
	if version < 1 || version == SchemaVersion {
		return "", nil
	}
	return preMigrationBackup(ctx, path, version)
}

func preMigrationBackup(ctx context.Context, path string, version int) (string, error) {
	verification, err := Verify(ctx, path)
	if err != nil {
		return "", fmt.Errorf("store: pre-migration verification of %s failed before any schema statement: %w", path, err)
	}
	if verification.State != VerificationIncompatible || !verification.ApplicationSchemaOK {
		return "", fmt.Errorf("store: pre-migration verification of %s failed before any schema statement: %s", path, verification.Reason)
	}
	destination, err := nextPreMigrationBackupPath(path, version, SchemaVersion, time.Now().UTC())
	if err != nil {
		return "", fmt.Errorf("store: choose pre-migration backup path before any schema statement: %w", err)
	}
	backup, err := Backup(ctx, path, destination)
	if err != nil {
		return "", fmt.Errorf("store: pre-migration backup from v%d to v%d failed before any schema statement: %w", version, SchemaVersion, err)
	}
	if backup.SchemaVersion != version || backup.State != VerificationIncompatible {
		return "", fmt.Errorf("store: pre-migration backup %s did not preserve schema v%d before any schema statement", backup.Path, version)
	}
	return backup.Path, nil
}

func migrateWithBackup(ctx context.Context, db *sql.DB, path string, version int) error {
	backup, err := preMigrationBackup(ctx, path, version)
	if err != nil {
		return err
	}
	if err := applyMigrations(ctx, db, version, SchemaVersion, migrations); err != nil {
		return migrationFailure(ctx, db, path, backup, err)
	}
	return verifyCompletedMigration(ctx, path, backup)
}

func nextPreMigrationBackupPath(database string, from, to int, now time.Time) (string, error) {
	return uniquePath(database, "backups", fmt.Sprintf("pre-migration-v%d-to-v%d", from, to), ".db", now)
}

func uniquePath(path, subdir, label, ext string, now time.Time) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	stem := filepath.Join(filepath.Dir(abs), subdir, label+"-"+now.UTC().Format("20060102T150405Z"))
	candidate := stem + ext
	for n := 2; ; n++ {
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
		candidate = stem + "-" + strconv.Itoa(n) + ext
	}
}

func migrationFailure(ctx context.Context, db *sql.DB, path, backup string, migrationErr error) error {
	version, _ := readSchemaVersion(ctx, db)
	return fmt.Errorf(
		"store: migration of %s failed; surviving schema is v%d and verified snapshot is %s; "+
			"verify with `aiusage db verify %s`, retry with `aiusage --db %s once`, or restore with `aiusage --db %s db restore %s --replace`: %w",
		path, version, backup, path, path, path, backup, migrationErr)
}

func verifyCompletedMigration(ctx context.Context, path, backup string) error {
	verification, err := Verify(ctx, path)
	if err != nil {
		return fmt.Errorf("store: migrated %s to v%d but post-migration verification failed; verified pre-migration snapshot retained at %s: %w",
			path, SchemaVersion, backup, err)
	}
	if verification.State != VerificationOK && verification.State != VerificationRepairable {
		return fmt.Errorf("store: migrated %s to v%d but post-migration verification is %s; verified pre-migration snapshot retained at %s: %s",
			path, SchemaVersion, verification.State, backup, verification.Reason)
	}
	return nil
}

// BackupResult describes a verified, atomically published online backup.
type BackupResult struct {
	Path          string            `json:"path"`
	SizeBytes     int64             `json:"size_bytes"`
	SHA256        string            `json:"sha256"`
	SchemaVersion int               `json:"schema_version"`
	Compatible    bool              `json:"compatible"`
	State         VerificationState `json:"state"`
	RowCounts     map[string]int64  `json:"row_counts,omitempty"`
	Verification  Verification      `json:"verification"`
}

// BackupProgress gives the current phase and number of completed copy batches.
type BackupProgress struct {
	Phase   string `json:"phase"`
	Batches int64  `json:"batches"`
}

const (
	BackupPhaseCopying    = "copying"
	BackupPhaseVerifying  = "verifying"
	BackupPhasePublishing = "publishing"
)

// Verify checks integrity, foreign keys, schema and derived counts in one read snapshot.
func Verify(ctx context.Context, path string) (Verification, error) {
	db, abs, err := openRecoveryReadOnly(ctx, path)
	v := Verification{Path: abs, RowCounts: map[string]int64{}}
	fail := func(reason string, issues *[]string, err error) (Verification, error) {
		if err != nil {
			if ctx.Err() != nil {
				return Verification{}, ctx.Err()
			}
			if isBusySQLiteError(err) {
				return Verification{}, fmt.Errorf("store: verify %s: %w", abs, err)
			}
			*issues = append(*issues, err.Error())
		}
		v.State, v.Reason = VerificationCorrupt, reason+": "+strings.Join(*issues, "; ")
		return v, nil
	}
	var tx *sql.Tx
	if err == nil {
		defer db.Close()
		tx, err = db.BeginTx(ctx, nil)
	}
	if err == nil {
		defer tx.Rollback()
		v.IntegrityErrors, err = integrityCheck(ctx, tx)
	}
	if err != nil && !isCorruptSQLiteError(err) {
		return Verification{}, err
	}
	v.IntegrityOK = err == nil && len(v.IntegrityErrors) == 0
	if !v.IntegrityOK {
		return fail("SQLite integrity_check failed", &v.IntegrityErrors, err)
	}
	v.ForeignKeyErrors, err = foreignKeyCheck(ctx, tx)
	v.ForeignKeysOK = err == nil && len(v.ForeignKeyErrors) == 0
	if !v.ForeignKeysOK {
		return fail("SQLite foreign_key_check failed", &v.ForeignKeyErrors, err)
	}
	v.SchemaVersion, v.Reason, err = recordedSchemaVersion(ctx, tx)
	if err != nil {
		return fail("application schema metadata is unreadable", &v.SchemaErrors, err)
	}
	v.State = VerificationIncompatible
	if v.SchemaVersion > SchemaVersion {
		v.Reason = fmt.Sprintf("schema v%d is newer than this binary's v%d", v.SchemaVersion, SchemaVersion)
	}
	if v.Reason != "" {
		return v, nil
	}
	v.Compatible = v.SchemaVersion == SchemaVersion
	tables, issues, err := inspectSchema(ctx, tx, v.SchemaVersion)
	v.SchemaErrors = issues
	v.ApplicationSchemaOK = err == nil && len(issues) == 0
	if !v.ApplicationSchemaOK {
		return fail("required application schema is damaged", &v.SchemaErrors, err)
	}
	stale, activity, err := v.counts(ctx, tx, tables)
	if err != nil {
		return fail("required application table is unreadable", &v.SchemaErrors, err)
	}
	if !v.Compatible {
		v.Reason = fmt.Sprintf("schema v%d is recognized but this binary requires v%d. Migrate a staged copy.", v.SchemaVersion, SchemaVersion)
		return v, nil
	}
	v.RollupChecked, v.RollupStale = true, stale || activity
	v.State, v.Reason = VerificationOK, "database integrity, schema, append-only protections, and rollup agree"
	if v.RollupStale {
		what := "usage rollup"
		if activity {
			what = "activity usage counts"
		}
		if stale && activity {
			what = "usage rollup and activity usage counts"
		}
		v.State, v.Reason = VerificationRepairable, "derived "+what+" differ from history. Run aiusage once to rebuild them."
	}
	return v, nil
}

// Backup creates a complete SQLite snapshot through the driver's Online Backup
// API, verifies it, then publishes it without overwriting an existing path.
func Backup(ctx context.Context, source, destination string) (BackupResult, error) {
	return backupWithHooks(ctx, source, destination, nil, backupHooks{})
}

// BackupWithProgress calls report synchronously as the online backup advances.
func BackupWithProgress(ctx context.Context, source, destination string, report func(BackupProgress)) (BackupResult, error) {
	return backupWithHooks(ctx, source, destination, report, backupHooks{})
}

type backupHooks struct {
	copyOnline func(context.Context, string, string, func(int64)) error
	syncFile   func(string) error
}

func backupWithHooks(ctx context.Context, source, destination string, report func(BackupProgress), hooks backupHooks) (BackupResult, error) {
	if err := ctx.Err(); err != nil {
		return BackupResult{}, err
	}
	sourcePath, destinationPath, _, err := transferPaths(source, destination, false)
	if err != nil {
		return BackupResult{}, err
	}

	destinationDir := filepath.Dir(destinationPath)
	if err := os.MkdirAll(destinationDir, 0o700); err != nil {
		return BackupResult{}, fmt.Errorf("store: create backup directory %s: %w", destinationDir, err)
	}
	if same, err := resolvedPathsEqual(sourcePath, destinationPath); err != nil {
		return BackupResult{}, err
	} else if same {
		return BackupResult{}, fmt.Errorf("store: backup source and destination resolve to the same file: %s", sourcePath)
	}

	partial, err := tempPath(destinationDir, "."+filepath.Base(destinationPath)+".partial-*")
	if err != nil {
		return BackupResult{}, err
	}
	defer removeBackupPartial(partial)

	reportBackupProgress(report, BackupProgress{Phase: BackupPhaseCopying})
	if hooks.copyOnline == nil {
		hooks.copyOnline = copyOnline
	}
	if err := hooks.copyOnline(ctx, sourcePath, partial, func(batches int64) {
		reportBackupProgress(report, BackupProgress{Phase: BackupPhaseCopying, Batches: batches})
	}); err != nil {
		return BackupResult{}, fmt.Errorf("store: online backup %s: %w", sourcePath, err)
	}
	reportBackupProgress(report, BackupProgress{Phase: BackupPhaseVerifying})
	if err := makeBackupStandalone(ctx, partial); err != nil {
		return BackupResult{}, err
	}
	if err := os.Chmod(partial, 0o600); err != nil {
		return BackupResult{}, fmt.Errorf("store: restrict backup partial %s: %w", partial, err)
	}

	verification, err := Verify(ctx, partial)
	if err != nil {
		return BackupResult{}, fmt.Errorf("store: verify backup partial %s: %w", partial, err)
	}
	if verification.State == VerificationCorrupt {
		return BackupResult{}, fmt.Errorf("store: backup verification failed: %s", verification.Reason)
	}
	if err := ensureStandaloneBackup(partial); err != nil {
		return BackupResult{}, err
	}
	reportBackupProgress(report, BackupProgress{Phase: BackupPhasePublishing})
	if hooks.syncFile == nil {
		hooks.syncFile = syncFile
	}
	if err := hooks.syncFile(partial); err != nil {
		return BackupResult{}, fmt.Errorf("store: sync backup partial %s: %w", partial, err)
	}

	size, digest, err := fileIdentity(ctx, partial)
	if err != nil {
		return BackupResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return BackupResult{}, err
	}
	if err := os.Link(partial, destinationPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return BackupResult{}, fmt.Errorf("store: backup destination already exists: %s", destinationPath)
		}
		return BackupResult{}, fmt.Errorf("store: publish backup %s: %w", destinationPath, err)
	}
	if err := os.Remove(partial); err != nil {
		_ = os.Remove(destinationPath)
		return BackupResult{}, fmt.Errorf("store: remove published backup partial %s: %w", partial, err)
	}
	if err := syncDirectory(destinationDir); err != nil {
		_ = os.Remove(destinationPath)
		return BackupResult{}, fmt.Errorf("store: sync backup directory %s: %w", destinationDir, err)
	}

	verification.Path = destinationPath
	return BackupResult{Path: destinationPath, SizeBytes: size, SHA256: digest, SchemaVersion: verification.SchemaVersion,
		Compatible: verification.Compatible, State: verification.State, RowCounts: verification.RowCounts, Verification: verification}, nil
}

func reportBackupProgress(report func(BackupProgress), progress BackupProgress) {
	if report != nil {
		report(progress)
	}
}

func regularFile(path string) (string, os.FileInfo, error) {
	if path == "" {
		return "", nil, fmt.Errorf("store: empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return abs, nil, err
	}
	if !info.Mode().IsRegular() {
		return abs, nil, fmt.Errorf("store: database path is not a regular file: %s", abs)
	}
	return abs, info, nil
}

func openRecoveryReadOnly(ctx context.Context, path string) (*sql.DB, string, error) {
	abs, _, err := regularFile(path)
	if err != nil {
		return nil, abs, err
	}
	db, err := openRecovery(ctx, abs, "ro")
	return db, abs, err
}

func openRecovery(ctx context.Context, path, mode string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", databaseURI(path, mode))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	return db, nil
}

func sqliteFileURI(path string, readOnly bool) string {
	if readOnly {
		return databaseURI(path, "ro")
	}
	return databaseURI(path, "")
}

func databaseURI(path, mode string) string {
	u := sqlitePathURL(path)
	q := u.Query()
	if mode != "" {
		q.Set("mode", mode)
	}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	if mode == "ro" {
		q.Add("_pragma", "query_only(1)")
	} else {
		if mode == "" {
			q.Add("_pragma", "journal_mode(WAL)")
		}
		q.Add("_pragma", "synchronous(FULL)")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func sqlitePathURL(path string) url.URL {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return url.URL{Scheme: "file", Path: slashed}
}

func integrityCheck(ctx context.Context, db rowsQuerier) ([]string, error) {
	var failures []string
	var line string
	var seen bool
	err := scanRows(ctx, db, "PRAGMA integrity_check", nil, func() {
		seen = true
		if line != "ok" {
			failures = append(failures, line)
		}
	}, &line)
	if !seen && err == nil {
		return []string{"integrity_check returned no result"}, nil
	}
	return failures, err
}

func foreignKeyCheck(ctx context.Context, db rowsQuerier) ([]string, error) {
	var failures []string
	var table, parent string
	var rowID sql.NullString
	var id int64
	err := scanRows(ctx, db, "PRAGMA foreign_key_check", nil, func() {
		if !rowID.Valid {
			rowID.String = "without-rowid"
		}
		failures = append(failures, fmt.Sprintf("table %s row %s references %s (foreign key %d)", table, rowID.String, parent, id))
	}, &table, &rowID, &parent, &id)
	return failures, err
}

func recordedSchemaVersion(ctx context.Context, db rowQuerier) (int, string, error) {
	hasMeta, err := tableExists(ctx, db, "schema_meta")
	if err != nil {
		return 0, "", err
	}
	if !hasMeta {
		return 0, "schema metadata is absent; this is not a recognized aiusage schema", nil
	}
	var raw string
	err = db.QueryRowContext(ctx, `SELECT value FROM schema_meta WHERE key='schema_version'`).Scan(&raw)
	if err == sql.ErrNoRows {
		return 0, "schema_version is absent; this is not a recognized aiusage schema", nil
	}
	if err != nil {
		return 0, "", err
	}
	version, err := strconv.Atoi(raw)
	if err != nil || version < 1 {
		return 0, fmt.Sprintf("schema_version %q is not recognized by this binary", raw), nil
	}
	return version, "", nil
}

// Historical migrations never required the five optional usage_events indexes.
// Each row names its first and last version, required columns, guard and indexes.
type schemaSpec struct {
	first, last           int
	table, columns, guard string
	indexes               []string
}

const tokenColumns = "input_tokens output_tokens cache_creation_tokens cache_read_tokens reasoning_tokens total_tokens"

var schemaSpecs = []schemaSpec{
	{1, 9, "schema_meta", "key value", "", nil},
	{1, 2, "usage_events", strings.Join(eventColumns[:len(eventColumns)-4], " "), "events", nil},
	{3, 9, "usage_events", strings.Join(eventColumns, " "), "events", nil},
	{1, 9, "aggregate_state", "tool acc_key model session_id project observed_time_unix " + tokenColumns + " source_path raw", "", nil},
	{2, 9, "source_checkpoints", "tool source_path size_bytes mtime_ns read_offset watermark state", "", nil},
	{4, 7, "usage_rollup", "bucket_start_unix tool model project " + tokenColumns + " events cost_micro_usd unpriced_events", "", nil},
	{8, 9, "usage_rollup", "bucket_start_unix tool model project session_id provider service_tier price_class " + tokenColumns + " events cost_micro_usd unpriced_events", "", nil},
	{5, 9, "activity_events", "id dedup_key tool kind name session_id project model event_time_unix observed_time_unix usage_dedup_key message_id request_id turn_seq calls_in_turn source_path", "activity", []string{
		"idx_activity_event_time event_time_unix", "idx_activity_tool_name tool name", "idx_activity_name_time name event_time_unix",
		"idx_activity_kind_time kind event_time_unix", "idx_activity_session session_id", "idx_activity_usage_key usage_dedup_key"}},
	{6, 6, "usage_skill_context", "usage_dedup_key tool skill session_id project model event_time_unix observed_time_unix source_path", "skillctx", []string{
		"idx_skillctx_skill_time skill event_time_unix", "idx_skillctx_event_time event_time_unix", "idx_skillctx_session session_id"}},
	{7, 9, "usage_turn_context", "usage_dedup_key dimension value tool session_id project model event_time_unix observed_time_unix source_path", "turnctx", []string{
		"idx_turnctx_dim_value_time dimension value event_time_unix", "idx_turnctx_dim_time dimension event_time_unix", "idx_turnctx_session session_id"}},
	{8, 9, "activity_usage_counts", "usage_dedup_key activity_count", "", nil},
	{9, 9, "code_changes", "tool change_id session_id project known lines_added lines_removed updated_at_unix_ms observed_time_unix", "", []string{"idx_code_changes_session tool session_id project"}},
}

// NUL separates identifiers without conflating names containing spaces or commas.
func inspectSchema(ctx context.Context, db rowsQuerier, version int) (tables, failures []string, err error) {
	type object struct{ kind, table, name string }
	objects := make(map[object]string, 32)
	var k object
	var detail sql.NullString
	err = scanRows(ctx, db, `SELECT type,tbl_name,name,CASE type
 WHEN 'table' THEN (SELECT group_concat(name,char(0) ORDER BY cid) FROM pragma_table_info(m.name))
 WHEN 'index' THEN (SELECT group_concat(COALESCE(name,''),char(0) ORDER BY seqno) FROM pragma_index_info(m.name))
 ELSE sql END FROM sqlite_master m WHERE type IN ('table','index','trigger') AND sql IS NOT NULL`, nil, func() { objects[k] = detail.String }, &k.kind, &k.table, &k.name, &detail)
	if err != nil {
		return nil, nil, err
	}
	for _, sp := range schemaSpecs {
		if version < sp.first || version > sp.last {
			continue
		}
		table := sp.table
		tables = append(tables, table)
		if cols, ok := objects[object{"table", table, table}]; !ok {
			failures = append(failures, "missing table "+table)
		} else {
			have := strings.Split(cols, "\x00")
			for col := range strings.FieldsSeq(sp.columns) {
				if !slices.Contains(have, col) {
					failures = append(failures, "table "+table+" is missing column "+col)
				}
			}
		}
		for _, index := range sp.indexes {
			name, want, _ := strings.Cut(index, " ")
			cols, ok := objects[object{"index", table, name}]
			if !ok {
				failures = append(failures, "missing index "+name)
			} else if cols != strings.ReplaceAll(want, " ", "\x00") {
				failures = append(failures, fmt.Sprintf("index %s has columns (%s), want (%s)", name, strings.ReplaceAll(cols, "\x00", ", "), strings.ReplaceAll(want, " ", ", ")))
			}
		}
		if sp.guard == "" {
			continue
		}
		for _, event := range []string{"UPDATE", "DELETE"} {
			name := "trg_" + sp.guard + "_no_" + strings.ToLower(event)
			ddl, ok := objects[object{"trigger", table, name}]
			normalized := strings.ToUpper(strings.Join(strings.Fields(ddl), " "))
			if !ok {
				failures = append(failures, "missing append-only trigger "+name)
			} else if !strings.Contains(normalized, "BEFORE "+event+" ON "+strings.ToUpper(table)) || !strings.Contains(normalized, "RAISE(ABORT") || strings.Contains(normalized, " WHEN ") {
				failures = append(failures, "append-only trigger "+name+" does not enforce "+event)
			}
		}
	}
	return tables, failures, nil
}

// Table names come from schemaSpecs. Count and validate derived data together.
func (v *Verification) counts(ctx context.Context, db rowQuerier, tables []string) (bool, bool, error) {
	queries := make([]string, 0, len(tables)+2)
	counts := make([]int64, len(tables))
	dest := make([]any, 0, len(tables)+4)
	for i, table := range tables {
		queries = append(queries, "(SELECT COUNT(*) FROM "+table+")")
		dest = append(dest, &counts[i])
	}
	var mark, last, events int64
	var activity bool
	if v.Compatible {
		queries = append(queries, rollupStatusSQL, "("+activityStaleSQL+")")
		dest = append(dest, &mark, &last, &events, &activity)
	}
	if err := db.QueryRowContext(ctx, "SELECT "+strings.Join(queries, ",")).Scan(dest...); err != nil {
		return false, false, err
	}
	for i, table := range tables {
		v.RowCounts[table] = counts[i]
	}
	return max(0, mark) != last || events != v.RowCounts["usage_events"], activity, nil
}

func transferPaths(source, target string, restore bool) (string, string, os.FileInfo, error) {
	if source == "" || target == "" {
		return "", "", nil, fmt.Errorf("store: source and target paths are required")
	}
	src, info, err := regularFile(source)
	if err != nil {
		return "", "", nil, err
	}
	dst, err := filepath.Abs(target)
	if err != nil {
		return "", "", nil, err
	}
	if src == dst {
		return "", "", nil, fmt.Errorf("store: source and target are the same path: %s", src)
	}
	if existing, err := os.Stat(dst); err == nil && os.SameFile(info, existing) {
		return "", "", nil, fmt.Errorf("store: source and target resolve to the same file: %s", src)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", nil, err
	}
	if !restore {
		if _, err := os.Lstat(dst); err == nil {
			return "", "", nil, fmt.Errorf("store: backup destination already exists: %s", dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", "", nil, err
		}
	}
	return src, dst, info, nil
}

func tempPath(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path := f.Name()
	return path, errors.Join(f.Close(), os.Remove(path))
}

func resolvedPathsEqual(source, destination string) (bool, error) {
	resolvedSource, err := filepath.EvalSymlinks(source)
	if err != nil {
		return false, fmt.Errorf("store: resolve backup source %s: %w", source, err)
	}
	resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil {
		return false, fmt.Errorf("store: resolve backup destination directory %s: %w", filepath.Dir(destination), err)
	}
	resolvedDestination := filepath.Join(resolvedParent, filepath.Base(destination))
	return filepath.Clean(resolvedSource) == filepath.Clean(resolvedDestination), nil
}

type onlineConn interface {
	NewBackup(string) (*sqlite.Backup, error)
	NewRestore(string) (*sqlite.Backup, error)
}

func copyOnline(ctx context.Context, source, destination string, onBatch func(int64)) error {
	db, _, err := openRecoveryReadOnly(ctx, source)
	if err != nil {
		return err
	}
	u := sqlitePathURL(destination)
	return transferOnline(ctx, db, u.String(), false, onBatch)
}

func restoreOnline(ctx context.Context, source, target string) error {
	db, err := openRecovery(ctx, target, "rwc")
	if err != nil {
		return err
	}
	return transferOnline(ctx, db, sqliteFileURI(source, true), true, nil)
}

func transferOnline(ctx context.Context, db *sql.DB, remote string, restore bool, onBatch func(int64)) error {
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driver any) error {
		c, ok := driver.(onlineConn)
		if !ok {
			return fmt.Errorf("store: SQLite online backup unavailable")
		}
		start := c.NewBackup
		if restore {
			start = c.NewRestore
		}
		job, err := start(remote)
		if err != nil {
			return err
		}
		var batches int64
		return stepOnlineTransferWithPolicy(ctx, job, job.Finish, func() {
			batches++
			if onBatch != nil {
				onBatch(batches)
			}
		}, defaultOnlineTransferPolicy)
	})
}

type onlineStepper interface {
	Step(int32) (bool, error)
}

type onlineTransferPolicy struct {
	pagesPerStep   int32
	maxBusyRetries int
	retryDelay     time.Duration
}

var defaultOnlineTransferPolicy = onlineTransferPolicy{
	pagesPerStep:   256,
	maxBusyRetries: 200,
	retryDelay:     25 * time.Millisecond,
}

func stepOnlineTransferWithPolicy(ctx context.Context, backup onlineStepper, finish func() error, onBatch func(), policy onlineTransferPolicy) (err error) {
	defer func() {
		if finishErr := finish(); err == nil && finishErr != nil {
			err = finishErr
		}
	}()

	busyRetries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		more, stepErr := backup.Step(policy.pagesPerStep)
		if stepErr == nil {
			busyRetries = 0
			if onBatch != nil {
				onBatch()
			}
			if !more {
				return nil
			}
			continue
		}
		if !isBusySQLiteError(stepErr) || busyRetries >= policy.maxBusyRetries {
			return stepErr
		}
		busyRetries++
		timer := time.NewTimer(policy.retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// A standalone snapshot must reopen without WAL sidecars.
func makeBackupStandalone(ctx context.Context, path string) error {
	db, err := openRecovery(ctx, path, "rw")
	if err != nil {
		return err
	}
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=DELETE`).Scan(&mode); err != nil {
		db.Close()
		return fmt.Errorf("store: make backup standalone %s: %w", path, err)
	}
	if err := db.Close(); err != nil {
		return fmt.Errorf("store: close standalone backup %s: %w", path, err)
	}
	if !strings.EqualFold(mode, "delete") {
		return fmt.Errorf("store: make backup standalone %s: SQLite kept journal mode %q", path, mode)
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(sidecar); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: remove backup sidecar %s: %w", sidecar, err)
		}
	}
	return nil
}

func ensureStandaloneBackup(path string) error {
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(sidecar); err == nil {
			return fmt.Errorf("store: backup is not standalone; unexpected sidecar %s", sidecar)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: inspect backup sidecar %s: %w", sidecar, err)
		}
	}
	return nil
}

func removeBackupPartial(path string) {
	for _, candidate := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		_ = os.Remove(candidate)
	}
}

func syncFile(path string) error      { return syncPath(path, os.O_RDWR) }
func syncDirectory(path string) error { return syncPath(path, os.O_RDONLY) }

func syncPath(path string, flags int) error {
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(b)
}

func fileIdentity(ctx context.Context, path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	hash := sha256.New()
	n, err := io.CopyBuffer(hash, contextReader{ctx, f}, make([]byte, 32<<10))
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, "", fmt.Errorf("store: hash backup %s: %w", path, err)
	}
	return n, hex.EncodeToString(hash.Sum(nil)), nil
}

func sqlitePrimaryErrorCode(err error) (int, bool) {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return 0, false
	}
	return sqliteErr.Code() & 0xff, true
}

func isCorruptSQLiteError(err error) bool {
	code, ok := sqlitePrimaryErrorCode(err)
	return ok && (code == sqlite3.SQLITE_CORRUPT || code == sqlite3.SQLITE_NOTADB)
}

func isBusySQLiteError(err error) bool {
	code, ok := sqlitePrimaryErrorCode(err)
	return ok && (code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED)
}
