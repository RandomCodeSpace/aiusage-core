package pricing_test

import (
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/pricing"
)

func BenchmarkNew(b *testing.B) {
	_ = pricing.New(pricing.Options{})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		e := pricing.New(pricing.Options{})
		if e.Revision() == "" {
			b.Fatal("empty revision")
		}
	}
}

func BenchmarkPriceEvent(b *testing.B) {
	eng := pricing.New(pricing.Options{
		Overrides: map[string]pricing.Rates{
			"custom-override-model": {Input: 2e-6, Output: 10e-6},
			"claude-sonnet-4-5":     {Output: 12e-6},
		},
	})
	cases := []struct {
		name   string
		ev     model.UsageEvent
		wantOK bool
	}{
		{
			name: "hit_litellm",
			ev: model.UsageEvent{
				Tool: model.ToolClaudeCode, Provider: model.ProviderAnthropic,
				Model: "claude-sonnet-4-6", InputTokens: 4000, OutputTokens: 800,
				CacheReadTokens: 12000, CacheCreationTokens: 1500,
				CacheTTL: model.CacheWriteTTL{Ephemeral5m: 1000, Ephemeral1h: 500},
			},
			wantOK: true,
		},
		{
			name: "hit_provider_scoped_modelsdev",
			ev: model.UsageEvent{
				Tool: model.ToolOpenCode, Provider: "opencode",
				Model: "big-pickle", InputTokens: 3000, OutputTokens: 400,
			},
			wantOK: true,
		},
		{
			name: "hit_long_context",
			ev: model.UsageEvent{
				Tool: model.ToolClaudeCode, Provider: model.ProviderAnthropic,
				Model: "claude-4-sonnet-20250514", InputTokens: 50000, OutputTokens: 2000,
				CacheReadTokens: 180000,
			},
			wantOK: true,
		},
		{
			name: "hit_partial_override",
			ev: model.UsageEvent{
				Tool: model.ToolClaudeCode, Provider: model.ProviderAnthropic,
				Model: "claude-sonnet-4-5", InputTokens: 2000, OutputTokens: 500,
			},
			wantOK: true,
		},
		{
			name: "miss_unknown",
			ev: model.UsageEvent{
				Tool: model.ToolQwenCode, Provider: "ollama",
				Model: "local-unlisted-model-99b", InputTokens: 5000, OutputTokens: 500,
			},
			wantOK: false,
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _, ok := eng.PriceEvent(tc.ev)
				if ok != tc.wantOK {
					b.Fatalf("ok=%v want %v", ok, tc.wantOK)
				}
			}
		})
	}
}

func BenchmarkPriceStoredEvent(b *testing.B) {
	eng := pricing.New(pricing.Options{})
	evNoCW := model.UsageEvent{
		Tool: model.ToolCodex, Provider: model.ProviderOpenAI,
		Model: "gpt-5", InputTokens: 4000, OutputTokens: 600, CacheReadTokens: 8000,
	}
	evWithCW := model.UsageEvent{
		Tool: model.ToolClaudeCode, Provider: model.ProviderAnthropic,
		Model: "claude-sonnet-4-6", InputTokens: 4000, OutputTokens: 600,
		CacheCreationTokens: 2000,
	}
	b.Run("no_cache_write", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, _ = eng.PriceStoredEvent(evNoCW)
		}
	})
	b.Run("with_cache_write", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, _ = eng.PriceStoredEvent(evWithCW)
		}
	})
}
