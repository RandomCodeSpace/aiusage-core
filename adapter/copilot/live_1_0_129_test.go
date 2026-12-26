package copilot

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// live129Session is the replaced session id of the 1.0.129 live capture. All
// three surfaces of the capture share it.
const live129Session = "99999999-1290-4000-8000-000000000001"

// install129 writes the 1.0.129 capture into a home directory. The export holds
// the first turn only when turns is 1.
func install129(t *testing.T, home string, turns int) {
	t.Helper()
	root := filepath.Join(home, copilotDirName)
	state := filepath.Join(root, sessionStateDir, live129Session)
	for _, dir := range []string{filepath.Join(root, otelDirName), state} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	export, err := os.ReadFile(filepath.Join("testdata", "otel-1.0.129.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(export, []byte("\n"))
	if len(lines) != 9 { // four records for each turn, and the empty rest
		t.Fatalf("fixture lines = %d, want 9", len(lines))
	}
	if err := os.WriteFile(filepath.Join(root, otelDirName, "otel.jsonl"), bytes.Join(lines[:4*turns], nil), 0o644); err != nil {
		t.Fatal(err)
	}
	copyFixture(t, filepath.Join("testdata", "session-state-1.0.129", live129Session, eventsFileName),
		filepath.Join(state, eventsFileName))
	store := filepath.Join(root, costDBName)
	if _, err := os.Stat(store); err == nil {
		return
	}
	open129Store(t, store).Close()
}

func open129Store(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := os.ReadFile(filepath.Join("testdata", "session-store-1.0.129.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(stmt)); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestLive129ThreeSurfacesCountEachCallOnce replays a live 1.0.129 session of
// two calls. The export, the session store and the event stream all report both
// calls. Only the export may produce usage.
func TestLive129ThreeSurfacesCountEachCallOnce(t *testing.T) {
	home := t.TempDir()
	want := []model.UsageEvent{
		{
			InputTokens: 4, CacheReadTokens: 1739, CacheCreationTokens: 3379, OutputTokens: 3,
			TotalTokens: 5125, RequestID: "response-1",
			DedupKey:  "copilot|000000000000000000000000000000a0:00000000000000b1",
			EventTime: time.Date(2026, 12, 26, 18, 54, 17, 791_000_000, time.UTC),
		},
		{
			InputTokens: 4, CacheReadTokens: 1683, CacheCreationTokens: 3601, OutputTokens: 196, ReasoningTokens: 192,
			TotalTokens: 5484, RequestID: "response-2",
			DedupKey:  "copilot|000000000000000000000000000000a4:00000000000000b5",
			EventTime: time.Date(2026, 12, 26, 18, 55, 20, 917_000_000, time.UTC),
		},
	}
	wantCost := []int64{8659, 11138} // 865,940,000 and 1,113,880,000 nano-AIU

	seen := map[string]bool{}
	checkpoints := map[string]*model.SourceCheckpoint{}
	pass := func(wantNew int) {
		t.Helper()
		sources, err := New().Discover(context.Background(), adapter.DiscoverConfig{Home: home})
		if err != nil || len(sources) != 2 {
			t.Fatalf("sources = %d, %v, want the export and the event stream", len(sources), err)
		}
		fresh := 0
		for _, src := range sources {
			obs, err := Adapter{}.CollectIncremental(context.Background(), src, checkpoints[src.Path])
			if err != nil {
				t.Fatal(err)
			}
			if obs.Checkpoint != nil {
				checkpoints[src.Path] = obs.Checkpoint
			}
			if len(obs.Activity) != 0 || len(obs.TurnContexts) != 0 {
				t.Fatalf("activity = %+v, contexts = %+v, want none", obs.Activity, obs.TurnContexts)
			}
			for i, e := range obs.Events {
				if seen[e.DedupKey] {
					continue
				}
				seen[e.DedupKey] = true
				fresh++
				w := want[i]
				if e.InputTokens != w.InputTokens || e.OutputTokens != w.OutputTokens ||
					e.CacheReadTokens != w.CacheReadTokens || e.CacheCreationTokens != w.CacheCreationTokens ||
					e.ReasoningTokens != w.ReasoningTokens || e.TotalTokens != w.TotalTokens ||
					e.RequestID != w.RequestID || e.DedupKey != w.DedupKey || !e.EventTime.Equal(w.EventTime) {
					t.Errorf("event %d = %+v, want %+v", i, e, w)
				}
				if e.Model != "claude-sonnet-5-5" || e.Provider != model.ProviderGitHub || e.SessionID != live129Session {
					t.Errorf("identity = %q %q %q", e.Model, e.Provider, e.SessionID)
				}
				if cost, ok := e.Cost(); !ok || cost != wantCost[i] || e.PriceSource != PriceSourceAIU {
					t.Errorf("cost = %d %t %q, want %d", cost, ok, e.PriceSource, wantCost[i])
				}
			}
		}
		if fresh != wantNew {
			t.Fatalf("new events = %d, want %d", fresh, wantNew)
		}
	}

	install129(t, home, 1)
	pass(1)
	pass(0)
	install129(t, home, 2)
	pass(1)
	pass(0)
}

// TestLive129LedgerAgreesWithTheExport compares the export with the vendor's own
// ledger of the same two calls. The price rows of the ledger split input_tokens,
// so they prove which counters it contains.
func TestLive129LedgerAgreesWithTheExport(t *testing.T) {
	home := t.TempDir()
	install129(t, home, 2)
	obs := collectObs(t, home)

	db, err := sql.Open(driverName, filepath.Join(home, copilotDirName, costDBName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT input_tokens + output_tokens, reasoning_tokens, total_nano_aiu,
		(SELECT SUM(json_extract(value, '$.tokenCount')) FROM json_each(token_details_json)),
		(SELECT json_extract(value, '$.tokenCount') FROM json_each(token_details_json)
		  WHERE json_extract(value, '$.tokenType') = 'input')
		FROM assistant_usage_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var total, reasoning, nano, billed, uncached int64
		if err := rows.Scan(&total, &reasoning, &nano, &billed, &uncached); err != nil {
			t.Fatal(err)
		}
		if n >= len(obs.Events) {
			t.Fatalf("the ledger has more calls than the %d events", len(obs.Events))
		}
		e := obs.Events[n]
		cost, _ := e.Cost()
		if e.TotalTokens != total || e.TotalTokens != billed || e.InputTokens != uncached ||
			e.ReasoningTokens != reasoning || cost != microUSDFromNanoAIU(nano) {
			t.Errorf("event %d = %+v, ledger total %d billed %d uncached %d reasoning %d nano %d",
				n, e, total, billed, uncached, reasoning, nano)
		}
	}
	if err := rows.Err(); err != nil || n != 2 || len(obs.Events) != 2 {
		t.Fatalf("ledger rows = %d, events = %d, %v, want 2 and 2", n, len(obs.Events), err)
	}
}

// TestCacheWriteIsInsideInput: input_tokens contains the cache-write tokens. The
// old split counted them in the input and again in their own bucket. The larger
// 1.0.80 session proves the same for the older attribute name.
func TestCacheWriteIsInsideInput(t *testing.T) {
	var input, output, cacheRead, cacheWrite, total int64
	for _, e := range collectFixture(t, buildFixture(t, true)).Events {
		input += e.InputTokens
		output += e.OutputTokens
		cacheRead += e.CacheReadTokens
		cacheWrite += e.CacheCreationTokens
		total += e.TotalTokens
	}
	if cacheRead != 811374 || cacheWrite != 56061 || output != 15237 {
		t.Fatalf("cache read %d write %d output %d", cacheRead, cacheWrite, output)
	}
	if input+cacheRead+cacheWrite != 975612 || total != 975612+15237 {
		t.Errorf("input %d total %d, want buckets that add up to the exported 975612 + 15237", input, total)
	}
}

// Shapes that CLI 1.0.129 wrote for a session against a local test endpoint.
const (
	rollChat = `{"type":"span","traceId":"trace-r","spanId":"chat-r","parentSpanId":"agent-r","name":"chat m",` +
		`"endTime":[1798310818,0],"attributes":{"gen_ai.operation.name":"chat","gen_ai.response.model":"m",` +
		`"gen_ai.conversation.id":"conv-r","gen_ai.usage.input_tokens":100,"gen_ai.usage.output_tokens":10}}` + "\n"
	rollSummary = `{"type":"span","traceId":"trace-r","spanId":"agent-r","name":"invoke_agent",` +
		`"endTime":[1798310819,0],"attributes":{"gen_ai.operation.name":"invoke_agent",` +
		`"gen_ai.conversation.id":"conv-r","gen_ai.usage.input_tokens":100,"gen_ai.usage.output_tokens":10}}` + "\n"
)

// TestRolledOverExportCountsEachCallOnce: the CLI can move a full export to
// numbered archives. The archives of the file in the environment variable must be
// found, and a summary that lands in a later file must not repeat its calls.
func TestRolledOverExportCountsEachCallOnce(t *testing.T) {
	for _, tc := range []struct{ active, first, second string }{
		{"export.jsonl", "export.1.jsonl", "export.2.jsonl"},
		{"my.export.json", "my.export.1.json", "my.export.2.json"},
		{"export", "export.1", "export.2"},
	} {
		t.Run(tc.active, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			t.Setenv(ExporterEnv, filepath.Join(dir, tc.active))
			write := func(name, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			check := func() {
				t.Helper()
				obs := collectObs(t, home)
				if len(obs.Events) != 1 || obs.Events[0].TotalTokens != 110 || obs.Events[0].DedupKey != "copilot|trace-r:chat-r" {
					t.Fatalf("events = %+v, want the one chat span", obs.Events)
				}
			}
			write(tc.first, rollChat)
			check() // the new active file does not exist yet
			write(tc.active, rollSummary)
			check()
			write(tc.second, rollSummary)
			write(tc.active, "")
			check()
			write("other.1.jsonl", strings.ReplaceAll(rollChat, "trace-r", "trace-x"))
			check() // an archive of another export is not ours
		})
	}
}

// TestSummaryWithoutRolloverIsKept: only a rolled-over export loses its summary
// spans. A single file that holds nothing else reports them as before.
func TestSummaryWithoutRolloverIsKept(t *testing.T) {
	obs := collectObs(t, writeOTEL(t, rollSummary))
	if len(obs.Events) != 1 || obs.Events[0].TotalTokens != 110 {
		t.Fatalf("events = %+v, want the summary", obs.Events)
	}
}

func eventLine(typ, id, second, data string) string {
	return fmt.Sprintf(`{"type":%q,"id":%q,"timestamp":"2026-12-26T18:47:%sZ","data":%s}`+"\n", typ, id, second, data)
}

func collectSession(t *testing.T, session, body string) []model.ActivityEvent {
	t.Helper()
	path := filepath.Join(t.TempDir(), session, eventsFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	obs, err := New().Collect(context.Background(), adapter.Source{
		Tool: model.ToolCopilot, Path: path, Meta: map[string]string{metaKind: kindEvents, metaSession: session},
	})
	if err != nil {
		t.Fatal(err)
	}
	return obs.Activity
}

// TestRepeatedSkillInvocationIsCounted: from 1.0.84 on, the second invocation of
// a skill in one session is a skill.invoked_ref record.
func TestRepeatedSkillInvocationIsCounted(t *testing.T) {
	got := collectSession(t, "s", eventLine("session.start", "e0", "55.000", `{}`)+
		eventLine("skill.invoked", "e1", "55.316", `{"name":"demo-skill","path":"redacted","content":"redacted"}`)+
		eventLine("skill.context_delivered_ref", "e2", "55.317", `{"source":"skill-demo-skill","contentId":"redacted"}`)+
		eventLine("skill.invoked_ref", "e3", "56.028", `{"name":"demo-skill","path":"redacted","contentId":"redacted","contentLength":8}`))
	if len(got) != 2 {
		t.Fatalf("activity = %+v, want two skill invocations", got)
	}
	for i, key := range []string{"copilot|skill|s:e1", "copilot|skill|s:e3"} {
		if got[i].Kind != model.ActivitySkill || got[i].Name != "demo-skill" || got[i].DedupKey != key {
			t.Errorf("row %d = %+v, want key %q", i, got[i], key)
		}
	}
}

// TestForkedSessionDoesNotRepeatItsParent: /fork copies the parent's records into
// a new file, behind a session.start with the time of the fork.
func TestForkedSessionDoesNotRepeatItsParent(t *testing.T) {
	history := eventLine("hook.start", "e1", "10.000", `{"hookType":"preToolUse"}`) +
		eventLine("skill.invoked", "e2", "11.000", `{"name":"demo-skill"}`)
	parent := collectSession(t, "parent", eventLine("session.start", "e0", "10.000", `{}`)+history)
	fork := collectSession(t, "fork", eventLine("session.start", "e0", "30.000", `{}`)+history+
		eventLine("hook.start", "e3", "31.000", `{"hookType":"sessionStart"}`))
	if len(parent) != 2 {
		t.Fatalf("parent activity = %+v, want 2 rows", parent)
	}
	if len(fork) != 1 || fork[0].DedupKey != "copilot|hook|fork:e3" {
		t.Fatalf("fork activity = %+v, want only its own hook", fork)
	}
}
