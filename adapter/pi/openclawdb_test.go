package pi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	openClawDBDir   = "testdata/openclaw-2026.12.21"
	openClawSession = "f687930d-ec7f-434f-bde3-2885d357bd44"
	openClawFork    = "9b45a7c4-7a0b-46db-b853-4e9cff235299"
)

var openClaw20261221Rows = []captureRow{
	{"openclaw|a36e9588-84d7-4a46-a612-56801b693cb3|58d10bc147777374b84f99ae", "2026-12-26T18:47:23.731Z", "", "deepseek-v4.1-flash:cloud", 2633, 43, 256, 2932, 0, "call_bdmwywwy"},
	{"openclaw|bd2d2a45-6e92-4fec-9a93-c3dd5f80f2c7|5e3a1bd23c3a35623c5f5555", "2026-12-26T18:47:24.734Z", "", "deepseek-v4.1-flash:cloud", 131, 2, 2816, 2949, 0, ""},
	{"openclaw|158748d1-f296-4d3b-91fb-d4d57c9e2001|431b37f217408b17763dfe73", "2026-12-26T18:50:33.516Z", "", "deepseek-v4.1-flash:cloud", 41, 38, 2944, 3023, 0, "call_jd7k71n1"},
	{"openclaw|45d602e2-87ef-4978-bd00-54eb6391bb02|2994c0e0b4c4b3926de517a5", "2026-12-26T18:50:34.834Z", "", "deepseek-v4.1-flash:cloud", 94, 123, 2944, 3161, 0, ""},
	{"openclaw|290b26df-87d2-4426-864e-26076bc7ad5a|5c66a4cba0b2ac2b11921b8b", "2026-12-26T18:50:53.475Z", "", "deepseek-v4.1-flash:cloud", 248, 289, 2944, 3481, 0, ""},
	// The compaction request.
	{"openclaw|a4208578-3650-454d-909f-4f91529f01ac|75e95b082d3b095a9b4d4fd7", "2026-12-26T18:52:26.884Z", "", "deepseek-v4.1-flash:cloud", 3090, 327, 896, 4313, 0, ""},
	// A long answer. OpenClaw stored this row as zstd.
	{"openclaw|9e321915-cfb7-46cf-bd66-9370dfa22e73|dabf5afce70e89ee430aa7cd", "2026-12-26T18:53:05.165Z", "", "deepseek-v4.1-flash:cloud", 1071, 796, 2560, 4427, 0, ""},
}

// openClawDB creates an agent database under a temporary state root and points
// discovery at it. The returned handle stays open, so new rows stay in the WAL,
// as they do while OpenClaw runs.
func openClawDB(t *testing.T) (*sql.DB, adapter.Source) {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{AgentDirEnv, OpenClawHomeEnv, OpenClawAgentDirEnv} {
		t.Setenv(key, "")
	}
	t.Setenv(OpenClawStateDirEnv, root)
	path := filepath.Join(root, "agents", "capture", "agent", agentDBName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	execSQL(t, db, "PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;")
	sources, err := NewOpenClaw().Discover(context.Background(), adapter.DiscoverConfig{Home: t.TempDir()})
	if err != nil || len(sources) != 1 || sources[0].Path != path {
		t.Fatalf("discovery = %+v, %v", sources, err)
	}
	return db, sources[0]
}

func execSQL(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func execFixture(t *testing.T, db *sql.DB, names ...string) {
	t.Helper()
	for _, name := range names {
		execSQL(t, db, string(mustReadLivePath(t, filepath.Join(openClawDBDir, name))))
	}
}

func collectDBStep(t *testing.T, src adapter.Source, cp *model.SourceCheckpoint) adapter.Observation {
	t.Helper()
	obs, err := NewOpenClaw().(Adapter).CollectIncremental(context.Background(), src, cp)
	if err != nil {
		t.Fatal(err)
	}
	return obs
}

// TestLive20261221AgentDatabase replays OpenClaw 2026.12.21: two turns, a third
// turn with a compaction, a fork, and a compressed row.
func TestLive20261221AgentDatabase(t *testing.T) {
	db, src := openClawDB(t)
	apply := openLedger(t)
	rows := openClaw20261221Rows
	execFixture(t, db, "schema.sql", "before.sql")

	first := collectDBStep(t, src, nil)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, first.Events, rows[:2])
	checkCaptureCalls(t, "openclaw", first.Activity, []string{"read"}, rows[:2])
	apply(first, 2, 1)
	if idle := collectDBStep(t, src, first.Checkpoint); len(idle.Events) != 0 || idle.Checkpoint != nil {
		t.Fatalf("unchanged database was read: %+v", idle)
	}
	apply(collectDBStep(t, src, nil), 0, 0)

	execFixture(t, db, "growth.sql")
	grown := collectDBStep(t, src, first.Checkpoint)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, grown.Events, rows[2:6])
	checkCaptureCalls(t, "openclaw", grown.Activity, []string{"read"}, rows[2:6])
	apply(grown, 4, 1)

	// The fork holds the first two turns again, with the same entry ids. The
	// parent session did not change and must not be read again.
	execFixture(t, db, "fork.sql")
	fork := collectDBStep(t, src, grown.Checkpoint)
	checkCaptureRows(t, "openclaw", openClawFork, src.Path, fork.Events, rows[:4])
	apply(fork, 0, 0)

	execFixture(t, db, "compressed.sql")
	last := collectDBStep(t, src, fork.Checkpoint)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, last.Events, rows[6:])
	apply(last, 1, 0)

	full := collectDBStep(t, src, nil)
	if len(full.Events) != 11 {
		t.Fatalf("full read = %d rows, want 7 and 4 of the fork", len(full.Events))
	}
	apply(full, 0, 0)
	for _, blob := range emitted(t, full) {
		if strings.Contains(blob, "redacted-content") {
			t.Fatal("content reached the normalized output")
		}
	}
}

// TestLive20261221ColdArchive reads a session whose content moved to a file. A
// missing file is an error that repeats, and it does not lose the session.
func TestLive20261221ColdArchive(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql", "cold.sql")
	a := NewOpenClaw().(Adapter)

	missing, err := a.CollectIncremental(context.Background(), src, nil)
	if !errors.Is(err, os.ErrNotExist) || len(missing.Events) != 0 || missing.Checkpoint == nil {
		t.Fatalf("missing archive: %d rows, %v", len(missing.Events), err)
	}
	archives, err := filepath.Glob(filepath.Join(openClawDBDir, "cold", "*.jsonl.zst"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("fixture archives = %v, %v", archives, err)
	}
	dir := filepath.Join(filepath.Dir(filepath.Dir(src.Path)), "sessions", "cold")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	liveWrite(t, filepath.Join(dir, filepath.Base(archives[0])), mustReadLivePath(t, archives[0]))

	// The database did not change, but the checkpoint kept the session open.
	obs := collectDBStep(t, src, missing.Checkpoint)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, obs.Events, openClaw20261221Rows)
	if idle := collectDBStep(t, src, obs.Checkpoint); len(idle.Events) != 0 || idle.Checkpoint != nil {
		t.Fatalf("cold session was read again: %+v", idle)
	}
	if sources, err := a.Discover(context.Background(), adapter.DiscoverConfig{}); err != nil || len(sources) != 1 {
		t.Fatalf("the archive became a source: %+v, %v", sources, err)
	}
}

// insertEvents adds constructed entries to one session.
func insertEvents(t *testing.T, db *sql.DB, session string, seq int, events ...string) {
	t.Helper()
	for i, e := range events {
		if _, err := db.Exec(`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES(?,?,?,0)`, session, seq+i, e); err != nil {
			t.Fatal(err)
		}
	}
}

const headerRow = `{"type":"session","version":4,"id":"S","timestamp":"2026-12-26T00:00:00.000Z","cwd":"/p"}`

// answer builds an assistant entry. extra adds fields to the entry or the usage.
func answer(id string, ms int, entryExtra, usageExtra string) string {
	return fmt.Sprintf(`{"type":"message","id":%q%s,"timestamp":"2026-12-26T00:00:0%d.000Z","message":{"role":"assistant","provider":"p","model":"m","timestamp":%d,`+
		`"content":[{"type":"toolCall","id":"call-%d","name":"exec"}],"usage":{"input":100,"output":10,"cacheRead":0,"cacheWrite":0,"totalTokens":110%s,"cost":{"total":0}}}}`,
		id, entryExtra, ms%10, ms, ms, usageExtra)
}

// TestOpenClawRewriteCopiesCountOnce: a rewrite appends the rest of the branch
// again under new entry ids. The writer marks the copies since 2026.11. The
// older form has no mark and shows only the old response time.
func TestOpenClawRewriteCopiesCountOnce(t *testing.T) {
	for name, mark := range map[string]string{"marked": `,"supersedesEntryId":"a1"`, "unmarked": ""} {
		t.Run(name, func(t *testing.T) {
			db, src := openClawDB(t)
			apply := openLedger(t)
			execFixture(t, db, "schema.sql")
			insertEvents(t, db, "S", 0, headerRow, answer("a1", 1001, "", ""), answer("a2", 1002, "", ""))
			first := collectDBStep(t, src, nil)
			apply(first, 2, 2)
			insertEvents(t, db, "S", 3, answer("b1", 1001, mark, ""), answer("b2", 1002, strings.ReplaceAll(mark, "a1", "a2"), ""), answer("a3", 1003, "", ""))
			tail := collectDBStep(t, src, first.Checkpoint)
			apply(tail, 1, 1)
			apply(collectDBStep(t, src, nil), 0, 0)
			insertEvents(t, db, "S", 6, answer("a4", 1004, "", ""))
			if next := collectDBStep(t, src, tail.Checkpoint); len(next.Events) != 1 {
				t.Fatalf("rows after the copies = %d, want only the new one", len(next.Events))
			}
		})
	}
}

// TestOpenClawUnreportedUsageIsNotCounted: OpenClaw fills these counters with
// its own estimates and does not count them. The tool call is still real.
func TestOpenClawUnreportedUsageIsNotCounted(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql")
	insertEvents(t, db, "S", 0, headerRow, answer("a1", 1001, "", `,"usageReport":{"state":"unavailable"}`),
		`{"type":"message","id":"n1","timestamp":"2026-12-26T00:00:02.000Z","message":{"role":"custom","customType":"openclaw.nested-tool.v1","content":"",`+
			`"details":{"runId":"r1","toolCallId":"c1","toolName":"read","input":{"path":"`+secret+`"}}}}`)
	obs := collectDBStep(t, src, nil)
	if len(obs.Events) != 0 || len(obs.Activity) != 2 {
		t.Fatalf("usage = %d, calls = %d, want 0 and 2", len(obs.Events), len(obs.Activity))
	}
	if obs.Activity[0].Name != "exec" || obs.Activity[0].UsageDedupKey != "" || obs.Activity[1].Name != "read" ||
		obs.Activity[1].DedupKey != "openclaw|call|r1/c1" || obs.Activity[1].UsageDedupKey != "" {
		t.Errorf("calls = %+v", obs.Activity)
	}
	for _, blob := range emitted(t, obs) {
		if strings.Contains(blob, secret) {
			t.Fatal("tool input reached the output")
		}
	}
}

// TestOpenClawImportedFileKeepsItsKeys: `openclaw doctor` copies the entries of
// an old JSONL transcript to the database. They must not count again.
func TestOpenClawImportedFileKeepsItsKeys(t *testing.T) {
	db, src := openClawDB(t)
	apply := openLedger(t)
	path := filepath.Join(t.TempDir(), "old.jsonl")
	body := liveRead(t, "openclaw-after.jsonl")
	liveWrite(t, path, body)
	old := collectDBStep(t, adapter.Source{Tool: model.ToolOpenClaw, Path: path}, nil)
	apply(old, 4, 2)
	execFixture(t, db, "schema.sql")
	insertEvents(t, db, "S", 0, strings.Split(strings.TrimSpace(string(body)), "\n")...)
	imported := collectDBStep(t, src, nil)
	if len(imported.Events) != 4 {
		t.Fatalf("imported rows = %d, want 4", len(imported.Events))
	}
	apply(imported, 0, 0)
}

// TestOpenClawFirstDatabaseSchema: 2026.8.1 has only the plain text column, and
// the versions before it have the same file without transcripts.
func TestOpenClawFirstDatabaseSchema(t *testing.T) {
	db, src := openClawDB(t)
	execSQL(t, db, `CREATE TABLE auth_profile_store (id TEXT)`)
	empty := collectDBStep(t, src, nil)
	if len(empty.Events) != 0 || empty.Checkpoint == nil {
		t.Fatalf("database without transcripts: %+v", empty)
	}
	execSQL(t, db, `CREATE TABLE transcript_events (session_id TEXT NOT NULL, seq INTEGER NOT NULL, event_json TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY (session_id, seq)) STRICT`)
	insertEvents(t, db, "S", 0, headerRow, answer("a1", 1001, "", ""))
	if obs := collectDBStep(t, src, empty.Checkpoint); len(obs.Events) != 1 {
		t.Fatalf("usage = %d, want 1", len(obs.Events))
	}
}

// TestOpenClawDatabaseFaultsStayVisible: a fault in one session does not stop
// the others, and the next pass reads the session again.
func TestOpenClawDatabaseFaultsStayVisible(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql")
	insertEvents(t, db, "S", 0, headerRow, `{"type":"message","id":"x","timestamp":"2026-12-26T00:00:01.000Z","message":{"role":"assistant"}}`, answer("a1", 1002, "", ""))
	insertEvents(t, db, "T", 0, strings.Replace(headerRow, `"S"`, `"T"`, 1), answer("t1", 1003, "", ""))
	a := NewOpenClaw().(Adapter)
	obs, err := a.CollectIncremental(context.Background(), src, nil)
	if !errors.Is(err, adapter.ErrSourceFormat) || len(obs.Events) != 1 || obs.Events[0].SessionID != "T" || obs.Checkpoint == nil {
		t.Fatalf("usage = %d, %v", len(obs.Events), err)
	}
	var state dbCkpt
	if err := json.Unmarshal([]byte(obs.Checkpoint.State), &state); err != nil || len(state.Sessions) != 1 {
		t.Fatalf("checkpoint sessions = %+v, %v", state.Sessions, err)
	}
	if again, err := a.CollectIncremental(context.Background(), src, obs.Checkpoint); err == nil || len(again.Events) != 0 {
		t.Fatalf("the fault became silent: %d, %v", len(again.Events), err)
	}
	execSQL(t, db, `DELETE FROM transcript_events WHERE session_id = 'S' AND seq = 1`)
	if fixed := collectDBStep(t, src, obs.Checkpoint); len(fixed.Events) != 1 || fixed.Events[0].SessionID != "S" {
		t.Fatalf("repaired session: %+v", fixed.Events)
	}

	execSQL(t, db, `ALTER TABLE transcript_events RENAME COLUMN event_json TO body_json`)
	if _, err := a.CollectIncremental(context.Background(), src, nil); !errors.Is(err, adapter.ErrSourceFormat) {
		t.Fatalf("renamed column: %v", err)
	}
}

// coldFixture returns the path where OpenClaw keeps the archive of the capture,
// and the bytes of the archive.
func coldFixture(t *testing.T, src adapter.Source) (string, []byte) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(openClawDBDir, "cold", "*.jsonl.zst"))
	if err != nil || len(files) != 1 {
		t.Fatalf("fixture archives = %v, %v", files, err)
	}
	dir := filepath.Join(filepath.Dir(filepath.Dir(src.Path)), "sessions", "cold")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, filepath.Base(files[0])), mustReadLivePath(t, files[0])
}

func unzip(t *testing.T, b []byte) []byte {
	t.Helper()
	raw, err := eventDecoder.DecodeAll(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func zip(t *testing.T, raw []byte) (packed []byte, hash string) {
	t.Helper()
	w, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	packed = w.EncodeAll(raw, nil)
	sum := sha256.Sum256(packed)
	return packed, hex.EncodeToString(sum[:])
}

// TestOpenClawArchiveWithoutRows: 2026.9.5 to 2026.11.9 delete the rows of an
// archived session. Then only the archive table names the session.
func TestOpenClawArchiveWithoutRows(t *testing.T) {
	db, src := openClawDB(t)
	apply := openLedger(t)
	execFixture(t, db, "schema.sql", "before.sql")
	live := collectDBStep(t, src, nil)
	apply(live, 2, 1)

	path, archive := coldFixture(t, src)
	liveWrite(t, path, archive)
	execSQL(t, db, "DELETE FROM transcript_events; DELETE FROM transcript_rewrite_watermarks;")
	execFixture(t, db, "cold.sql")
	execSQL(t, db, "DELETE FROM transcript_events")
	full := collectDBStep(t, src, nil)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, full.Events, openClaw20261221Rows)

	// The session grew after the last read and before the archive step.
	tail := collectDBStep(t, src, live.Checkpoint)
	apply(tail, 5, 1)
	if idle := collectDBStep(t, src, tail.Checkpoint); len(idle.Events) != 0 {
		t.Fatalf("archived session was read again: %d", len(idle.Events))
	}
}

// TestOpenClawDamagedArchiveIsReadAgain: the reader accepts an archive only with
// the registered size, hash, number of entries and last entry.
func TestOpenClawDamagedArchiveIsReadAgain(t *testing.T) {
	rename := func(raw []byte) []byte {
		return bytes.Replace(raw, []byte(`"kind":"event","row":{"seq":8,`), []byte(`"kind":"other","row":{"seq":8,`), 1)
	}
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("registered=%t", registered), func(t *testing.T) {
			db, src := openClawDB(t)
			execFixture(t, db, "schema.sql", "cold.sql")
			path, archive := coldFixture(t, src)
			damaged, hash := zip(t, rename(unzip(t, archive)))
			if bytes.Equal(unzip(t, damaged), unzip(t, archive)) {
				t.Fatal("the archive did not change")
			}
			liveWrite(t, path, damaged)
			if registered {
				// The hash agrees, but one record has an unknown kind.
				if _, err := db.Exec(`UPDATE session_transcript_cold_archives SET archive_sha256 = ?, archive_bytes = ?`, hash, len(damaged)); err != nil {
					t.Fatal(err)
				}
			}
			obs, err := NewOpenClaw().Collect(context.Background(), src)
			if err == nil || obs.Checkpoint == nil {
				t.Fatalf("damaged archive accepted with %d rows", len(obs.Events))
			}
			if !registered && len(obs.Events) != 0 {
				t.Fatalf("rows from an archive with a wrong hash: %d", len(obs.Events))
			}
			if registered {
				return
			}
			liveWrite(t, path, archive)
			if next := collectDBStep(t, src, obs.Checkpoint); len(next.Events) != 7 {
				t.Fatalf("repaired archive = %d rows, want 7", len(next.Events))
			}
		})
	}
}

// TestOpenClawDividedArchive reads an archive in two chunks: one in a file and
// one in the database. The parent row has only the totals.
func TestOpenClawDividedArchive(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql", "cold.sql")
	execSQL(t, db, "DELETE FROM transcript_events")
	path, archive := coldFixture(t, src)
	lines := bytes.SplitAfter(unzip(t, archive), []byte("\n"))
	cut := 0
	for i, l := range lines {
		if bytes.HasPrefix(l, []byte(`{"kind":"event","row":{"seq":13,`)) {
			cut = i
		}
	}
	if cut == 0 {
		t.Fatal("entry 13 is not in the archive")
	}
	first, firstHash := zip(t, bytes.Join(lines[:cut], nil))
	second, secondHash := zip(t, bytes.Join(lines[cut:], nil))
	name := firstHash + ".jsonl.zst"
	liveWrite(t, filepath.Join(filepath.Dir(path), name), first)
	insert := `INSERT INTO session_transcript_cold_archive_chunks(session_id, chunk_index, archive_name, archive_sha256,
		first_seq, last_seq, event_count, raw_bytes, archive_bytes, archive_blob) VALUES(?,?,?,?,?,?,?,0,?,?)`
	if _, err := db.Exec(insert, openClawSession, 0, name, firstHash, 0, 12, 13, len(first), nil); err != nil {
		t.Fatal(err)
	}
	if obs, err := NewOpenClaw().Collect(context.Background(), src); !errors.Is(err, adapter.ErrSourceFormat) || len(obs.Events) != 0 {
		t.Fatalf("missing chunk: %d rows, %v", len(obs.Events), err)
	}
	if _, err := db.Exec(insert, openClawSession, 1, secondHash+".jsonl.zst", secondHash, 13, 26, 14, len(second), second); err != nil {
		t.Fatal(err)
	}
	obs := collectDBStep(t, src, nil)
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, obs.Events, openClaw20261221Rows)
}

// TestOpenClawDamagedRowDoesNotHideLaterRows: row 25 has no usage, and row 26 is
// a complete response.
func TestOpenClawDamagedRowDoesNotHideLaterRows(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql", "before.sql", "growth.sql", "compressed.sql")
	execSQL(t, db, "UPDATE transcript_events SET event_json = NULL, event_zstd = x'01' WHERE seq = 25")
	obs, err := NewOpenClaw().Collect(context.Background(), src)
	if !errors.Is(err, adapter.ErrSourceFormat) {
		t.Fatalf("damaged row: %v", err)
	}
	checkCaptureRows(t, "openclaw", openClawSession, src.Path, obs.Events, openClaw20261221Rows)
	// The fault stays visible until the row is good again.
	if _, err := NewOpenClaw().(Adapter).CollectIncremental(context.Background(), src, obs.Checkpoint); err == nil {
		t.Fatal("the fault became silent")
	}
}

// TestOpenClawForkOfCopyCountsOnce: a fork takes the visible branch. After a
// rewrite this is the copy, and the original stays only in the parent.
func TestOpenClawForkOfCopyCountsOnce(t *testing.T) {
	for name, mark := range map[string]string{"unmarked": "", "marked": `,"supersedesEntryId":"a"`} {
		// The fork comes before or after its parent in the order of the read.
		for _, fork := range []string{"A", "T"} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/restart=%t", name, fork, restart), func(t *testing.T) {
					db, src := openClawDB(t)
					apply := openLedger(t)
					execFixture(t, db, "schema.sql")
					copied := answer("b", 1001, `,"appendMode":"side"`+mark, "")
					insertEvents(t, db, "S", 0, headerRow, answer("a", 1001, "", ""), copied)
					var cp *model.SourceCheckpoint
					want := 2
					if restart {
						first := collectDBStep(t, src, nil)
						if len(first.Events) != 1 || !strings.HasPrefix(first.Events[0].DedupKey, "openclaw|a|") {
							t.Fatalf("original = %+v", first.Events)
						}
						apply(first, 1, 1)
						cp, want = first.Checkpoint, 1
					}
					header := strings.Replace(headerRow, `"S"`, fmt.Sprintf(`%q,"parentSession":"S"`, fork), 1)
					insertEvents(t, db, fork, 0, header, copied, answer("c", 1002, "", ""))
					next := collectDBStep(t, src, cp)
					apply(next, want, want)
					for _, c := range next.Activity {
						if strings.HasPrefix(c.UsageDedupKey, "openclaw|b|") {
							t.Errorf("call names the usage of the copy: %+v", c)
						}
					}
					// A later read of the fork alone still knows the copy.
					insertEvents(t, db, fork, 3, answer("d", 1003, "", ""))
					execSQL(t, db, `INSERT INTO transcript_rewrite_watermarks VALUES('`+fork+`','new',0)`)
					apply(collectDBStep(t, src, next.Checkpoint), 1, 1)
				})
			}
		}
	}
}
