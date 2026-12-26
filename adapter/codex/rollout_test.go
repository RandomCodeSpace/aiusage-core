package codex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

func tokenCount(second int, input, cached, cacheWrite, output, cumulative int64) string {
	return fmt.Sprintf(`{"timestamp":"2026-09-01T00:00:%02dZ","type":"event_msg","payload":{"type":"token_count","info":{`+
		`"total_token_usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d},`+
		`"last_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`,
		second, cumulative, cumulative, input, cached, cacheWrite, output, input+output)
}

// collectParts appends each part to one rollout and collects after each, with
// the checkpoint of the part before.
func collectParts(t *testing.T, parts ...[]string) []model.UsageEvent {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	var (
		content string
		events  []model.UsageEvent
		cp      *model.SourceCheckpoint
	)
	for _, part := range parts {
		content += strings.Join(part, "\n") + "\n"
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		obs, err := Adapter{}.CollectIncremental(context.Background(), adapter.Source{Path: path}, cp)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, obs.Events...)
		cp = obs.Checkpoint
	}
	return events
}

func totals(events []model.UsageEvent) (out []int64) {
	for _, e := range events {
		out = append(out, e.TotalTokens)
	}
	return out
}

func TestRepeatedTokenCountAfterCheckpoint(t *testing.T) {
	got := collectParts(t,
		[]string{tokenCount(1, 100, 0, 0, 10, 110)},
		[]string{tokenCount(2, 100, 0, 0, 10, 110), tokenCount(3, 100, 0, 0, 10, 220)},
	)
	if fmt.Sprint(totals(got)) != "[110 110]" {
		t.Fatalf("totals = %v", totals(got))
	}
}

func TestCacheWriteIsNotInput(t *testing.T) {
	got := collectParts(t, []string{tokenCount(1, 100, 60, 30, 10, 110)})
	if len(got) != 1 || got[0].InputTokens != 10 || got[0].CacheReadTokens != 60 || got[0].CacheCreationTokens != 30 || got[0].TotalTokens != 110 {
		t.Fatalf("events = %+v", got)
	}
}

// A compacted record can repeat a request that a token_count already counted.
func TestCompactionSkipsCountedResponse(t *testing.T) {
	got := collectParts(t,
		[]string{tokenCount(1, 100, 0, 0, 10, 110)},
		[]string{`{"timestamp":"2026-09-01T00:00:02Z","type":"compacted","payload":{"latest_token_usage_record":{"response_id":"resp_1","usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`},
	)
	if fmt.Sprint(totals(got)) != "[110]" {
		t.Fatalf("totals = %v", totals(got))
	}
}

// Codex 0.144 to 0.151 wrote the parent history into a forked sub-agent rollout
// with new timestamps, so the parent requests counted again.
func TestForkedSubagentSkipsInheritedUsage(t *testing.T) {
	meta := `{"timestamp":"2026-09-01T00:00:00Z","type":"session_meta","payload":{"id":"child","forked_from_id":"parent","source":{"subagent":{}}}}`
	start := `{"timestamp":"2026-09-01T00:00:03Z","type":"inter_agent_communication_metadata","payload":{"trigger_turn":true}}`
	inherited := []string{meta, tokenCount(1, 100, 0, 0, 10, 110), tokenCount(2, 200, 0, 0, 20, 330)}
	own := []string{start, tokenCount(4, 300, 0, 0, 30, 660)}

	if got := collectParts(t, append(inherited, own...)); fmt.Sprint(totals(got)) != "[330]" {
		t.Fatalf("totals = %v", totals(got))
	}
	// A user fork has no agent message. Nothing is dropped.
	user := strings.Replace(meta, `{"subagent":{}}`, `"cli"`, 1)
	if got := collectParts(t, []string{user, inherited[1], inherited[2]}); fmt.Sprint(totals(got)) != "[110 220]" {
		t.Fatalf("user fork totals = %v", totals(got))
	}
	// Without an agent message the end of the history is unknown: keep it.
	if got := collectParts(t, inherited, []string{tokenCount(4, 300, 0, 0, 30, 660)}); fmt.Sprint(totals(got)) != "[110 220 330]" {
		t.Fatalf("no boundary totals = %v", totals(got))
	}
}
