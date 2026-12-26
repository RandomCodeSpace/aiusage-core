package claudecode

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
)

// The accounting fields and timestamps are from a 2.1.358 Linux amd64
// transcript and one of its sub-agent files, captured on 2026-12-26. Content and
// operational metadata were removed. usage.iterations repeats the top-level
// counters, and the cost-state record holds session totals. Neither may add
// usage.
func TestLive21358Replay(t *testing.T) {
	main, err := os.ReadFile("testdata/live-2.1.358.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := os.ReadFile("testdata/live-2.1.358-subagent.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	const session = "0ff3b337-a734-4302-83ec-805e6c7e88b5"
	root := t.TempDir()
	project := filepath.Join(root, "projects", "sample")
	path := filepath.Join(project, session+".jsonl")
	subPath := filepath.Join(project, session, "subagents", "agent-a7ada2bbfd7ff6590.jsonl")
	if err := os.MkdirAll(filepath.Dir(subPath), 0700); err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(main, []byte("\n"))
	if err := os.WriteFile(path, bytes.Join(lines[:4], nil), 0600); err != nil {
		t.Fatal(err)
	}
	src := adapter.Source{Tool: model.ToolClaudeCode, Class: model.EventLevel, Path: root}
	a := Adapter{}
	ctx := context.Background()
	first, err := a.Collect(ctx, src)
	if err != nil || len(first.Events) != 1 || len(first.Activity) != 3 || len(first.TurnContexts) != 0 || first.Checkpoint == nil {
		t.Fatalf("first = %+v, %v", first, err)
	}
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	apply := func(obs adapter.Observation, events, calls, contexts int) {
		t.Helper()
		got, err := ledger.ApplyBatch(ctx, store.ObservationBatch{Events: obs.Events, Activity: obs.Activity, TurnContexts: obs.TurnContexts, Checkpoint: obs.Checkpoint})
		if err != nil || got.Events != events || got.Activity != calls || got.TurnContexts != contexts {
			t.Fatalf("apply = %+v, %v", got, err)
		}
	}
	apply(first, 1, 3, 0)
	apply(first, 0, 0, 0)
	if err := os.WriteFile(path, main, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, sub, 0600); err != nil {
		t.Fatal(err)
	}
	delta, err := a.CollectIncremental(ctx, src, first.Checkpoint)
	if err != nil || len(delta.Events) != 3 || len(delta.Activity) != 10 || len(delta.TurnContexts) != 1 || delta.Checkpoint == nil {
		t.Fatalf("changed root = %+v, %v", delta, err)
	}
	apply(delta, 2, 7, 1)
	full, err := a.Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(full.Events, delta.Events) || !reflect.DeepEqual(full.Activity, delta.Activity) || !reflect.DeepEqual(full.TurnContexts, delta.TurnContexts) {
		t.Fatal("full and changed-root replay differ")
	}
	apply(full, 0, 0, 0)

	const (
		firstKey  = "claude-code|msg_011CiLkSrBWgkQaUCpubUWJz"
		secondKey = "claude-code|msg_011CiLkTYpWqwhrg2ErPyWYn"
		subKey    = "claude-code|msg_011CiLkVezQ61BdgEFwwE6Cc"
	)
	type usageWant struct {
		model   string
		at      string
		buckets [6]int64 // input, cache write, cache read, output, reasoning, total
		ttl     model.CacheWriteTTL
		path    string
	}
	want := map[string]usageWant{
		firstKey:  {"claude-opus-5-6", "2026-12-24T14:59:52.5Z", [6]int64{2, 8519, 77423, 594, 111, 86538}, model.CacheWriteTTL{Ephemeral1h: 8519}, path},
		secondKey: {"claude-opus-5-6", "2026-12-24T15:00:07.153Z", [6]int64{2, 18002, 85942, 2149, 672, 106095}, model.CacheWriteTTL{Ephemeral1h: 18002}, path},
		subKey:    {"claude-haiku-5-5", "2026-12-24T15:00:35.34Z", [6]int64{2, 36483, 4405, 1754, 1289, 42644}, model.CacheWriteTTL{Ephemeral5m: 36483}, subPath},
	}
	seen := map[string]bool{}
	for _, e := range full.Events {
		w, ok := want[e.DedupKey]
		got := [6]int64{e.InputTokens, e.CacheCreationTokens, e.CacheReadTokens, e.OutputTokens, e.ReasoningTokens, e.TotalTokens}
		if !ok || seen[e.DedupKey] || got != w.buckets || e.Model != w.model || e.CacheTTL != w.ttl || e.SourcePath != w.path ||
			e.EventTime.Format(time.RFC3339Nano) != w.at || e.Provider != model.ProviderAnthropic || e.ServiceTier != "standard" ||
			e.SessionID != session || e.Project != "/workspace/project" || e.CostMicroUSD != nil {
			t.Fatalf("usage = %+v", e)
		}
		seen[e.DedupKey] = true
	}

	wantCalls := map[string]struct {
		name, usage string
		calls       int
	}{
		"claude-code|call|toolu_011KnuF9p1zpUDY865e23sUT":         {"Bash", firstKey, 3},
		"claude-code|call|toolu_012wWAuE5F85ACg4gd16FD3m":         {"Bash", firstKey, 3},
		"claude-code|call|toolu_01EPS7cdDoKewQdN4Cvq1tt3":         {"WebSearch", firstKey, 3},
		"claude-code|call|toolu_01MM3vj1Pqo8Vm8f7TuL49fQ":         {"ToolSearch", secondKey, 4},
		"claude-code|call|toolu_01PsLsesVrf4gLithkShGUdD":         {"Bash", secondKey, 4},
		"claude-code|call|toolu_01WxBccquFQTTqHdpbEcKUYp":         {"Agent", secondKey, 4},
		"claude-code|call|toolu_01RSAXx9ze85aDFYpL79M1gu":         {"Agent", secondKey, 4},
		"claude-code|call|toolu_01LMiSSAojE6jfoD24z6S3Mc":         {"WebFetch", subKey, 2},
		"claude-code|call|toolu_01UZMUEAyMfL3pFKkfQ36eNk":         {"WebFetch", subKey, 2},
		"claude-code|hook|ecca7d55-01ce-4632-a057-3a45a174101f|0": {"Stop", "", 1},
	}
	for _, c := range full.Activity {
		w, ok := wantCalls[c.DedupKey]
		if !ok || c.Name != w.name || c.UsageDedupKey != w.usage || c.CallsInTurn != w.calls || c.SessionID != session {
			t.Fatalf("activity = %+v", c)
		}
		delete(wantCalls, c.DedupKey)
	}
	row := full.TurnContexts[0]
	if row.UsageDedupKey != subKey || row.Dimension != model.DimensionAgent || row.Value != "redacted-agent" {
		t.Fatalf("context = %+v", row)
	}
	idle, err := a.CollectIncremental(ctx, src, delta.Checkpoint)
	if err != nil || len(idle.Events) != 0 || len(idle.Activity) != 0 || len(idle.TurnContexts) != 0 {
		t.Fatalf("unchanged = %+v, %v", idle, err)
	}
	for file, fixture := range map[string][]byte{path: main, subPath: sub} {
		after, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(after, fixture) {
			t.Fatal("collection changed source bytes")
		}
	}
}
