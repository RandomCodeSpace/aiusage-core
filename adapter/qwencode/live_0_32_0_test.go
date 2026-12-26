package qwencode_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/qwencode"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// live0320Row is one request of the capture. Prompt, cached, output and total come
// from the counters that the model server reported, in request order. Reasoning is
// the writer's own estimate from the reasoning text, because this server reports no
// reasoning count.
type live0320Row struct {
	prompt, cached, output, reasoning, total int64
	source, time, id                         string
}

var live0320Rows = []live0320Row{
	{7744, 512, 130, 18, 7874, "main", "2026-12-26T18:53:12.741Z", "0c391746-b5ca-495d-85d7-b2e2b1e0271f"},
	{7891, 7680, 4, 0, 7895, "main", "2026-12-26T18:53:13.559Z", "76e7c941-26cb-4694-930b-c6ff6ab3636e"},
	// A side query of the harness. Versions before 0.28.6 did not record it.
	{1384, 0, 67, 31, 1451, "main", "2026-12-26T18:53:14.420Z", "e447a41a-a293-4dad-8763-5357d89db6f8"},
	{9286, 1408, 70, 33, 9356, "main", "2026-12-26T18:53:22.831Z", "51eda40a-12eb-4b99-a735-c6b629333960"},
	{11757, 9216, 152, 64, 11909, "main", "2026-12-26T18:53:24.255Z", "251efa49-d640-4b69-9df3-fbb31efcdf43"},
	{6313, 0, 114, 0, 6427, "Explore", "2026-12-26T18:53:25.575Z", "cbffe8ef-0474-4b68-9115-2aaebcf068a7"},
	{6444, 6272, 4, 0, 6448, "Explore", "2026-12-26T18:53:26.240Z", "e6525447-906f-4baf-84d1-f518b3195a53"},
	{11923, 11648, 4, 0, 11927, "main", "2026-12-26T18:53:27.029Z", "26026619-2350-4421-98d9-e6e34a444c57"},
	{1397, 1280, 60, 23, 1457, "main", "2026-12-26T18:53:27.812Z", "39fedd4b-2ca9-48ec-847c-61884ddd93a0"},
}

func checkLive0320(t *testing.T, obs adapter.Observation, want []live0320Row) (contexts int) {
	t.Helper()
	if len(obs.Events) != len(want) || len(obs.Activity) != 0 {
		t.Fatalf("events/activity = %d/%d, want %d/0", len(obs.Events), len(obs.Activity), len(want))
	}
	for i, w := range want {
		e := obs.Events[i]
		if e.InputTokens != w.prompt-w.cached || e.CacheReadTokens != w.cached || e.OutputTokens != w.output ||
			e.ReasoningTokens != w.reasoning || e.CacheCreationTokens != 0 || e.TotalTokens != w.total {
			t.Errorf("event %d counters = %d/%d/%d/%d/%d total %d, want %+v", i, e.InputTokens, e.CacheReadTokens,
				e.OutputTokens, e.ReasoningTokens, e.CacheCreationTokens, e.TotalTokens, w)
		}
		when, err := time.Parse(time.RFC3339Nano, w.time)
		if err != nil {
			t.Fatal(err)
		}
		if !e.EventTime.Equal(when) || e.MessageID != w.id || e.DedupKey != "qwen-code|"+w.id ||
			e.SessionID != "38724738-6677-412f-a7b7-30b65b5610b7" || e.Model != "deepseek-v4.1-flash" ||
			e.Tool != model.ToolQwenCode || e.Kind != model.KindUsage {
			t.Errorf("event %d has the wrong identity: %+v", i, e)
		}
		if e.Provider != "" || e.ServiceTier != "" || e.Project != "" || e.CostMicroUSD != nil || e.PriceSource != "" {
			t.Errorf("event %d has invented attribution: %+v", i, e)
		}
		if w.source == "main" {
			continue
		}
		if contexts >= len(obs.TurnContexts) {
			t.Fatalf("event %d has no agent context", i)
		}
		c := obs.TurnContexts[contexts]
		if c.UsageDedupKey != e.DedupKey || c.Dimension != model.DimensionAgent || c.Value != w.source {
			t.Errorf("event %d context = %+v, want agent %s", i, c, w.source)
		}
		contexts++
	}
	if len(obs.TurnContexts) != contexts {
		t.Fatalf("contexts = %d, want %d", len(obs.TurnContexts), contexts)
	}
	return contexts
}

// TestLive0320ReplayAndGrowth reads both states of one session: a turn with a file
// read, and a resume that runs a subagent. The error ledger, which 0.32.0 writes in
// the same directory, holds no usage and must not become a source.
func TestLive0320ReplayAndGrowth(t *testing.T) {
	for _, key := range []string{qwencode.HomeEnv, qwencode.RuntimeDirEnv} {
		t.Setenv(key, "")
	}
	ctx := context.Background()
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", "live-0.32.0", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before, after := read("before.jsonl"), read("after.jsonl")
	if !bytes.HasPrefix(after, before) || len(after) <= len(before) {
		t.Fatal("the capture states are not appended growth")
	}
	home := t.TempDir()
	usage := filepath.Join(home, ".qwen", "usage")
	if err := os.MkdirAll(usage, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, body []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(usage, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("token-usage-2026-12.jsonl", before)
	write("api-errors-2026-12.jsonl", read("api-errors.jsonl"))

	a := qwencode.Adapter{}
	srcs, err := a.Discover(ctx, adapter.DiscoverConfig{Home: home})
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %d, error = %v; want only the usage ledger", len(srcs), err)
	}
	src := srcs[0]
	ledger, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ledger.Close(); err != nil {
			t.Error(err)
		}
	})
	apply := func(obs adapter.Observation, want store.Applied) {
		t.Helper()
		got, err := ledger.ApplyBatch(ctx, store.ObservationBatch{
			Events: obs.Events, Activity: obs.Activity, TurnContexts: obs.TurnContexts,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("inserted %+v, want %+v", got, want)
		}
	}
	var cp *model.SourceCheckpoint
	step := func(rows []live0320Row) {
		t.Helper()
		obs, err := a.CollectIncremental(ctx, src, cp)
		if err != nil || obs.Checkpoint == nil {
			t.Fatalf("read: checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
		}
		contexts := checkLive0320(t, obs, rows)
		apply(obs, store.Applied{Events: len(rows), TurnContexts: contexts})
		cp = obs.Checkpoint
		again, err := a.CollectIncremental(ctx, src, cp)
		if err != nil || len(again.Events)+len(again.TurnContexts) != 0 || again.Checkpoint != nil {
			t.Fatalf("unchanged read: events=%d, checkpoint=%t, error=%v", len(again.Events), again.Checkpoint != nil, err)
		}
		full, err := a.Collect(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		apply(full, store.Applied{})
	}
	step(live0320Rows[:3])
	write("token-usage-2026-12.jsonl", after)
	step(live0320Rows[3:])

	full, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if got := checkLive0320(t, full, live0320Rows); got != 2 {
		t.Fatalf("agent contexts = %d, want 2", got)
	}
}
