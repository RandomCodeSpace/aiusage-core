package store_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

func makeBenchEvents(n int, start time.Time, keyPrefix string) []model.UsageEvent {
	tools := []string{model.ToolClaudeCode, model.ToolCodex, model.ToolOpenCode, model.ToolCopilot, model.ToolQwenCode}
	models := []string{"claude-sonnet-4-6", "gpt-5-codex", "claude-opus-4-7", "gemini-2.5-pro", "qwen3-coder"}
	providers := []string{model.ProviderAnthropic, model.ProviderOpenAI, model.ProviderAnthropic, model.ProviderGoogle, ""}
	evs := make([]model.UsageEvent, n)
	for i := 0; i < n; i++ {
		t := start.Add(time.Duration(i*37) * time.Second)
		evs[i] = model.UsageEvent{
			Tool:                tools[i%len(tools)],
			Model:               models[i%len(models)],
			Provider:            providers[i%len(providers)],
			SessionID:           fmt.Sprintf("sess-%04d", i%250),
			Project:             fmt.Sprintf("/work/proj-%02d", i%12),
			EventTime:           t,
			ObservedTime:        t.Add(time.Second),
			InputTokens:         1200 + int64(i%500),
			OutputTokens:        300 + int64(i%200),
			CacheCreationTokens: 100,
			CacheReadTokens:     4000,
			ReasoningTokens:     50,
			TotalTokens:         5600 + int64(i%700),
			SourcePath:          fmt.Sprintf("/src/file-%02d.jsonl", i%10),
			DedupKey:            fmt.Sprintf("%s|%07d", keyPrefix, i),
			Kind:                model.KindUsage,
		}
		if i%5 != 0 {
			src := "embedded-2026-08-16"
			if i%10 == 1 {
				src = "copilot-nano-aiu"
			}
			evs[i].SetCost(2500+int64(i%1000), src)
		}
	}
	return evs
}

func seedPopulatedStore(b *testing.B, rows, activityKeys int) (*store.Ledger, string, time.Time) {
	b.Helper()
	path := filepath.Join(b.TempDir(), "bench.db")
	st, err := store.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	evs := makeBenchEvents(rows, start, "seed")
	ctx := context.Background()
	for i := 0; i < len(evs); i += 5000 {
		end := min(i+5000, len(evs))
		if _, err := st.InsertEvents(ctx, evs[i:end]); err != nil {
			b.Fatal(err)
		}
	}
	if activityKeys > 0 {
		acts := make([]model.ActivityEvent, 0, activityKeys)
		for i := 0; i < activityKeys; i++ {
			t := start.Add(time.Duration(i*37) * time.Second)
			acts = append(acts, model.ActivityEvent{
				Tool:          model.ToolClaudeCode,
				Kind:          model.ActivityTool,
				Name:          "Read",
				SessionID:     fmt.Sprintf("sess-%04d", i%250),
				Project:       fmt.Sprintf("/work/proj-%02d", i%12),
				Model:         "claude-sonnet-4-6",
				EventTime:     t,
				ObservedTime:  t.Add(time.Second),
				UsageDedupKey: fmt.Sprintf("seed|%07d", i%rows),
				TurnSeq:       0,
				CallsInTurn:   1,
				DedupKey:      fmt.Sprintf("act|%07d", i),
			})
		}
		if _, err := st.ApplyObservation(ctx, nil, acts, nil); err != nil {
			b.Fatal(err)
		}
	}
	return st, path, start
}

func BenchmarkStoreOpen(b *testing.B) {
	b.Run("fresh_db", func(b *testing.B) {
		dir := b.TempDir()
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			i++
			st, err := store.Open(filepath.Join(dir, fmt.Sprintf("fresh-%d.db", i)))
			if err != nil {
				b.Fatal(err)
			}
			st.Close()
		}
	})

	_, existingPath, _ := seedPopulatedStore(b, 1000, 0)
	b.Run("existing_rw", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			st, err := store.Open(existingPath)
			if err != nil {
				b.Fatal(err)
			}
			st.Close()
		}
	})
	b.Run("existing_ro", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			r, err := store.OpenReadOnly(existingPath)
			if err != nil {
				b.Fatal(err)
			}
			r.Close()
		}
	})
}

func BenchmarkStoreApplyBatches(b *testing.B) {
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		sources, total int
	}{
		{"256_single_event_sources", 256, 256},
		{"1k_10sources", 10, 1000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			iter := 0
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				iter++
				st, err := store.Open(filepath.Join(b.TempDir(), "batch.db"))
				if err != nil {
					b.Fatal(err)
				}
				evs := makeBenchEvents(tc.total, start, fmt.Sprintf("it%d", iter))
				per := tc.total / tc.sources
				batches := make([]store.ObservationBatch, tc.sources)
				for s := 0; s < tc.sources; s++ {
					batches[s] = store.ObservationBatch{
						Events: evs[s*per : (s+1)*per],
						Checkpoint: &model.SourceCheckpoint{
							Tool: model.ToolClaudeCode, SourcePath: fmt.Sprintf("/src/s%d.jsonl", s),
							Size: int64(per * 256), MTimeNS: 1786855000000000000,
						},
					}
				}
				b.StartTimer()
				res, err := st.ApplyBatches(ctx, batches)
				if err != nil || len(res) != tc.sources {
					b.Fatalf("ApplyBatches: err=%v len=%d", err, len(res))
				}
				b.StopTimer()
				st.Close()
			}
		})
	}
}

func BenchmarkStoreEnsureRollup(b *testing.B) {
	st, path, _ := seedPopulatedStore(b, 20000, 10000)
	ctx := context.Background()

	b.Run("steady_check_20k_10k_act", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			rebuilt, err := st.EnsureRollup(ctx)
			if err != nil || rebuilt {
				b.Fatalf("rebuilt=%v err=%v", rebuilt, err)
			}
		}
	})

	b.Run("verify_20k_10k_act", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, err := store.Verify(ctx, path)
			if err != nil || v.State != store.VerificationOK {
				b.Fatalf("verify: state=%s err=%v", v.State, err)
			}
		}
	})
}

func BenchmarkStoreQueries20k(b *testing.B) {
	_, path, start := seedPopulatedStore(b, 20000, 0)
	reader, err := store.OpenReadOnly(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { reader.Close() })
	ctx := context.Background()
	alignedUntil := start.AddDate(0, 0, 8)
	exactUntil := alignedUntil.Add(-17 * time.Second)

	for _, q := range []struct {
		name string
		f    store.Filter
	}{
		{"summarize_aligned_day", store.Filter{Since: start, Until: alignedUntil, GroupBy: []string{"day"}}},
		{"summarize_exact_end_model", store.Filter{Since: start, Until: exactUntil, GroupBy: []string{"model"}}},
		{"summarize_multi_dim", store.Filter{Since: start, Until: alignedUntil, GroupBy: []string{"day", "tool", "model"}}},
	} {
		b.Run(q.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				sum, err := reader.Summarize(ctx, q.f)
				if err != nil || sum.Totals.Events == 0 {
					b.Fatalf("summarize: err=%v events=%d", err, sum.Totals.Events)
				}
			}
		})
	}

	b.Run("unpriced_groups", func(b *testing.B) {
		f := store.Filter{Since: start, Until: alignedUntil, GroupBy: []string{"day", "tool"}}
		b.ReportAllocs()
		for b.Loop() {
			g, err := reader.UnpricedGroups(ctx, f)
			if err != nil || len(g) == 0 {
				b.Fatalf("unpriced: err=%v len=%d", err, len(g))
			}
		}
	})

	b.Run("list_events_keyset_5k", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var afterID int64
			total := 0
			for total < 5000 {
				page, err := reader.ListEvents(ctx, store.Filter{}, store.WithKeyset(afterID, 1000))
				if err != nil || len(page) == 0 {
					b.Fatalf("list: err=%v len=%d", err, len(page))
				}
				total += len(page)
				afterID = page[len(page)-1].ID
			}
		}
	})
}
