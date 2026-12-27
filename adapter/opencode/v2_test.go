package opencode

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/pricing"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

func v2DB(t *testing.T) (*sql.DB, adapter.Source) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	execSource(t, db, `CREATE TABLE session_v2 (id TEXT PRIMARY KEY, fork_session_id TEXT, directory TEXT, time_created INTEGER)`)
	execSource(t, db, `CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`)
	execSource(t, db, `INSERT INTO session_v2 VALUES ('s', NULL, '/workspace/project', 1)`)
	return db, adapter.Source{Path: path, Meta: map[string]string{"kind": kindDB}}
}

func totals(obs adapter.Observation) map[string]int64 {
	out := map[string]int64{}
	for _, e := range obs.Events {
		out[e.MessageID] = e.TotalTokens
	}
	return out
}

// The 2.x writer (session/usage.ts) stores visible output without reasoning,
// uncached input, and no total. All five counters are therefore additive.
func TestV2ReasoningAndCacheWriteAreAdditive(t *testing.T) {
	db, src := v2DB(t)
	execSource(t, db, `INSERT INTO session_message VALUES ('m', 's', 'assistant', 10, ?)`,
		`{"time":{"created":10,"completed":20},"model":{"id":"x","providerID":"p"},"content":[],"cost":0.5,
		"tokens":{"input":80,"output":30,"reasoning":30,"cache":{"read":25,"write":10}}}`)
	obs := incremental(t, src, nil)
	if len(obs.Events) != 1 {
		t.Fatalf("events = %+v", obs.Events)
	}
	e := obs.Events[0]
	got := [6]int64{e.InputTokens, e.OutputTokens, e.ReasoningTokens, e.CacheReadTokens, e.CacheCreationTokens, e.TotalTokens}
	if want := [6]int64{80, 30, 30, 25, 10, 175}; got != want || e.CostMicroUSD != nil {
		t.Fatalf("2.x accounting = %v, want %v (%+v)", got, want, e)
	}
}

// The real 2.6.7 writer received these counters from a local stub server. The
// stub reported reasoning inside the output, and for chat completions also the
// cache tokens inside the prompt. The writer stores five separate counters, and
// their sum is the total that the stub reported.
func TestWriter267ReasoningAndCacheAreAdditive(t *testing.T) {
	fixture, err := os.ReadFile("testdata/writer-2.6.7-reasoning.sql")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	execSource(t, db, string(fixture))
	obs := incremental(t, adapter.Source{Path: path, Meta: map[string]string{"kind": kindDB}}, nil)
	want := []struct {
		id, provider                                         string
		input, output, reasoning, cacheRead, cacheWrite, sum int64
	}{
		{"msg_2b3cc1be6001s9gAIPSLGHW54L", "stub-chat", 1001 - 600 - 50, 301 - 220, 220, 600, 50, 1302},
		{"msg_2b3cc221d001TIlo2rZjcsNeey", "stub-messages", 201, 401 - 310, 310, 900, 70, 201 + 900 + 70 + 401},
	}
	if len(obs.Events) != len(want) {
		t.Fatalf("events = %+v", obs.Events)
	}
	for i, w := range want {
		e := obs.Events[i]
		if e.MessageID != w.id || e.Provider != w.provider || e.Model != "stub" ||
			e.InputTokens != w.input || e.OutputTokens != w.output || e.ReasoningTokens != w.reasoning ||
			e.CacheReadTokens != w.cacheRead || e.CacheCreationTokens != w.cacheWrite || e.TotalTokens != w.sum ||
			e.InputTokens+e.OutputTokens+e.ReasoningTokens+e.CacheReadTokens+e.CacheCreationTokens != w.sum {
			t.Errorf("event %d = %+v, want %+v", i, e, w)
		}
	}
}

// A running answer or compaction is not final. It stays pending until 2.x
// completes the row in place.
func TestV2PendingMessageCompletesInPlace(t *testing.T) {
	db, src := v2DB(t)
	const tokens = `"model":{"id":"x","providerID":"p"},"tokens":{"input":7,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}`
	execSource(t, db, `INSERT INTO session_message VALUES ('a', 's', 'assistant', 10, '{"time":{"created":10},`+tokens+`}')`)
	execSource(t, db, `INSERT INTO session_message VALUES ('c', 's', 'compaction', 11, '{"time":{"created":11},"status":"running"}')`)
	execSource(t, db, `INSERT INTO session_message VALUES ('i', 's', 'idle', 12, '{"time":{"created":12}}')`)
	first := incremental(t, src, nil)
	if len(first.Events) != 0 || first.Checkpoint == nil {
		t.Fatalf("running rows emitted usage: %+v", first)
	}
	execSource(t, db, `UPDATE session_message SET data='{"time":{"created":10,"completed":20},`+tokens+`}' WHERE id='a'`)
	execSource(t, db, `UPDATE session_message SET data='{"time":{"created":11},"status":"completed",`+tokens+`}' WHERE id='c'`)
	second := incremental(t, src, first.Checkpoint)
	if got := totals(second); !reflect.DeepEqual(got, map[string]int64{"a": 7, "c": 7}) {
		t.Fatalf("completed rows = %v", got)
	}
	execSource(t, db, `INSERT INTO session_message VALUES ('i2', 's', 'idle', 13, '{"time":{"created":13}}')`)
	if third := incremental(t, src, second.Checkpoint); len(third.Events) != 0 {
		t.Fatalf("completed rows repeated: %+v", third)
	}
}

// 2.x settles an answer that 1.x left open. Only the 2.x row is then complete.
func TestV2CompletesMessageThatV1LeftOpen(t *testing.T) {
	db, src := v2DB(t)
	execSource(t, db, `CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT)`)
	execSource(t, db, `CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`)
	execSource(t, db, `CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, time_created INTEGER, data TEXT)`)
	for id, completed := range map[string]int64{"done": 1, "open": 0} {
		execSource(t, db, `INSERT INTO message VALUES (?, 's', 1, 1, ?)`, id, modernData("assistant", completed, 99))
		execSource(t, db, `INSERT INTO session_message VALUES (?, 's', 'assistant', 1,
			'{"time":{"created":1,"completed":2},"model":{"id":"x","providerID":"p"},"tokens":{"input":99,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}')`, id)
	}
	obs := incremental(t, src, nil)
	if got := totals(obs); len(obs.Events) != 2 || !reflect.DeepEqual(got, map[string]int64{"done": 99, "open": 99}) {
		t.Fatalf("usage = %v in %d events", got, len(obs.Events))
	}
}

// Inline parts can move to session_part later. A read of both forms gives the
// same call identity.
func TestV2CallIdentityIsStableAcrossPartForms(t *testing.T) {
	db, src := v2DB(t)
	const head = `{"time":{"created":10,"completed":20},"model":{"id":"x","providerID":"p"},"tokens":{"input":7,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"content":`
	const part = `{"type":"tool","id":"call_1","name":"shell","time":{"created":11}}`
	execSource(t, db, `INSERT INTO session_message VALUES ('m', 's', 'assistant', 10, ?)`, head+`[{"type":"text","text":""},`+part+`]}`)
	inline := incremental(t, src, nil).Activity
	execSource(t, db, `CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, type TEXT, call_id TEXT, time_created INTEGER, data TEXT)`)
	execSource(t, db, `INSERT INTO session_part VALUES ('m', 1, 'tool', 'call_1', 11, ?)`, part)
	execSource(t, db, `UPDATE session_message SET data=?`, head+`[]}`)
	split := incremental(t, src, nil).Activity
	if len(inline) != 1 || inline[0].DedupKey != "opencode|part|m|call_1" || inline[0].Name != "shell" ||
		inline[0].Kind != model.ActivityTool || !reflect.DeepEqual(inline, split) {
		t.Fatalf("inline = %+v\nsplit = %+v", inline, split)
	}
}

const goodV2 = `{"time":{"created":10,"completed":11},"model":{"id":"x"},"tokens":{"input":7}}`

// One damaged row or part must not hide the usage of the other messages. The
// error stays visible and the checkpoint does not move, so that a later pass
// reads the row again after a repair.
func TestV2DamagedRowKeepsValidNeighbors(t *testing.T) {
	const parts = `CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, type TEXT, call_id TEXT, time_created INTEGER, data TEXT)`
	const v1 = `CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, time_created INTEGER, data TEXT)`
	call := strings.TrimSuffix(goodV2, "}") + `,"content":[{"type":"tool","id":"call","name":"shell"}]}`
	for name, damage := range map[string][]string{
		"message JSON":    {`INSERT INTO session_message VALUES ('b', 's', 'assistant', 10, '{')`},
		"compaction JSON": {`INSERT INTO session_message VALUES ('b', 's', 'compaction', 10, '')`},
		"token type": {`INSERT INTO session_message VALUES ('b', 's', 'assistant', 10,
			'{"time":{"created":10,"completed":11},"model":{"id":"x"},"tokens":{"input":"bad"}}')`},
		"creation time": {`INSERT INTO session_message VALUES ('b', 's', 'assistant', 10,
			'{"time":{"completed":11},"model":{"id":"x"},"tokens":{"input":7}}')`},
		"inline part": {`INSERT INTO session_message VALUES ('b', 's', 'assistant', 10,
			'{"time":{"created":10,"completed":11},"content":["bad"]}')`},
		"separate part": {parts, `INSERT INTO session_message VALUES ('b', 's', 'assistant', 10, '{"time":{"created":10,"completed":11}}')`,
			`INSERT INTO session_part VALUES ('b', 0, 'tool', 'call', 10, '{')`},
		"1.x message": {v1, `INSERT INTO message VALUES ('c', 's', 10, 10, '{')`},
		"1.x tokens": {v1, `INSERT INTO message VALUES ('b', 's', 10, 10,
			'{"role":"assistant","time":{"created":10,"completed":11},"tokens":"bad"}')`},
		"1.x part": {v1, `INSERT INTO message VALUES ('b', 's', 10, 10, '{"role":"assistant","time":{"created":10,"completed":11}}')`,
			`INSERT INTO part VALUES ('p', 'b', 10, '{')`},
	} {
		t.Run(name, func(t *testing.T) {
			db, src := v2DB(t)
			execSource(t, db, `INSERT INTO session_message VALUES ('a', 's', 'assistant', 10, ?)`, call)
			first := incremental(t, src, nil)
			for _, query := range damage {
				execSource(t, db, query)
			}
			execSource(t, db, `INSERT INTO session_message VALUES ('c', 's', 'assistant', 10, ?)`, call)
			for _, pass := range []struct {
				cp   *model.SourceCheckpoint
				want map[string]int64
			}{{nil, map[string]int64{"a": 7, "c": 7}}, {first.Checkpoint, map[string]int64{"c": 7}}} {
				obs, err := (Adapter{}).CollectIncremental(context.Background(), src, pass.cp)
				if err == nil || obs.Checkpoint != nil {
					t.Fatalf("damaged row: checkpoint %+v, error %v", obs.Checkpoint, err)
				}
				if got := totals(obs); !reflect.DeepEqual(got, pass.want) || len(obs.Events) != len(pass.want) || len(obs.Activity) != len(pass.want) {
					t.Fatalf("valid neighbors = %v with %d calls, want %v", got, len(obs.Activity), pass.want)
				}
			}
			switch {
			case strings.HasPrefix(name, "1.x"):
				execSource(t, db, `DELETE FROM message; DELETE FROM part`)
			case name == "separate part":
				execSource(t, db, `DELETE FROM session_part`)
			}
			execSource(t, db, `DELETE FROM session_message WHERE id='b'`)
			execSource(t, db, `INSERT INTO session_message VALUES ('b', 's', 'assistant', 10, ?)`, goodV2)
			repaired := incremental(t, src, first.Checkpoint)
			if got := totals(repaired); repaired.Checkpoint == nil || !reflect.DeepEqual(got, map[string]int64{"b": 7, "c": 7}) {
				t.Fatalf("after the repair = %v, checkpoint %+v", got, repaired.Checkpoint)
			}
		})
	}
}

// The clock of the computer can change between an answer and a fork. The writer
// marks a copy in its id, so the creation times do not decide.
func TestV2ForkCopiesDoNotDependOnTheClock(t *testing.T) {
	fixture, err := os.ReadFile("testdata/live-2.6.7-sessions.sql")
	if err != nil {
		t.Fatal(err)
	}
	for name, created := range map[string]int64{"clock back": 1, "clock forward": 1 << 42} {
		t.Run(name, func(t *testing.T) {
			db, src := v2DB(t)
			execSource(t, db, `DROP TABLE session_v2; DROP TABLE session_message`)
			execSource(t, db, string(fixture))
			want := totals(incremental(t, src, nil))
			execSource(t, db, `UPDATE session_v2 SET time_created=? WHERE fork_session_id IS NOT NULL`, created)
			if got := totals(incremental(t, src, nil)); len(want) != 7 || !reflect.DeepEqual(got, want) {
				t.Fatalf("usage = %v, want %v", got, want)
			}
		})
	}
}

// A test version before 2.0.0 gave the copies normal ids. Only the creation time
// shows them.
func TestV2ForkCopiesWithoutMarkedIDsUseTheTime(t *testing.T) {
	db, src := v2DB(t)
	execSource(t, db, `INSERT INTO session_v2 VALUES ('fork', 's', '/workspace/project', 20)`)
	execSource(t, db, `INSERT INTO session_message VALUES ('msg_a', 's', 'assistant', 10, ?)`, goodV2)
	execSource(t, db, `INSERT INTO session_message VALUES ('msg_b', 'fork', 'assistant', 10, ?)`, goodV2)
	execSource(t, db, `INSERT INTO session_message VALUES ('msg_fork_notice_ses_1f', 'fork', 'synthetic', 20, '{}')`)
	execSource(t, db, `INSERT INTO session_message VALUES ('msg_c', 'fork', 'assistant', 30, ?)`, goodV2)
	if got := totals(incremental(t, src, nil)); !reflect.DeepEqual(got, map[string]int64{"msg_a": 7, "msg_c": 7}) {
		t.Fatalf("usage = %v", got)
	}
}

// 2.x stores the counters of a failed compaction, but not its model. The usage
// counts once with an empty model, and no price list gives it a cost.
func TestV2FailedCompactionCountsWithoutModel(t *testing.T) {
	db, src := v2DB(t)
	src.Tool = model.ToolOpenCode
	execSource(t, db, `INSERT INTO session_message VALUES ('c', 's', 'compaction', 1, '{"time":{"created":1},"status":"failed","reason":"auto","cost":0,
		"tokens":{"input":7,"output":2,"reasoning":0,"cache":{"read":0,"write":0}}}')`)
	execSource(t, db, `INSERT INTO session_message VALUES ('none', 's', 'compaction', 1, '{"time":{"created":1},"status":"failed","reason":"auto"}')`)
	obs := incremental(t, src, nil)
	if len(obs.Events) != 1 {
		t.Fatalf("events = %+v", obs.Events)
	}
	e := obs.Events[0]
	if e.MessageID != "c" || e.Model != "" || e.Provider != "" || e.TotalTokens != 9 || e.CostMicroUSD != nil {
		t.Fatalf("failed compaction = %+v", e)
	}
	if cost, source, ok := pricing.New(pricing.Options{}).PriceEvent(e); ok {
		t.Fatalf("price = %d from %q", cost, source)
	}
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	applyObservation(t, ledger, obs, 1, 0)
	applyObservation(t, ledger, incremental(t, src, nil), 0, 0)
}

func TestV2NonIntegerToolTimestampAccepted(t *testing.T) {
	db, src := v2DB(t)
	execSource(t, db, `INSERT INTO session_message VALUES ('m1', 's', 'assistant', 1730000001000,
		'{"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"time":{"created":1730000001000,"completed":1730000002000},"tokens":{"input":10,"output":5,"cache":{"read":0,"write":0}},"content":[{"type":"tool","id":"c1","name":"read","time":{"created":1730000001000.5}},{"type":"tool","id":"c2","name":"write","time":{"created":"2026-05-01T10:00:00Z"}}]}')`)
	obs, err := New().(adapter.Incremental).CollectIncremental(context.Background(), src, nil)
	if err != nil {
		t.Fatalf("v2 non-integer tool timestamp failed: %v", err)
	}
	if len(obs.Events) != 1 || len(obs.Activity) != 2 || obs.Checkpoint == nil {
		t.Fatalf("got events=%d activity=%d ckpt=%v; want 1, 2, non-nil", len(obs.Events), len(obs.Activity), obs.Checkpoint != nil)
	}
}
