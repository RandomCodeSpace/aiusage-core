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
