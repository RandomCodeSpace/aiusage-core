package codex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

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

// Codex rewrites an old sub-agent rollout: it drops the part before the newest
// compaction and sets each time to the time of the session.
func TestMigratedRolloutDoesNotCountAgain(t *testing.T) {
	meta := `{"timestamp":"2026-09-01T00:00:00Z","type":"session_meta","payload":{"id":"a","source":{"subagent":{}}}}`
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	collect := func(cp *model.SourceCheckpoint, lines ...string) adapter.Observation {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		obs, err := Adapter{}.CollectIncremental(context.Background(), adapter.Source{Path: path}, cp)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	before := collect(nil, meta, tokenCount(1, 100, 0, 0, 10, 110), tokenCount(2, 200, 0, 0, 10, 320), tokenCount(3, 300, 0, 0, 10, 630))
	if fmt.Sprint(totals(before.Events)) != "[110 210 310]" {
		t.Fatalf("before = %v", totals(before.Events))
	}
	// The last record is new: a resumed agent wrote it after the migration.
	migrated := []string{meta, tokenCount(0, 200, 0, 0, 10, 320), tokenCount(0, 300, 0, 0, 10, 630), tokenCount(9, 400, 0, 0, 10, 1040)}
	if got := totals(collect(before.Checkpoint, migrated...).Events); fmt.Sprint(got) != "[410]" {
		t.Fatalf("after the migration = %v", got)
	}
	// Without a checkpoint nobody read the file, so all of it is new.
	if got := totals(collect(nil, migrated...).Events); fmt.Sprint(got) != "[210 310 410]" {
		t.Fatalf("first read = %v", got)
	}
}

func TestDamagedRolloutHasLimits(t *testing.T) {
	defer func(r int, d int64) { maxRecord, maxDecoded = r, d }(maxRecord, maxDecoded)
	maxRecord = 1 << 20
	first, second := tokenCount(1, 100, 0, 0, 10, 110), tokenCount(2, 200, 0, 0, 10, 320)
	body := first + "\n" + strings.Repeat("x", 3<<20) + "\n" + second + "\n"
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	for name, content := range map[string][]byte{"rollout.jsonl": []byte(body), "rollout.jsonl.zst": enc.EncodeAll([]byte(body), nil)} {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
		// The long record is reported and does not hide the record after it.
		maxDecoded = 1 << 30
		obs, err := Adapter{}.Collect(context.Background(), adapter.Source{Path: path})
		if err == nil || fmt.Sprint(totals(obs.Events)) != "[110 210]" {
			t.Fatalf("%s = %v, %v", name, totals(obs.Events), err)
		}
		// A file above the limit gives no checkpoint, so the loss stays visible.
		maxDecoded = 1 << 20
		obs, err = Adapter{}.Collect(context.Background(), adapter.Source{Path: path})
		if strings.HasSuffix(name, ".zst") && (err == nil || obs.Checkpoint != nil) {
			t.Fatalf("limit: checkpoint %v, error %v", obs.Checkpoint, err)
		}
	}
}
