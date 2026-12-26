package agy

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// live164Conversation is the replaced conversation id of the 1.6.4 capture. The
// stream and the transcript describe the same two calls.
const live164Conversation = "99999999-1640-4000-8000-000000000001"

func fixtureLines(t *testing.T, name string, first, last int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(bytes.Join(bytes.SplitAfter(b, []byte("\n"))[first:last], nil))
}

func writeTranscript(t *testing.T, root, conversation, content string) string {
	t.Helper()
	path := transcriptPath(root, conversation)
	return writeFile(t, filepath.Dir(path), filepath.Base(path), content)
}

func collectRoot(t *testing.T, root string) (events []model.UsageEvent, snapshots []model.AggregateSnapshot) {
	t.Helper()
	srcs, err := New().Discover(context.Background(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolAgy: root}})
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range srcs {
		obs, err := New().Collect(context.Background(), src)
		if err != nil {
			t.Fatalf("collect %s: %v", src.Path, err)
		}
		events = append(events, obs.Events...)
		snapshots = append(snapshots, obs.Snapshots...)
	}
	return events, snapshots
}

// TestCollectLive164Stream: the second call reads 11,903 tokens from the cache
// beside an input of 2,777, so the cache reads are not a part of the input.
func TestCollectLive164Stream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.jsonl")
	src := adapter.Source{Tool: model.ToolAgy, Class: model.Aggregate, Path: path}
	var cp *model.SourceCheckpoint
	for _, step := range []struct {
		lines                          int
		in, cache, out, thought, total int64
	}{
		{5, 13960, 0, 503, 499, 14463},
		{11, 16737, 11903, 530, 522, 29170},
	} {
		writeFile(t, filepath.Dir(path), filepath.Base(path), fixtureLines(t, "live-1.6.4.jsonl", 0, step.lines))
		obs, err := Adapter{}.CollectIncremental(context.Background(), src, cp)
		if err != nil || len(obs.Snapshots) != 1 || obs.Checkpoint == nil {
			t.Fatalf("collect = %+v, %v", obs, err)
		}
		s := obs.Snapshots[0]
		if s.InputTokens != step.in || s.CacheReadTokens != step.cache || s.OutputTokens != step.out ||
			s.ReasoningTokens != step.thought || s.TotalTokens != step.total {
			t.Errorf("usage = %+v, want %+v", s, step)
		}
		if s.Model != "gemini-4-hydrogen-high" || s.Provider != model.ProviderGoogle || s.Key != live164Conversation || s.SessionID != live164Conversation {
			t.Errorf("identity = %q %q %q %q", s.Model, s.Provider, s.Key, s.SessionID)
		}
		cp = obs.Checkpoint
		again, err := Adapter{}.CollectIncremental(context.Background(), src, cp)
		if err != nil || len(again.Snapshots) != 0 || again.Checkpoint != nil {
			t.Fatalf("unchanged stream = %+v, %v", again, err)
		}
	}
}

// TestCollectLive164Transcript replays the transcript that the CLI wrote itself.
func TestCollectLive164Transcript(t *testing.T) {
	root := t.TempDir()
	want := []model.UsageEvent{
		{
			InputTokens: 13960, OutputTokens: 503, TotalTokens: 14463,
			RequestID: "response-1", DedupKey: "agy|response-1",
			EventTime: time.Date(2026, 12, 26, 18, 51, 33, 0, time.UTC),
		},
		{
			InputTokens: 2777, CacheReadTokens: 11903, OutputTokens: 27, TotalTokens: 14707,
			RequestID: "response-2", DedupKey: "agy|response-2",
			EventTime: time.Date(2026, 12, 26, 18, 51, 50, 0, time.UTC),
		},
	}
	var cp *model.SourceCheckpoint
	for turn, lines := range []int{2, 5} {
		path := writeTranscript(t, root, live164Conversation, fixtureLines(t, "transcript-1.6.4.jsonl", 0, lines))
		// The CLI cuts the copy in chunks at a byte count, not at a line end.
		writeFile(t, filepath.Join(filepath.Dir(path), chunksDir, "transcript_full"), "00000001.jsonl", `cut","input_tokens":9}`)
		srcs, err := New().Discover(context.Background(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolAgy: root}})
		if err != nil || len(srcs) != 1 || srcs[0].Class != model.EventLevel {
			t.Fatalf("sources = %+v, %v, want the transcript only", srcs, err)
		}
		obs, err := Adapter{}.CollectIncremental(context.Background(), srcs[0], cp)
		if err != nil || len(obs.Events) != turn+1 || len(obs.Snapshots) != 0 || obs.Checkpoint == nil {
			t.Fatalf("turn %d = %+v, %v", turn, obs, err)
		}
		for i, e := range obs.Events {
			w := want[i]
			if e.InputTokens != w.InputTokens || e.CacheReadTokens != w.CacheReadTokens || e.OutputTokens != w.OutputTokens ||
				e.TotalTokens != w.TotalTokens || e.RequestID != w.RequestID || e.DedupKey != w.DedupKey || !e.EventTime.Equal(w.EventTime) {
				t.Errorf("event %d = %+v, want %+v", i, e, w)
			}
			if e.Tool != model.ToolAgy || e.Model != "gemini-4-hydrogen-high" || e.Provider != model.ProviderGoogle || e.SessionID != live164Conversation {
				t.Errorf("identity = %q %q %q %q", e.Tool, e.Model, e.Provider, e.SessionID)
			}
			if strings.Contains(e.Raw, "redacted") {
				t.Errorf("raw audit payload retained content: %s", e.Raw)
			}
		}
		cp = obs.Checkpoint
		again, err := Adapter{}.CollectIncremental(context.Background(), srcs[0], cp)
		if err != nil || len(again.Events) != 0 || again.Checkpoint != nil {
			t.Fatalf("unchanged transcript = %+v, %v", again, err)
		}
	}
}

// TestStreamAndTranscriptCountOnce: a captured stream repeats the calls of its
// transcript. It counts only when the transcript has no countable record, which
// is every version before 1.6.4.
func TestStreamAndTranscriptCountOnce(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "capture.jsonl", fixtureLines(t, "live-1.6.4.jsonl", 0, 11))
	transcript := fixtureLines(t, "transcript-1.6.4.jsonl", 0, 5)
	writeTranscript(t, root, live164Conversation, transcript)
	events, snapshots := collectRoot(t, root)
	if len(events) != 2 || len(snapshots) != 0 {
		t.Fatalf("events = %d, snapshots = %d, want 2 and 0", len(events), len(snapshots))
	}
	if total := events[0].TotalTokens + events[1].TotalTokens; total != 29170 {
		t.Errorf("total = %d, want 29170, the same as the stream", total)
	}

	older := strings.NewReplacer(`"response_id":"response-1",`, "", `"response_id":"response-2",`, "").Replace(transcript)
	writeTranscript(t, root, live164Conversation, older)
	events, snapshots = collectRoot(t, root)
	if len(events) != 0 || len(snapshots) != 1 || snapshots[0].TotalTokens != 29170 {
		t.Fatalf("events = %+v, snapshots = %+v, want the stream only", events, snapshots)
	}
}

// TestForkedTranscriptKeepsTheKeys: a fork copies the records of its parent. The
// ledger drops the copies because they keep the response id.
func TestForkedTranscriptKeepsTheKeys(t *testing.T) {
	root := t.TempDir()
	transcript := fixtureLines(t, "transcript-1.6.4.jsonl", 0, 5)
	writeTranscript(t, root, live164Conversation, transcript)
	writeTranscript(t, root, "fork", transcript)
	events, _ := collectRoot(t, root)
	keys := map[string]bool{}
	for _, e := range events {
		keys[e.DedupKey] = true
	}
	if len(events) != 4 || len(keys) != 2 {
		t.Fatalf("events = %d, distinct keys = %d, want 4 and 2", len(events), len(keys))
	}
}
