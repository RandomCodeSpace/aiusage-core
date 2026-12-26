package opencode

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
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
