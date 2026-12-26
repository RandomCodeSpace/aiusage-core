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
	// A checkpoint of v0.1.0 has no total.
	before.Checkpoint.State = "{}"
	if got := totals(collect(before.Checkpoint, migrated...).Events); fmt.Sprint(got) != "[410]" {
		t.Fatalf("after the migration, with a checkpoint of v0.1.0 = %v", got)
	}
	// Without a checkpoint nobody read the file, so all of it is new.
	if got := totals(collect(nil, migrated...).Events); fmt.Sprint(got) != "[210 310 410]" {
		t.Fatalf("first read = %v", got)
	}
}

// Codex compresses a rollout that is seven days old. The compressed file continues
// the checkpoint of the plain file, so the ledger still knows the requests that
// the migration gave a new time.
func TestMigratedAndCompressedRolloutDoesNotCountAgain(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	var cp *model.SourceCheckpoint
	poll := func(want string) {
		t.Helper()
		sources, err := Adapter{}.Discover(t.Context(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolCodex: home}})
		if err != nil || len(sources) != 1 {
			t.Fatalf("sources = %+v, %v", sources, err)
		}
		if cp != nil && cp.SourcePath != sources[0].Path {
			t.Fatalf("source path = %s, checkpoint of %s", sources[0].Path, cp.SourcePath)
		}
		obs, err := Adapter{}.CollectIncremental(t.Context(), sources[0], cp)
		if err != nil || fmt.Sprint(totals(obs.Events)) != want {
			t.Fatalf("totals = %v, %v, want %s", totals(obs.Events), err, want)
		}
		if obs.Checkpoint != nil {
			cp = obs.Checkpoint
		}
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	meta := `{"timestamp":"2026-09-01T00:00:00Z","type":"session_meta","payload":{"id":"a","source":{"subagent":{}}}}` + "\n"
	write(path, meta+tokenCount(1, 100, 0, 0, 10, 110)+"\n"+tokenCount(2, 200, 0, 0, 10, 320)+"\n")
	poll("[110 210]")

	migrated := meta + tokenCount(0, 200, 0, 0, 10, 320) + "\n"
	write(path+".zst", string(enc.EncodeAll([]byte(migrated), nil)))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	poll("[]")
	poll("[]")

	// Codex unpacks the file when the agent goes on.
	write(path, migrated+tokenCount(9, 300, 0, 0, 10, 630)+"\n")
	if err := os.Remove(path + ".zst"); err != nil {
		t.Fatal(err)
	}
	poll("[310]")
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

// collectAt writes content to path and collects it with cp.
func collectAt(t *testing.T, path string, cp *model.SourceCheckpoint, content string) adapter.Observation {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	obs, err := Adapter{}.CollectIncremental(context.Background(), adapter.Source{Path: path}, cp)
	if err != nil {
		t.Fatal(err)
	}
	return obs
}

// A checkpoint of v0.1.3 has no last usage and no fork state, and its reader did
// not know the usage of compactions. The file is read once more, with the same
// keys for the rows that the ledger already has.
func TestVersion1CheckpointReadsFileAgain(t *testing.T) {
	meta := `{"timestamp":"2026-09-01T00:00:00Z","type":"session_meta","payload":{"id":"child","forked_from_id":"parent","source":{"subagent":{}}}}` + "\n"
	start := `{"timestamp":"2026-09-01T00:00:03Z","type":"inter_agent_communication_metadata","payload":{"trigger_turn":true}}` + "\n"
	compacted := func(id string, input, output int) string {
		return fmt.Sprintf(`{"timestamp":"2026-09-01T00:00:05Z","type":"compacted","payload":{"latest_token_usage_record":{"response_id":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`+"\n", id, input, output, input+output)
	}
	first := tokenCount(1, 100, 0, 0, 10, 110) + "\n"
	for name, tc := range map[string]struct{ before, after, want string }{
		"repeated by a compaction": {first, first + compacted("r1", 100, 10), "[110]"},
		"inside the fork copy":     {meta + first, meta + first + tokenCount(2, 200, 0, 0, 20, 330) + "\n" + start + tokenCount(4, 300, 0, 0, 30, 660) + "\n", "[330]"},
		"unchanged file":           {first + compacted("r2", 500, 50), first + compacted("r2", 500, 50), "[110 550]"},
	} {
		path := filepath.Join(t.TempDir(), "rollout.jsonl")
		old := collectAt(t, path, nil, tc.before)
		cp := *old.Checkpoint
		cp.State = `{"version":1,"havePrev":true,"input":110,"total":110}`
		if tc.after == tc.before { // do not write the file again
			obs, err := Adapter{}.CollectIncremental(context.Background(), adapter.Source{Path: path}, &cp)
			if err != nil || fmt.Sprint(totals(obs.Events)) != tc.want {
				t.Fatalf("%s: totals = %v, %v, want %s", name, totals(obs.Events), err, tc.want)
			}
			// The new checkpoint closes the file again.
			obs, err = Adapter{}.CollectIncremental(context.Background(), adapter.Source{Path: path}, obs.Checkpoint)
			if err != nil || len(obs.Events) != 0 || obs.Checkpoint != nil {
				t.Errorf("%s: second read = %+v, %v", name, obs, err)
			}
			continue
		}
		got := collectAt(t, path, &cp, tc.after)
		if fmt.Sprint(totals(got.Events)) != tc.want {
			t.Fatalf("%s: totals = %v, want %s", name, totals(got.Events), tc.want)
		}
		if name == "repeated by a compaction" && got.Events[0].DedupKey != old.Events[0].DedupKey {
			t.Errorf("%s: the key changed", name)
		}
	}
}

func TestCumulativeCacheWriteSurvivesCheckpoint(t *testing.T) {
	record := func(second, input, output int) string {
		return fmt.Sprintf(`{"timestamp":"2026-09-01T00:00:%02dZ","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cache_write_input_tokens":40,"output_tokens":%d,"total_tokens":%d}}}}`, second, input, output, input+output)
	}
	got := collectParts(t, []string{record(1, 100, 10)}, []string{record(2, 150, 20)})
	if len(got) != 2 || got[1].InputTokens != 50 || got[1].CacheCreationTokens != 0 {
		t.Fatalf("events = %+v", got)
	}
}

func TestCompressedNameInUpperCase(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	path := filepath.Join(t.TempDir(), "rollout-1.jsonl.ZST")
	first := collectAt(t, path, nil, string(enc.EncodeAll([]byte(tokenCount(1, 100, 0, 0, 10, 110)+"\n"), nil)))
	// Compressed files are always read from the start, also after growth.
	first.Checkpoint.Offset = 1
	grown := strings.Repeat(" ", 4<<10) + tokenCount(1, 100, 0, 0, 10, 110) + "\n" + tokenCount(2, 200, 0, 0, 10, 320) + "\n"
	got := collectAt(t, path, first.Checkpoint, string(enc.EncodeAll([]byte(grown), nil)))
	if fmt.Sprint(totals(got.Events)) != "[110 210]" || got.Events[0].SessionID != "rollout-1" {
		t.Fatalf("events = %+v", got.Events)
	}
}
