package pi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The real programs wrote these two fixtures. A local stub answered them and
// reported prompt_tokens 1000 (cached_tokens 600, cache_write_tokens 100),
// completion_tokens 500 (reasoning_tokens 120) and total_tokens 1500. The
// counters are not from a provider.

// TestWriter1120ReasoningIsInsideOutput: Pi stores the count as reasoning.
func TestWriter1120ReasoningIsInsideOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.jsonl")
	liveWrite(t, path, mustReadLivePath(t, filepath.Join("testdata", "pi-1.12.0", "writer-1.12.0-reasoning.jsonl")))
	obs, err := NewPi().Collect(context.Background(), adapter.Source{Tool: model.ToolPi, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	checkWriterReasoning(t, NewPi(), obs, "pi|8d65bb22|371c81fed8bbd0f57ddef677")
}

// TestWriter20261221ReasoningIsInsideOutput: OpenClaw stores it as
// reasoningTokens.
func TestWriter20261221ReasoningIsInsideOutput(t *testing.T) {
	db, src := openClawDB(t)
	execFixture(t, db, "schema.sql", "writer-2026.12.21-reasoning.sql")
	checkWriterReasoning(t, NewOpenClaw(), collectDBStep(t, src, nil), "openclaw|fda30234-7ac6-49fa-b7a0-2369762a5287|951716bb53f2172f020ba8a1")
}

func checkWriterReasoning(t *testing.T, a adapter.Adapter, obs adapter.Observation, key string) {
	t.Helper()
	if len(obs.Events) != 1 {
		t.Fatalf("usage rows = %d, want 1", len(obs.Events))
	}
	e := obs.Events[0]
	if e.DedupKey != key || e.Provider != "stub" || e.Model != "stub-model" || e.MessageID != "chatcmpl-stub-1" {
		t.Errorf("identity = %+v, want key %s", e, key)
	}
	if e.InputTokens != 300 || e.CacheReadTokens != 600 || e.CacheCreationTokens != 100 ||
		e.OutputTokens != 500 || e.ReasoningTokens != 120 || e.TotalTokens != 1500 {
		t.Errorf("counters = %+v", e)
	}
	// The four buckets give the total of the server. The reasoning tokens are a
	// part of the output, because they do not raise the total to 1620.
	if sum := e.InputTokens + e.CacheReadTokens + e.CacheCreationTokens + e.OutputTokens; sum != 1500 {
		t.Errorf("sum without reasoning = %d, want 1500", sum)
	}
	if got := a.Capabilities().Reasoning; got != model.ReasoningReportSubset {
		t.Errorf("declared reasoning = %v, want subset", got)
	}
}
