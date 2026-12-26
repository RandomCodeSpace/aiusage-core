package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

const (
	forkRevertFixture = "testdata/live-1.19.6-fork-revert.sql"
	forkStage         = "fork of the session and one prompt in the fork"
	revertStage       = "revert of that prompt and a new prompt in the fork"
	upgradeStage      = "2.6.7: migration and one prompt in the fork"
)

// 1.19.6 copied six messages into the fork: two prompts and four answers with
// 31300 tokens and two tool calls. Only the answer to the prompt in the fork is
// new usage. The sub-agent session has a parent and counts. After the revert,
// the new answer has the rowid of the deleted one. 2.6.7 then copies all 1.x
// messages, also the fork copies, into session_message.
func TestLiveWriter1196ForkAndRevert(t *testing.T) {
	const (
		source = "ses_d4c24ae3dffeL1cVS8C3nBFmGF"
		child  = "ses_d4c24895cffemPtKfebIwGe3G4"
		fork   = "ses_d4c247ca6ffewfQfOHoT7WYVXP"
	)
	usage := []liveUsage{
		{"msg_2b3db54b0001iP6PyATZFcwI7E", source, 1798313825456, 5647, 164, 0, 1920, 7731},
		{"msg_2b3db5e14001lsu1ivqFU3OGL0", source, 1798313827860, 194, 3, 0, 7552, 7749},
		{"msg_2b3db7090001oesoip5qDRNH5K", source, 1798313832592, 97, 107, 0, 7680, 7884},
		{"msg_2b3db76b8001RLtO8U4wFo0kF2", child, 1798313834168, 3375, 3, 0, 0, 3378},
		{"msg_2b3db7967001fHLMxrESAIN34x", source, 1798313834855, 253, 3, 0, 7680, 7936},
	}
	calls := []liveCall{
		{"msg_2b3db54b0001iP6PyATZFcwI7E", "opencode|part|prt_2b3db5d7f001yPYyBY5Cr884CQ", "write"},
		{"msg_2b3db7090001oesoip5qDRNH5K", "opencode|part|prt_2b3db769a001UvKqe5DM7ouuLO", "task"},
	}
	src, _ := replayLive(t, forkRevertFixture, []liveStage{
		{usage: usage, calls: calls},
		{marker: forkStage, usage: []liveUsage{
			{"msg_2b3db85a3001XOlUDY7viG8Rfb", fork, 1798313837987, 6594, 3, 0, 1730, 8327},
		}},
		// The revert starts one full read. The ledger knows the first five records.
		{marker: revertStage, usage: append(usage[:5:5],
			liveUsage{"msg_2b3dbc0b8001ohcijYPEZjPrkX", fork, 1798313853112, 132, 3, 0, 8192, 8327},
		), calls: calls, knownUsage: 5, knownCalls: 2},
		{marker: upgradeStage, usage: []liveUsage{
			{"msg_2b3dbd26a001879qnVyXABbCJh", fork, 1798313857649, 6565, 5, 0, 288, 6858},
		}},
	})

	// The fork also copied the line counts of the first prompt.
	known := map[string]int64{}
	copySeen := false
	for _, c := range incremental(t, src, nil).CodeChanges {
		if c.Known {
			known[c.ChangeID] = c.LinesAdded
		} else if c.ChangeID == "msg_2b3db83620011c1hMFE7glrbMl" {
			copySeen = c.LinesAdded == 0 && c.LinesRemoved == 0
		}
	}
	if !reflect.DeepEqual(known, map[string]int64{"msg_2b3db5209001ZGLhyi7xhHE9G3": 2}) || !copySeen {
		t.Fatalf("known line counts = %v, copy emitted as unknown = %v", known, copySeen)
	}
}

// Checkpoints from before this change have no row id for the watermark. The
// first pass must find the answer after the revert, whether the old version
// ran only before the revert or also after it, when its file gate is current.
func TestOldCheckpointFindsAnswerAfterRevert(t *testing.T) {
	for _, ranAfterRevert := range []bool{false, true} {
		raw, err := os.ReadFile(forkRevertFixture)
		if err != nil {
			t.Fatal(err)
		}
		before, rest, ok1 := strings.Cut(string(raw), "-- "+revertStage+"\n")
		revert, _, ok2 := strings.Cut(rest, "-- "+upgradeStage+"\n")
		if !ok1 || !ok2 {
			t.Fatal("fixture stages are missing")
		}
		path := filepath.Join(t.TempDir(), "opencode.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		src := adapter.Source{Tool: model.ToolOpenCode, Path: path, Meta: map[string]string{"kind": kindDB}}
		ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ledger.Close() })

		execSource(t, db, before)
		first := incremental(t, src, nil)
		applyObservation(t, ledger, first, 6, 2)
		execSource(t, db, revert)
		var state dbState
		if err := json.Unmarshal([]byte(first.Checkpoint.State), &state); err != nil || state.ID == "" || first.Checkpoint.Watermark != 16 {
			t.Fatalf("checkpoint = %+v, %v", first.Checkpoint, err)
		}
		state.ID = ""
		if ranAfterRevert {
			files, err := statDBFiles(path)
			if err != nil {
				t.Fatal(err)
			}
			state.Files = &files
		}
		old := *first.Checkpoint
		encoded, _ := json.Marshal(state)
		old.State = string(encoded)

		found := incremental(t, src, &old)
		applyObservation(t, ledger, found, 1, 0)
		if idle := incremental(t, src, found.Checkpoint); len(idle.Events) != 0 || idle.Checkpoint != nil {
			t.Fatalf("the full read repeats: %+v", idle)
		}
	}
}

// 1.1.65 forks its JSON tree in the same way. The two copies have 22556 tokens.
// Written by the official 1.1.65 release (executable hash in
// testdata/live-json-1.1.65/README.md) on 2026-12-26T19:37:58Z in temporary
// folders. Text and parts are removed, and paths are replaced.
func TestLiveWriter1165JSONForkCopies(t *testing.T) {
	src := adapter.Source{Tool: model.ToolOpenCode, Path: "testdata/live-json-1.1.65-fork/message", Meta: map[string]string{"kind": kindJSON}}
	const (
		source = "ses_d4c23cd83ffeEf6CR81WRJlwl7"
		fork   = "ses_d4c23b2b4ffeOYh8w3UPZBak5v"
	)
	var got []liveUsage
	for _, e := range incremental(t, src, nil).Events {
		got = append(got, liveUsage{e.MessageID, e.SessionID, e.EventTime.UnixMilli(),
			e.InputTokens, e.OutputTokens, e.ReasoningTokens, e.CacheReadTokens, e.TotalTokens})
	}
	want := []liveUsage{
		{"msg_2b3dc55eb001l12O74RBmEVZkw", fork, 1798313891307, 89, 3, 0, 11264, 11356},
		{"msg_2b3dc334d001yrWr6LCM2jgdzi", source, 1798313882445, 11096, 117, 0, 0, 11213},
		{"msg_2b3dc3a69001kduZ41CJJxTwlF", source, 1798313884265, 332, 3, 0, 11008, 11343},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage:\n got %+v\nwant %+v", got, want)
	}
}

// Constructed cases of the fork rule in the 1.x table. The source session of
// the copies is not in the database; the copies still do not count.
func TestForkCopiesNeverCount(t *testing.T) {
	db, src := modernDB(t)
	execSource(t, db, `CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, time_created INTEGER)`)
	execSource(t, db, `INSERT INTO session VALUES ('agent', 'gone', '/workspace/project', 1730000000000), ('fork', NULL, '/workspace/project', 1730000000001)`)
	addModernMessage(t, db, 1, "agent-answer", "agent", modernData("assistant", 1, 5))
	addModernMessage(t, db, 2, "copy", "fork", modernData("assistant", 1, 7))
	addModernMessage(t, db, 3, "open-copy", "fork", modernData("assistant", 0, 7))
	addModernMessage(t, db, 4, "zero-copy", "fork", modernData("assistant", 1, 0))
	addModernMessage(t, db, 5, "no-session", "missing", modernData("assistant", 1, 9))
	addModernPart(t, db, "copied-call", "copy")
	addModernPart(t, db, "zero-copied-call", "zero-copy")
	addModernPart(t, db, "real-call", "agent-answer")
	obs := incremental(t, src, nil)
	if got := totals(obs); !reflect.DeepEqual(got, map[string]int64{"agent-answer": 5, "no-session": 9}) {
		t.Fatalf("usage = %v", got)
	}
	if len(obs.Activity) != 1 || obs.Activity[0].DedupKey != "opencode|part|real-call" {
		t.Fatalf("activity = %+v", obs.Activity)
	}
	wantPending(t, obs.Checkpoint, 5)
}

// 2.x can settle a copy that was still open in the 1.x table. The completed row
// is then only in session_message, and fork_session_id is empty.
func TestV2DoesNotReturnOpenForkCopyOfV1(t *testing.T) {
	db, src := v2DB(t)
	execSource(t, db, `UPDATE session_v2 SET time_created = 50`)
	execSource(t, db, `CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, time_created INTEGER)`)
	execSource(t, db, `INSERT INTO session VALUES ('s', '/workspace/project', 50)`)
	execSource(t, db, `CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`)
	execSource(t, db, `CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, time_created INTEGER, data TEXT)`)
	execSource(t, db, `INSERT INTO message VALUES ('copy', 's', 10, 10, ?)`, modernData("assistant", 0, 99))
	for id, created := range map[string]int64{"copy": 10, "own": 50} {
		execSource(t, db, `INSERT INTO session_message VALUES (?, 's', 'assistant', ?,
			'{"time":{"created":50,"completed":60},"model":{"id":"x","providerID":"p"},"tokens":{"input":99,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}')`, id, created)
	}
	if got := totals(incremental(t, src, nil)); !reflect.DeepEqual(got, map[string]int64{"own": 99}) {
		t.Fatalf("usage = %v", got)
	}
}

// The old version stored a checkpoint, then a revert gave the rowid of an answer
// to a new one, and then 2.x migrated the database. The 1.x row wins over its
// 2.x copy, so the old checkpoint must not hide the 1.x row.
func TestOldCheckpointFindsReplacedAnswerAfterMigration(t *testing.T) {
	for _, version := range []string{"before 2.x support", "with 2.x support"} {
		t.Run(version, func(t *testing.T) {
			db, src := modernDB(t)
			addModernMessage(t, db, 1, "old", "s", modernData("assistant", 1, 3))
			cp := incremental(t, src, nil).Checkpoint
			cp.State = `{"version":1}`
			execSource(t, db, `DELETE FROM message`)
			addModernMessage(t, db, 1, "new", "s", modernData("assistant", 1, 7))
			execSource(t, db, `CREATE TABLE session_v2 (id TEXT PRIMARY KEY, fork_session_id TEXT, directory TEXT, time_created INTEGER)`)
			execSource(t, db, `CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`)
			execSource(t, db, `INSERT INTO session_v2 VALUES ('s', NULL, '/workspace/project', 1)`)
			execSource(t, db, `INSERT INTO session_message VALUES ('new', 's', 'assistant', 1730000000000,
				'{"time":{"created":1730000000000,"completed":1},"model":{"id":"gpt-5"},"tokens":{"input":7}}')`)
			if version == "with 2.x support" {
				// The file gate is current and the 2.x cursor covers all rows.
				files, err := statDBFiles(src.Path)
				if err != nil {
					t.Fatal(err)
				}
				state, _ := json.Marshal(dbState{Version: 1, Files: &files, V2: &v2Cursor{RowID: 1, ID: "new"}})
				cp.State = string(state)
			}
			got := incremental(t, src, cp)
			if want := map[string]int64{"new": 7}; len(got.Events) != 1 || !reflect.DeepEqual(totals(got), want) {
				t.Fatalf("old checkpoint: usage = %+v, want %v", got.Events, want)
			}
			if again := incremental(t, src, got.Checkpoint); len(again.Events) != 0 {
				t.Fatalf("the full read repeats: %+v", again.Events)
			}
		})
	}
}

// The clock can step back between the start of a session and an answer. Only a
// message that came from 1.x is compared by time in the 2.x tables.
func TestV2AnswerOlderThanItsSessionCounts(t *testing.T) {
	for _, upgraded := range []bool{false, true} {
		db, src := v2DB(t)
		execSource(t, db, `UPDATE session_v2 SET time_created = 11`)
		execSource(t, db, `INSERT INTO session_message VALUES ('own', 's', 'assistant', 10, ?)`, goodV2)
		if upgraded {
			execSource(t, db, `CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`)
			execSource(t, db, `INSERT INTO message VALUES ('other', 's', 10, 10, ?)`, modernData("user", 0, 0))
		}
		if got := totals(incremental(t, src, nil)); !reflect.DeepEqual(got, map[string]int64{"own": 7}) {
			t.Fatalf("upgraded %v: usage = %v", upgraded, got)
		}
	}
}

// SQLite accepts text in an INTEGER column, and a number is less than a text. A
// damaged session time must not make each message a copy.
func TestDamagedSessionTimeIsNotAForkCopy(t *testing.T) {
	for _, created := range []any{"bad", nil, 0, -1} {
		db, src := modernDB(t)
		execSource(t, db, `CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, time_created INTEGER)`)
		execSource(t, db, `INSERT INTO session VALUES ('s', '/workspace/project', ?)`, created)
		addModernMessage(t, db, 1, "answer", "s", modernData("assistant", 1, 5))
		addModernMessage(t, db, 2, "open", "s", modernData("assistant", 0, 0))
		addModernMessage(t, db, 3, "prompt", "s", `{"role":"user","summary":{"diffs":[{"additions":2,"deletions":1}]}}`)
		execSource(t, db, `CREATE TABLE session_v2 (id TEXT PRIMARY KEY, fork_session_id TEXT, directory TEXT, time_created INTEGER)`)
		execSource(t, db, `CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`)
		execSource(t, db, `INSERT INTO session_v2 VALUES ('s', NULL, '/workspace/project', ?1), ('fork', 's', '/workspace/project', ?1)`, created)
		execSource(t, db, `INSERT INTO session_message VALUES ('open', 's', 'assistant', 10, ?1), ('msg_own', 'fork', 'assistant', 10, ?1)`, goodV2)
		obs := incremental(t, src, nil)
		if got := totals(obs); !reflect.DeepEqual(got, map[string]int64{"answer": 5, "open": 7, "msg_own": 7}) {
			t.Fatalf("session time %v: usage = %v", created, got)
		}
		if len(obs.CodeChanges) != 1 || !obs.CodeChanges[0].Known || obs.CodeChanges[0].LinesAdded != 2 {
			t.Fatalf("session time %v: line counts = %+v", created, obs.CodeChanges)
		}
	}
}

// A checkpoint without a row id starts one full read. A damaged row that the old
// version passed must not hide the valid rows after it.
func TestFullReadContinuesAfterDamagedRow(t *testing.T) {
	good := modernData("assistant", 1, 5)
	for name, damage := range map[string]string{
		"JSON":      `UPDATE message SET data='{' WHERE id='b'`,
		"role":      `UPDATE message SET data='{}' WHERE id='b'`,
		"tokens":    `UPDATE message SET data='{"role":"assistant","time":{"completed":1},"tokens":"bad"}' WHERE id='b'`,
		"part JSON": `UPDATE part SET data='{' WHERE id='b'`,
		"part time": `UPDATE part SET time_created='bad' WHERE id='b'`,
	} {
		t.Run(name, func(t *testing.T) {
			db, src := modernDB(t)
			execSource(t, db, `CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT)`)
			execSource(t, db, `INSERT INTO session VALUES ('s', '/workspace/project')`)
			for i, id := range []string{"a", "b"} {
				addModernMessage(t, db, int64(i+1), id, "s", good)
				addModernPart(t, db, id, id)
			}
			cp := incremental(t, src, nil).Checkpoint
			cp.State = `{"version":1}`
			execSource(t, db, damage)
			addModernMessage(t, db, 3, "new", "s", good)
			addModernPart(t, db, "new", "new")
			addModernMessage(t, db, 4, "prompt", "s", `{"role":"user","summary":{"diffs":[{"additions":2,"deletions":1}]}}`)
			obs, err := (Adapter{}).CollectIncremental(context.Background(), src, cp)
			if err == nil || obs.Checkpoint != nil {
				t.Fatalf("damaged row: checkpoint %+v, error %v", obs.Checkpoint, err)
			}
			want := map[string]int64{"a": 5, "new": 5}
			if strings.HasPrefix(name, "part") {
				want["b"] = 5
			}
			if got := totals(obs); !reflect.DeepEqual(got, want) || len(obs.Activity) != 2 {
				t.Fatalf("valid neighbors = %v with %d calls, want %v", got, len(obs.Activity), want)
			}
			if len(obs.CodeChanges) != 1 || !obs.CodeChanges[0].Known {
				t.Fatalf("line counts = %+v", obs.CodeChanges)
			}
			execSource(t, db, `UPDATE message SET data=? WHERE id='b'`, good)
			execSource(t, db, `UPDATE part SET data=?, time_created=1730000000000`, toolPartData("read"))
			if repaired := incremental(t, src, cp); len(repaired.Events) != 3 || len(repaired.Activity) != 3 || repaired.Checkpoint == nil {
				t.Fatalf("after the repair = %+v", repaired)
			}
		})
	}
}

// The session file shows which messages are fork copies. While it is damaged,
// the messages of the session wait. Without a file they count.
func TestJSONDamagedSessionFileHoldsItsMessages(t *testing.T) {
	const source, usage, withCopies = 22556, 33912, 56468
	for name, test := range map[string]struct {
		damage func(t *testing.T, file string) error
		want   int64
		failed bool
	}{
		"broken JSON": {func(_ *testing.T, file string) error { return os.WriteFile(file, []byte("{"), 0o600) }, source, true},
		"no time":     {func(_ *testing.T, file string) error { return os.WriteFile(file, []byte("{}"), 0o600) }, source, true},
		"no access":   {func(t *testing.T, file string) error { return denyAccess(t, file) }, source, true},
		"no access to the folder": {func(t *testing.T, file string) error { return denyAccess(t, filepath.Dir(file)) },
			0, true},
		"no file": {func(_ *testing.T, file string) error { return os.Remove(file) }, withCopies, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.CopyFS(root, os.DirFS("testdata/live-json-1.1.65-fork")); err != nil {
				t.Fatal(err)
			}
			src := adapter.Source{Tool: model.ToolOpenCode, Path: filepath.Join(root, "message"), Meta: map[string]string{"kind": kindJSON}}
			sum := func() (total int64, err error) {
				obs, err := (Adapter{}).CollectIncremental(context.Background(), src, nil)
				for _, e := range obs.Events {
					total += e.TotalTokens
				}
				return total, err
			}
			if got, err := sum(); got != usage || err != nil {
				t.Fatalf("before the damage: %d tokens, %v", got, err)
			}
			if err := test.damage(t, filepath.Join(root, "session", "global", "ses_d4c23b2b4ffeOYh8w3UPZBak5v.json")); err != nil {
				t.Fatal(err)
			}
			if got, err := sum(); got != test.want || (err != nil) != test.failed {
				t.Fatalf("%d tokens, error %v; want %d", got, err, test.want)
			}
		})
	}
}

func denyAccess(t *testing.T, path string) error {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		return err
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
	if _, err := os.Open(path); err == nil {
		t.Skip("this user can read every file")
	}
	return nil
}

// publishContext runs publish at one of the checks that a walk makes for each file.
type publishContext struct {
	context.Context
	checks  int
	publish func()
}

func (c *publishContext) Err() error {
	if c.checks--; c.checks == 0 {
		c.publish()
	}
	return c.Context.Err()
}

// OpenCode writes the session of a fork and then the copied messages. A fork that
// appears during a pass gives no copy, at whichever file the pass is.
func TestJSONForkDuringAPassGivesNoCopy(t *testing.T) {
	const usage = 33912
	fixture := os.DirFS("testdata/live-json-1.1.65-fork")
	const fork = "ses_d4c23b2b4ffeOYh8w3UPZBak5v"
	for check := 1; check <= 30; check++ {
		root, hidden := t.TempDir(), t.TempDir()
		if err := os.CopyFS(root, fixture); err != nil {
			t.Fatal(err)
		}
		parts := []string{filepath.Join("session", "global", fork+".json"), filepath.Join("message", fork)}
		for i, part := range parts {
			if err := os.Rename(filepath.Join(root, part), filepath.Join(hidden, string(rune('a'+i)))); err != nil {
				t.Fatal(err)
			}
		}
		ctx := &publishContext{Context: t.Context(), checks: check, publish: func() {
			for i, part := range parts {
				if err := os.Rename(filepath.Join(hidden, string(rune('a'+i))), filepath.Join(root, part)); err != nil {
					t.Error(err)
				}
			}
		}}
		src := adapter.Source{Tool: model.ToolOpenCode, Path: filepath.Join(root, "message"), Meta: map[string]string{"kind": kindJSON}}
		obs, err := (Adapter{}).CollectIncremental(ctx, src, nil)
		var total int64
		for _, e := range obs.Events {
			total += e.TotalTokens
		}
		if err != nil || total > usage {
			t.Fatalf("fork at check %d: %d tokens, %v; want at most %d", check, total, err, usage)
		}
	}
}
