package pi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// captureRow is one expected usage row. The values come from the raw capture and
// agree with the counters that Ollama reported for each request.
type captureRow struct {
	key, timestamp, response, model        string
	input, output, cacheRead, total, micro int64
	call                                   string
}

func checkCaptureRows(t *testing.T, tool, session, path string, got []model.UsageEvent, want []captureRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("usage rows = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		e := got[i]
		cost, priced := e.Cost()
		if e.DedupKey != w.key || e.Tool != tool || e.Model != w.model || e.Provider != "ollama" || e.SessionID != session ||
			e.Project != "/workspace/project" || e.SourcePath != path || e.MessageID != w.response || e.Kind != model.KindUsage ||
			!e.EventTime.Equal(mustTime(t, w.timestamp)) || e.InputTokens != w.input || e.OutputTokens != w.output ||
			e.CacheReadTokens != w.cacheRead || e.CacheCreationTokens != 0 || e.ReasoningTokens != 0 || e.TotalTokens != w.total ||
			cost != w.micro || priced != (w.micro > 0) {
			t.Errorf("usage row %d = %+v, want %+v", i, e, w)
		}
	}
}

// checkCaptureCalls compares the calls that a provider response contains.
func checkCaptureCalls(t *testing.T, tool string, got []model.ActivityEvent, names []string, rows []captureRow) {
	t.Helper()
	i := 0
	for _, w := range rows {
		if w.call == "" {
			continue
		}
		if i >= len(got) {
			t.Fatalf("calls = %d, want more", len(got))
		}
		c := got[i]
		if c.DedupKey != tool+"|call|"+w.call || c.UsageDedupKey != w.key || c.Name != names[i] || c.Model != w.model || c.CallsInTurn != 1 || c.Kind != model.ActivityTool {
			t.Errorf("call %d = %+v, want %s %s", i, c, names[i], w.call)
		}
		i++
	}
	if i != len(names) || len(got) != len(names) {
		t.Errorf("calls = %d, want %d", len(got), len(names))
	}
}

func openLedger(t *testing.T) func(adapter.Observation, int, int) {
	t.Helper()
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	return func(obs adapter.Observation, events, calls int) {
		t.Helper()
		got, err := ledger.ApplyBatch(context.Background(), store.ObservationBatch{Events: obs.Events, Activity: obs.Activity, Checkpoint: obs.Checkpoint})
		if err != nil || got.Events != events || got.Activity != calls {
			t.Fatalf("insert %d usage and %d calls, want %d and %d: %v", got.Events, got.Activity, events, calls, err)
		}
	}
}

var pi1120Rows = []captureRow{
	{"pi|451351f7|e75077a3a3ed8224e56e9fb8", "2026-12-26T18:46:03.309Z", "chatcmpl-MK54PNJ3OIG6PRXPHULJTVQOJ7", "deepseek-v4.1-flash:cloud", 1343, 39, 0, 1382, 142100, "call_pyg2amv0"},
	{"pi|d5020ca7|b97c58ba78cfd92f125e49d2", "2026-12-26T18:46:03.881Z", "chatcmpl-FXKJKV6UTHT4ATANOFR6AXZMPG", "deepseek-v4.1-flash:cloud", 117, 3, 1280, 1400, 25100, ""},
	{"pi|0dcd096c|7c00c28171f168815ac11479", "2026-12-26T18:46:11.569Z", "chatcmpl-EM5B3W3XTHEAV7RH7XGDFKSZAQ", "deepseek-v4.1-flash:cloud", 160, 62, 1280, 1502, 41200, "call_dqp8pul9"},
	{"pi|036ca8ae|f856b2239a713ad37757aee7", "2026-12-26T18:46:13.093Z", "chatcmpl-ZBIPLCCILA36DZUY5UL3SCCX5G", "deepseek-v4.1-flash:cloud", 106, 40, 1408, 1554, 32680, "call_0e7yo34n"},
	// The prompt cache refresh. It names the model as the provider returned it.
	{"pi|1596323a|71821fb9b54947bfebeee129", "2026-12-26T18:46:23.477Z", "", "deepseek-v4.1-flash", 106, 1, 1408, 1515, 24880, ""},
	{"pi|380a57ad|73ecb4a9f77415f9afb6f4c5", "2026-12-26T18:46:26.776Z", "chatcmpl-ZM4QO5VBBJIEOOZST6I7OQWIW7", "deepseek-v4.1-flash:cloud", 159, 3, 1408, 1570, 30580, ""},
	// Only the fork has the rows below.
	{"pi|2e6f40bf|d7cf4ec55d535f11f2ee4c9e", "2026-12-26T18:46:37.848Z", "chatcmpl-T6KMILRPA6KEWFEMBNNKP6CJUG", "deepseek-v4.1-flash:cloud", 1946, 150, 0, 2096, 224600, "call_km1ogupj"},
	{"pi|1f50a111|ad9bf793b07ee3ff6920d02b", "2026-12-26T18:46:38.874Z", "chatcmpl-B2PNYK3C33EW6V3LFF43FBDV3C", "deepseek-v4.1-flash:cloud", 201, 40, 1920, 2161, 47300, ""},
	{"pi|da7b1add|584f648d4acb95ccbb09e46c", "2026-12-26T18:46:43.139Z", "", "deepseek-v4.1-flash:cloud", 694, 634, 0, 1328, 196200, ""},
}

// TestLive1120CacheWarmForkAndCompaction replays Pi 1.12.0: one session that
// grows, then a fork of it with a codemode call and a compaction.
func TestLive1120CacheWarmForkAndCompaction(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "sessions")
	a := NewPi().(Adapter)
	t.Setenv(SessionDirEnv, dir)
	apply := openLedger(t)
	read := func(name string) string {
		return string(mustReadLivePath(t, filepath.Join("testdata", "pi-1.12.0", name)))
	}
	path := filepath.Join(dir, "original.jsonl")
	write := func(name, body string) { writeSession(t, dir, name, []string{strings.TrimSuffix(body, "\n")}) }

	write("original.jsonl", read("before.jsonl"))
	src := adapter.Source{Tool: a.ID(), Class: model.EventLevel, Path: path}
	first, err := a.CollectIncremental(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkCaptureRows(t, "pi", "01a2b3ac-92ef-7785-ad2b-560f00875778", path, first.Events, pi1120Rows[:2])
	apply(first, 2, 1)
	again, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	apply(again, 0, 0)

	write("original.jsonl", read("after.jsonl"))
	grown, err := a.CollectIncremental(ctx, src, first.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	checkCaptureRows(t, "pi", "01a2b3ac-92ef-7785-ad2b-560f00875778", path, grown.Events, pi1120Rows[2:6])
	checkCaptureCalls(t, "pi", grown.Activity, []string{"condense", "bash"}, pi1120Rows[2:6])
	apply(grown, 4, 2)
	idle, err := a.CollectIncremental(ctx, src, grown.Checkpoint)
	if err != nil || len(idle.Events) != 0 || len(idle.Activity) != 0 || idle.Checkpoint != nil {
		t.Fatalf("idle read: %+v, %v", idle, err)
	}

	write("fork.jsonl", read("fork.jsonl"))
	sources, err := a.Discover(ctx, adapter.DiscoverConfig{Home: t.TempDir()})
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources = %d, %v", len(sources), err)
	}
	src.Path = filepath.Join(dir, "fork.jsonl")
	fork, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	checkCaptureRows(t, "pi", "01a2b3ad-1d81-7048-b570-7be4028f99bc", src.Path, fork.Events, pi1120Rows)

	// The codemode script called read two times. No provider response has these
	// calls, so they have no usage row.
	var direct, nested []model.ActivityEvent
	for _, c := range fork.Activity {
		if c.UsageDedupKey == "" {
			nested = append(nested, c)
		} else {
			direct = append(direct, c)
		}
	}
	checkCaptureCalls(t, "pi", direct, []string{"read", "condense", "bash", "codemode"}, pi1120Rows)
	if len(nested) != 2 || nested[0].DedupKey != "pi|call|call_km1ogupj/1" || nested[1].DedupKey != "pi|call|call_km1ogupj/2" ||
		nested[0].Name != "read" || nested[1].Name != "read" || !nested[0].EventTime.Equal(mustTime(t, "2026-12-26T18:46:38.096Z")) {
		t.Errorf("nested calls = %+v", nested)
	}
	apply(fork, 3, 3)
	fork, err = a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	apply(fork, 0, 0)

	for _, blob := range emitted(t, fork) {
		if strings.Contains(blob, "redacted-content") {
			t.Fatal("content reached the normalized output")
		}
	}
}

// TestUsageEntryNeedsItsCounters: a renamed counter must not pass as no usage.
func TestUsageEntryNeedsItsCounters(t *testing.T) {
	header := `{"type":"session","id":"S","timestamp":"2026-12-26T00:00:00.000Z","cwd":"/p"}`
	for _, entry := range []string{
		`{"type":"usage","id":"u1","timestamp":"2026-12-26T00:00:01.000Z","provider":"p","model":"m","usage":{"input":1,"output":1}}`,
		`{"type":"usage","id":"u1","timestamp":"2026-12-26T00:00:01.000Z","kind":"cache_warm","provider":"p","model":"m"}`,
		`{"type":"usage","id":"u1","timestamp":"2026-12-26T00:00:01.000Z","kind":"cache_warm","provider":"p","model":"m","usage":{"in":1,"output":1}}`,
	} {
		dir := t.TempDir()
		writeSession(t, dir, "s.jsonl", []string{header, entry})
		obs, err := NewPi().Collect(context.Background(), adapter.Source{Tool: model.ToolPi, Path: filepath.Join(dir, "s.jsonl")})
		if err == nil || obs.Checkpoint != nil {
			t.Errorf("accepted %s", entry)
		}
	}
}

// TestDamagedUsageEntryDoesNotHideLaterMessages: the entry stands alone. It is an
// error, and the file stays open for a repair, but the answer after it counts.
func TestDamagedUsageEntryDoesNotHideLaterMessages(t *testing.T) {
	for _, fault := range []string{
		`"kind":"cache_warm","usage":{"output":1}`,
		`"kind":"cache_warm","usage":{"input":"1","output":1}`,
		`"usage":{"input":1,"output":1}`,
	} {
		dir := t.TempDir()
		writeSession(t, dir, "s.jsonl", []string{headerRow,
			`{"type":"usage","id":"u","timestamp":"2026-12-26T00:00:01.000Z",` + fault + `}`, answer("a", 1002, "", "")})
		obs, err := NewPi().Collect(context.Background(), adapter.Source{Tool: model.ToolPi, Path: filepath.Join(dir, "s.jsonl")})
		if err == nil || obs.Checkpoint != nil || len(obs.Events) != 1 {
			t.Errorf("%s: %d rows, checkpoint %v, %v", fault, len(obs.Events), obs.Checkpoint, err)
		}
	}
}

// TestOldCheckpointReadsUsageEntriesOnce: an older adapter passed the cache
// refresh and the nested calls without a row. One full read adds only them.
func TestOldCheckpointReadsUsageEntriesOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	liveWrite(t, path, mustReadLivePath(t, filepath.Join("testdata", "pi-1.12.0", "fork.jsonl")))
	src := adapter.Source{Tool: model.ToolPi, Path: path}
	a := NewPi().(Adapter)
	apply := openLedger(t)
	full, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	old := adapter.Observation{
		Events:   slices.DeleteFunc(slices.Clone(full.Events), func(e model.UsageEvent) bool { return e.DedupKey == pi1120Rows[4].key }),
		Activity: slices.DeleteFunc(slices.Clone(full.Activity), func(c model.ActivityEvent) bool { return c.UsageDedupKey == "" }),
	}
	cp := *full.Checkpoint
	var state map[string]any
	if err := json.Unmarshal([]byte(cp.State), &state); err != nil {
		t.Fatal(err)
	}
	delete(state, "version")
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	cp.State = string(raw)
	old.Checkpoint = &cp
	apply(old, 8, 4)

	next, err := a.CollectIncremental(ctx, src, &cp)
	if err != nil {
		t.Fatal(err)
	}
	apply(next, 1, 2)
	if idle, err := a.CollectIncremental(ctx, src, next.Checkpoint); err != nil || len(idle.Events) != 0 || idle.Checkpoint != nil {
		t.Fatalf("second read after the upgrade: %d rows, %v", len(idle.Events), err)
	}
}
