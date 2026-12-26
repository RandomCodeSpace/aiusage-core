package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The spans of one subagent call, in the order in which the CLI writes them. The
// session store of the fixture holds the cost of the tool call.
const (
	splitChat = `{"type":"span","traceId":"t1","spanId":"chatA","parentSpanId":"agent1","name":"chat gpt-5-mini",` +
		`"endTime":[1786800002,0],"attributes":{"gen_ai.operation.name":"chat",` +
		`"gen_ai.response.model":"gpt-5-mini","gen_ai.conversation.id":"` + fixtureSession + `",` +
		`"gen_ai.usage.input_tokens":100,"gen_ai.usage.output_tokens":10}}` + "\n"
	splitAgent = `{"type":"span","traceId":"t1","spanId":"agent1","parentSpanId":"tool1","name":"invoke_agent task",` +
		`"endTime":[1786800003,0],"attributes":{"gen_ai.operation.name":"invoke_agent",` +
		`"gen_ai.agent.name":"task","gen_ai.conversation.id":"` + fixtureSession + `"}}` + "\n"
	splitTool = `{"type":"span","traceId":"t1","spanId":"tool1","name":"execute_tool task",` +
		`"startTime":[1786800000,0],"attributes":{"gen_ai.operation.name":"execute_tool",` +
		`"gen_ai.tool.name":"task","gen_ai.tool.call.id":"call_0023","gen_ai.conversation.id":"` + fixtureSession + `"}}` + "\n"
)

// writeExport writes the files of one export below home.
func writeExport(t *testing.T, home string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(home, copilotDirName, otelDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestArchiveLikeNameKeepsItsSummary: a version or a year in a file name looks
// like an archive number. Such a file loses its summary only when another file of
// the export really holds the calls.
func TestArchiveLikeNameKeepsItsSummary(t *testing.T) {
	other := strings.ReplaceAll(rollSummary, "trace-r", "trace-s")
	for name, files := range map[string]map[string]string{
		"version":        {"otel-1.0.129.jsonl": rollSummary},
		"year":           {"export.2026.jsonl": rollSummary},
		"two versions":   {"otel-1.0.128.jsonl": other, "otel-1.0.129.jsonl": rollSummary},
		"year and plain": {"export.jsonl": other, "export.2026.jsonl": rollSummary},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeExport(t, home, files)
			if obs := collectObs(t, home); len(obs.Events) != len(files) {
				t.Errorf("events = %+v, want each of the %d summaries", obs.Events, len(files))
			}
		})
	}
	t.Run("rolled over", func(t *testing.T) {
		home := t.TempDir()
		writeExport(t, home, map[string]string{"otel-1.0.129.1.jsonl": rollChat, "otel-1.0.129.jsonl": rollSummary})
		if obs := collectObs(t, home); len(obs.Events) != 1 || obs.Events[0].DedupKey != "copilot|trace-r:chat-r" {
			t.Errorf("events = %+v, want the chat span only", obs.Events)
		}
	})
}

// TestRolloverKeepsSubagentParents: the parents of a subagent call can be in
// other files, and the tool call of a background agent comes first. The call must keep its agent and its vendor cost, and the cost of
// one tool call must never count twice.
func TestRolloverKeepsSubagentParents(t *testing.T) {
	chatB := strings.ReplaceAll(splitChat, "chatA", "chatB")
	for name, tc := range map[string]struct {
		files         map[string]string
		calls, priced int
	}{
		"one file":    {map[string]string{"export.jsonl": splitChat + splitAgent + splitTool}, 1, 1},
		"two files":   {map[string]string{"export.1.jsonl": splitChat, "export.jsonl": splitAgent + splitTool}, 1, 1},
		"three files": {map[string]string{"export.9.jsonl": splitChat, "export.10.jsonl": splitAgent, "export.jsonl": splitTool}, 1, 1},
		"background":  {map[string]string{"export.1.jsonl": splitTool, "export.2.jsonl": splitChat, "export.jsonl": splitAgent}, 1, 1},
		"two calls":   {map[string]string{"export.1.jsonl": splitChat, "export.2.jsonl": chatB + splitAgent, "export.jsonl": splitTool}, 2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			writeExport(t, home, tc.files)
			buildStore(t, filepath.Join(home, copilotDirName, costDBName))
			obs := collectObs(t, home)
			total, priced := sumCost(obs.Events)
			if len(obs.Events) != tc.calls || priced != tc.priced || total != 10441 {
				t.Errorf("%d events, %d priced, %d micro USD; want %d, %d, 10441", len(obs.Events), priced, total, tc.calls, tc.priced)
			}
			if len(obs.TurnContexts) != tc.calls {
				t.Errorf("turn contexts = %+v, want one for each call", obs.TurnContexts)
			}
		})
	}
}

// TestDeletedArchiveKeepsItsSummaryOut: the CLI keeps its archives, but a user can
// delete them. The export that continues still opens with the summary of a call
// that the ledger already has.
func TestDeletedArchiveKeepsItsSummaryOut(t *testing.T) {
	home := t.TempDir()
	writeExport(t, home, map[string]string{"export.1.jsonl": rollChat, "export.jsonl": rollSummary})
	dir := filepath.Join(home, copilotDirName, otelDirName)
	src := adapter.Source{Tool: model.ToolCopilot, Path: filepath.Join(dir, "export.jsonl")}
	first, err := Adapter{}.CollectIncremental(context.Background(), src, nil)
	if err != nil || len(first.Events) != 0 || first.Checkpoint == nil {
		t.Fatalf("first pass: err=%v events=%+v checkpoint=%v", err, first.Events, first.Checkpoint)
	}
	if err := os.Remove(filepath.Join(dir, "export.1.jsonl")); err != nil {
		t.Fatal(err)
	}
	cp := first.Checkpoint
	for _, body := range []string{"", rollSummary + strings.ReplaceAll(rollChat, "trace-r", "trace-s")} {
		writeExport(t, home, map[string]string{"export.jsonl": body})
		obs, err := Adapter{}.CollectIncremental(context.Background(), src, cp)
		if err != nil || obs.Checkpoint == nil {
			t.Fatalf("err=%v checkpoint=%v", err, obs.Checkpoint)
		}
		cp = obs.Checkpoint
		if want := strings.Count(body, `"chat"`); len(obs.Events) != want {
			t.Errorf("events = %+v, want %d new call", obs.Events, want)
		}
	}
}

// TestCacheWriteSplitWithExporterTotal: a total of input plus output says that
// the cache writes are inside the input. A larger total has room for them beside
// it, and the split of that exporter stays.
func TestCacheWriteSplitWithExporterTotal(t *testing.T) {
	span := func(total string) string {
		return `{"type":"span","traceId":"t","spanId":"s","name":"chat m","endTime":[1775934264,0],` +
			`"attributes":{"gen_ai.operation.name":"chat","gen_ai.response.model":"m","gen_ai.conversation.id":"c",` +
			`"gen_ai.usage.input_tokens":5122,"gen_ai.usage.output_tokens":3,` +
			`"gen_ai.usage.cache_read.input_tokens":1739,"gen_ai.usage.cache_write.input_tokens":3379,` +
			`"gen_ai.usage.total_tokens":` + total + `}}`
	}
	for total, input := range map[string]int64{"5125": 4, "8504": 3383} {
		evs := collectAll(t, writeOTEL(t, span(total)))
		if len(evs) != 1 || evs[0].InputTokens != input || evs[0].CacheCreationTokens != 3379 {
			t.Errorf("total %s: events = %+v, want input %d", total, evs, input)
		}
	}
}

// TestCheckpointDescribesTheFileThatWasRead: a rollover can put another file at
// the path at any time. The checkpoint must belong to the content that was read,
// or the size and time check skips the rest of the other file later.
func TestCheckpointDescribesTheFileThatWasRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "export.jsonl")
	bodies := []string{rollChat, rollChat + strings.ReplaceAll(rollChat, "chat-r", "chat-s")}
	calls := map[int64]int{int64(len(bodies[0])): 1, int64(len(bodies[1])): 2}
	swap := func(i int) {
		next := filepath.Join(dir, "next")
		if err := os.WriteFile(next, []byte(bodies[i%2]), 0o644); err != nil {
			t.Error(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Error(err)
		}
	}
	swap(0)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
				swap(i)
			}
		}
	}()
	defer func() { close(stop); <-done }()
	src := adapter.Source{Tool: model.ToolCopilot, Path: path}
	for range 5000 {
		obs, err := New().Collect(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if len(obs.Events) != calls[obs.Checkpoint.Size] {
			t.Fatalf("%d calls with a checkpoint of %d bytes", len(obs.Events), obs.Checkpoint.Size)
		}
	}
}
