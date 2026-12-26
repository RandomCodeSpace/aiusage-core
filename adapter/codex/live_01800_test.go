package codex

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
	"github.com/klauspost/compress/zstd"
)

// The accounting fields and timestamps are from a 0.180.0 Linux amd64 rollout,
// captured on 2026-12-26. Content and operational metadata were removed. The
// expected values come from the writer's token_usage_record of each response.
// The rollout also holds a context estimate after a compaction and a repeated
// token_count. Neither is a request.
func TestLive01800Replay(t *testing.T) {
	fixture, err := os.ReadFile("testdata/live-0.180.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(fixture, []byte("\n"))
	home := t.TempDir()
	const name = "rollout-2026-12-26T08-24-56-01a2b173-f681-7621-ae07-6048a9ca93ba"
	path := filepath.Join(home, "sessions", "2026", "12", "26", name+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Join(lines[:5], nil), 0600); err != nil {
		t.Fatal(err)
	}
	a := Adapter{}
	ctx := context.Background()
	discover := func() adapter.Source {
		t.Helper()
		sources, err := a.Discover(ctx, adapter.DiscoverConfig{Overrides: map[string]string{model.ToolCodex: home}})
		if err != nil || len(sources) != 1 {
			t.Fatalf("discover = %+v, %v", sources, err)
		}
		return sources[0]
	}
	src := discover()
	first, err := a.Collect(ctx, src)
	if err != nil || len(first.Events) != 1 || len(first.Activity) != 1 || first.Checkpoint == nil {
		t.Fatalf("first = %+v, %v", first, err)
	}
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	apply := func(obs adapter.Observation, events, calls int) {
		t.Helper()
		got, err := ledger.ApplyBatch(ctx, store.ObservationBatch{Events: obs.Events, Activity: obs.Activity, Checkpoint: obs.Checkpoint})
		if err != nil || got.Events != events || got.Activity != calls {
			t.Fatalf("apply = %+v, %v", got, err)
		}
	}
	apply(first, 1, 1)
	apply(first, 0, 0)
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	delta, err := a.CollectIncremental(ctx, src, first.Checkpoint)
	if err != nil || len(delta.Events) != 4 || len(delta.Activity) != 1 || delta.Checkpoint == nil {
		t.Fatalf("delta = %+v, %v", delta, err)
	}
	apply(delta, 4, 1)
	full, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(full.Events, append(first.Events, delta.Events...)) || !reflect.DeepEqual(full.Activity, append(first.Activity, delta.Activity...)) {
		t.Fatal("full and incremental observations differ")
	}
	apply(full, 0, 0)

	want := []struct {
		at      string
		buckets [5]int64 // input, cache read, output, reasoning, total
	}{
		{"2026-12-26T08:25:07.14Z", [5]int64{18250, 0, 154, 0, 18404}},
		{"2026-12-26T09:58:02.753Z", [5]int64{1492, 242580, 1530, 39, 245602}},
		{"2026-12-26T09:59:16.222Z", [5]int64{1570, 244069, 3121, 0, 248760}}, // compaction
		{"2026-12-26T09:59:20.005Z", [5]int64{21594, 0, 86, 0, 21680}},
		{"2026-12-26T11:12:07.664Z", [5]int64{2155, 117461, 454, 97, 120070}},
	}
	session := "2026/12/26/" + name
	check := func(events []model.UsageEvent, source string) {
		t.Helper()
		if len(events) != len(want) {
			t.Fatalf("events = %+v", events)
		}
		for i, e := range events {
			got := [5]int64{e.InputTokens, e.CacheReadTokens, e.OutputTokens, e.ReasoningTokens, e.TotalTokens}
			if got != want[i].buckets || e.CacheCreationTokens != 0 || e.EventTime.Format(time.RFC3339Nano) != want[i].at ||
				e.Model != "gpt-6.3-astra" || e.Provider != model.ProviderOpenAI || e.SessionID != session ||
				e.SourcePath != source || e.CostMicroUSD != nil {
				t.Fatalf("event %d = %+v", i, e)
			}
		}
	}
	check(full.Events, path)
	const compaction = "codex|response|resp_063f12a04fdaf4b5016b2f8fab28dc87d09b88caf369b97d98"
	if got := full.Events[2].DedupKey; got != compaction {
		t.Fatalf("compaction key = %s", got)
	}
	calls := []string{"codex|call|call_deec1076688b41848c121555956e28f3", "codex|call|call_7b13388954f84b2b8ed38b3aa21e2815"}
	for i, call := range full.Activity {
		if call.Name != "exec" || call.DedupKey != calls[i] || call.UsageDedupKey != "" || call.SessionID != session {
			t.Fatalf("unattributed call = %+v", call)
		}
	}
	idle, err := a.CollectIncremental(ctx, src, delta.Checkpoint)
	if err != nil || len(idle.Events) != 0 || len(idle.Activity) != 0 {
		t.Fatalf("unchanged = %+v, %v", idle, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, fixture) {
		t.Fatal("collection changed source bytes")
	}

	// Codex later replaces the rollout with a zstd file of the same content.
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	compressed := enc.EncodeAll(fixture, nil)
	if err := os.WriteFile(path+".zst", compressed, 0600); err != nil {
		t.Fatal(err)
	}
	if got := discover(); got.Path != path {
		t.Fatalf("plain sibling must win: %+v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	src = discover()
	packed, err := a.CollectIncremental(ctx, src, nil)
	if err != nil || len(packed.Activity) != 2 || packed.Checkpoint == nil {
		t.Fatalf("compressed = %+v, %v", packed, err)
	}
	check(packed.Events, path+".zst")
	apply(packed, 0, 0)
	idle, err = a.CollectIncremental(ctx, src, packed.Checkpoint)
	if err != nil || len(idle.Events) != 0 {
		t.Fatalf("unchanged compressed = %+v, %v", idle, err)
	}
}
