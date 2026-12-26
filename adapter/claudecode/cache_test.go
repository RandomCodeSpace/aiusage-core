package claudecode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// requireAllSet fails for a zero field, so a field added later must join the
// round trip below.
func requireAllSet(t *testing.T, v any) {
	t.Helper()
	r := reflect.ValueOf(v)
	for i := range r.NumField() {
		if r.Field(i).IsZero() {
			t.Fatalf("%s.%s is not covered by the round trip", r.Type(), r.Type().Field(i).Name)
		}
	}
}

func TestCacheBlockRoundTrip(t *testing.T) {
	at := time.Date(2026, 9, 1, 1, 2, 3, 456789, time.UTC)
	cost := int64(7)
	event := model.UsageEvent{
		ID: 1, Tool: "t", Model: "m", Provider: "p", ServiceTier: "tier", SessionID: "s", Project: "/p",
		EventTime: at, ObservedTime: at.Add(time.Second),
		InputTokens: 1, OutputTokens: 2, CacheCreationTokens: 3, CacheReadTokens: 4, ReasoningTokens: 5, TotalTokens: 6,
		CacheTTL: model.CacheWriteTTL{Ephemeral5m: 1, Ephemeral1h: 2}, CostMicroUSD: &cost, PriceSource: "src",
		RequestID: "r", MessageID: "msg", SourcePath: "/f", DedupKey: "k", Kind: model.KindUsage, Raw: "{}",
	}
	hook := model.ActivityEvent{
		ID: 1, Tool: "t", Model: "m", Kind: model.ActivityHook, Name: "Stop", SessionID: "s", Project: "/p", EventTime: at,
		ObservedTime: at, UsageDedupKey: "u", MessageID: "m", RequestID: "r", TurnSeq: 1, CallsInTurn: 2,
		SourcePath: "/f", DedupKey: "h",
	}
	full := candidate{
		event: event, messageID: "msg", requestID: "r", isSidechain: true, hasSpeed: true, cost: 0.25, total: 6,
		calls:    []toolCall{{id: "id", fallback: "f", kind: model.ActivityTool, name: "Read"}},
		contexts: []turnContext{{dim: model.DimensionSkill, value: "review"}},
	}
	for _, v := range []any{event, event.CacheTTL, hook, full, full.calls[0], full.contexts[0]} {
		requireAllSet(t, v)
	}
	want := parsedFile{candidates: []candidate{full, {messageID: "bare"}}, hooks: []model.ActivityEvent{hook}}
	block, err := pack(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := unpack(block)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip:\n got %+v, %v\nwant %+v", got, err, want)
	}
	// Damage anywhere must be an error, never different records.
	for i := range block {
		bad := append([]byte(nil), block...)
		bad[i] ^= 0x10
		if got, err := unpack(bad); err == nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("damaged byte %d gave wrong records", i)
		}
		if i > 0 {
			if _, err := unpack(block[:i]); err == nil {
				t.Fatalf("block cut at %d was accepted", i)
			}
		}
	}
}

// cacheFixture writes n transcripts, collects them once and returns the files.
func cacheFixture(t *testing.T, a adapter.Adapter, n int) (adapter.Source, []string, adapter.Observation) {
	t.Helper()
	root := t.TempDir()
	var paths []string
	for i := range n {
		name := fmt.Sprintf("s%d", i)
		writeFixture(t, root, "proj", name, []string{assistantWithTools(name, "2026-05-29T17:14:22.354Z", toolBlock(name, "Read"))})
		paths = append(paths, filepath.Join(root, "projects", "proj", name+".jsonl"))
	}
	src := adapter.Source{Tool: model.ToolClaudeCode, Path: root}
	obs, err := a.Collect(context.Background(), src)
	if err != nil || len(obs.Events) != n || len(obs.Activity) != n {
		t.Fatalf("first pass: %+v, %v", obs, err)
	}
	return src, paths, obs
}

func checkCacheSize(t *testing.T, c *parseCache) {
	t.Helper()
	size := 0
	for _, files := range c.roots {
		for _, f := range files {
			size += len(f.block)
		}
	}
	if size != c.size || size > c.limit {
		t.Fatalf("cache holds %d bytes, counts %d, limit %d", size, c.size, c.limit)
	}
}

func TestUnreadableCacheBlockReadsFileAgain(t *testing.T) {
	a := New().(Adapter)
	src, paths, first := cacheFixture(t, a, 2)
	files := a.cache.roots[src.Path]
	entry := files[paths[0]]
	entry.block = append([]byte(nil), entry.block...)
	entry.block[len(entry.block)/2] ^= 0xff
	files[paths[0]] = entry
	// Only the damaged entry may cause a read: the other file cannot be parsed.
	overwriteKeepingStamp(t, paths[1])
	again, err := a.Collect(context.Background(), src)
	if err != nil || !reflect.DeepEqual(first, again) {
		t.Fatalf("after damage: %+v, %v\nwant %+v", again, err, first)
	}
	if _, ok := a.cache.load(files, paths[0], files[paths[0]].stamp); !ok {
		t.Fatal("the new read did not repair the cache entry")
	}
	checkCacheSize(t, a.cache)
}

func TestCacheLimit(t *testing.T) {
	probe := New().(Adapter)
	cacheFixture(t, probe, 1)
	a := New().(Adapter)
	a.cache.limit = probe.cache.size*5/2 + 1 // room for two of the four files
	src, paths, first := cacheFixture(t, a, 4)
	files := a.cache.roots[src.Path]
	if len(files) != 2 {
		t.Fatalf("cached %d files, want 2", len(files))
	}
	checkCacheSize(t, a.cache)
	// The files without room are read again with the same result.
	again, err := a.Collect(context.Background(), src)
	if err != nil || !reflect.DeepEqual(first, again) {
		t.Fatalf("pass over the limit: %+v, %v", again, err)
	}
	checkCacheSize(t, a.cache)
	// A deleted transcript gives its room to another one.
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	if rest, err := a.Collect(context.Background(), src); err != nil || len(rest.Events) != 3 {
		t.Fatalf("after the removal: %+v, %v", rest, err)
	}
	if _, stale := files[paths[0]]; stale || len(files) != 2 {
		t.Fatalf("room was not reused: %d files, stale=%v", len(files), stale)
	}
	checkCacheSize(t, a.cache)
}

func TestCachedFileKeepsItsParseError(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "proj", "session", []string{regressionLine("usage", `"timestamp":"2026-09-01T00:00:00Z",`, ""), `{"type":`})
	a := New()
	src := adapter.Source{Tool: model.ToolClaudeCode, Path: root}
	first, firstErr := a.Collect(context.Background(), src)
	// A new read of the file would report another error.
	overwriteKeepingStamp(t, filepath.Join(root, "projects", "proj", "session.jsonl"))
	again, err := a.Collect(context.Background(), src)
	if firstErr == nil || err == nil || errors.Is(err, adapter.ErrSourceFormat) || firstErr.Error() != err.Error() || !reflect.DeepEqual(first, again) {
		t.Fatalf("cached pass: %v, want %v", err, firstErr)
	}
}
