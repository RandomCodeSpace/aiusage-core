package collect

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/codex"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

const groupTestSources = groupMaxSources + 44 // one full group and a partial one

// codexLine is event n of source i. The time makes it unique, because equal
// events in two files are one replayed event.
func codexLine(i, n int) string {
	return fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-05-29T%02d:%02d:%02dZ","payload":{"type":"token_count","model":"gpt-5","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":1,"total_tokens":%d}}}}`+"\n", i/60, i%60, n, 10+n, 11+n)
}

func codexFile(root string, i int) string {
	return filepath.Join(root, "sessions", fmt.Sprintf("s%03d.jsonl", i))
}

// writeCodexSources writes sources with two events each: 11 and 12 tokens.
func writeCodexSources(t *testing.T, root string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(codexFile(root, i), []byte(codexLine(i, 0)+codexLine(i, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func codexConfig(root string) adapter.DiscoverConfig {
	return adapter.DiscoverConfig{Overrides: map[string]string{model.ToolCodex: root}}
}

// exitContext ends the process while the store writes the rows of a group: the
// store asks for the context error before each row.
type exitContext struct {
	context.Context
	rows int
}

func (c *exitContext) Err() error {
	if c.rows--; c.rows == 0 {
		os.Exit(23) // No rollback, Close or WAL checkpoint.
	}
	return nil
}

type crashInSecondGroup struct {
	*store.Ledger
	groups int
}

func (s *crashInSecondGroup) ApplyBatches(ctx context.Context, b []store.ObservationBatch) ([]store.BatchResult, error) {
	if s.groups++; s.groups == 2 {
		ctx = &exitContext{Context: ctx, rows: 31}
	}
	return s.Ledger.ApplyBatches(ctx, b)
}

func groupTotals(t *testing.T, st *store.Ledger) (events int, tokens int64) {
	t.Helper()
	s, err := st.Summarize(context.Background(), store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return int(s.Totals.Events), s.Totals.Total
}

func TestCrashInsideGroupLosesNoCoveredRow(t *testing.T) {
	const childRoot = "AIUSAGE_TEST_GROUP_CRASH"
	ctx := context.Background()
	reg := adapter.NewRegistry(codex.New())
	t.Setenv(codex.HomeEnv, "")
	if root := os.Getenv(childRoot); root != "" {
		st, err := store.Open(filepath.Join(root, "usage.db"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = RunOnce(ctx, reg, &crashInSecondGroup{Ledger: st}, codexConfig(root))
		t.Fatalf("pass ended without the crash: %v", err)
	}
	root := t.TempDir()
	writeCodexSources(t, root, groupTestSources)
	child := exec.Command(os.Args[0], "-test.run=^TestCrashInsideGroupLosesNoCoveredRow$")
	child.Env = append(os.Environ(), childRoot+"="+root)
	output, err := child.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 23 {
		t.Fatalf("child did not reach the crash point: %v\n%s", err, output)
	}
	st, err := store.Open(filepath.Join(root, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// The first group is complete. The second one left no row and no checkpoint.
	if events, tokens := groupTotals(t, st); events != 2*groupMaxSources || tokens != 23*groupMaxSources {
		t.Fatalf("after the crash: events=%d tokens=%d", events, tokens)
	}
	for i := range groupTestSources {
		cp, err := st.Checkpoint(ctx, model.ToolCodex, codexFile(root, i))
		if err != nil || (cp != nil) != (i < groupMaxSources) {
			t.Fatalf("checkpoint of source %d = %+v, %v", i, cp, err)
		}
	}

	// Before the next pass, one covered file grows, one covered file is deleted,
	// and one file of the lost group is deleted. Only the last one loses usage.
	if err := os.WriteFile(codexFile(root, 0), []byte(codexLine(0, 0)+codexLine(0, 1)+codexLine(0, 2)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{1, groupMaxSources} {
		if err := os.Remove(codexFile(root, i)); err != nil {
			t.Fatal(err)
		}
	}
	wantEvents, wantTokens := 2*(groupTestSources-1)+1, int64(23*(groupTestSources-1)+13)
	stats, err := RunOnce(ctx, reg, st, codexConfig(root))
	if err != nil || len(stats.Errors) != 0 || stats.EventsInserted != wantEvents-2*groupMaxSources {
		t.Fatalf("recovery pass: %+v, %v", stats, err)
	}
	if events, tokens := groupTotals(t, st); events != wantEvents || tokens != wantTokens {
		t.Fatalf("after recovery: events=%d want %d, tokens=%d want %d", events, wantEvents, tokens, wantTokens)
	}
	stats, err = RunOnce(ctx, reg, st, codexConfig(root))
	if err != nil || len(stats.Errors) != 0 || stats.EventsInserted != 0 {
		t.Fatalf("repeat pass: %+v, %v", stats, err)
	}
}

func TestBadSourceInGroupIsRetriedAlone(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv(codex.HomeEnv, "")
	writeCodexSources(t, root, 5)
	path := filepath.Join(root, "usage.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The checkpoint is the last write of a source, so its rows are written
	// before the failure and the savepoint must remove them.
	if _, err := raw.Exec(`CREATE TRIGGER bad_source BEFORE INSERT ON source_checkpoints
		WHEN NEW.source_path LIKE '%s002.jsonl' BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	reg := adapter.NewRegistry(codex.New())
	stats, err := RunOnce(ctx, reg, st, codexConfig(root))
	if err != nil || len(stats.Errors) != 1 || !strings.Contains(stats.Errors[0], "s002.jsonl") ||
		stats.SourcesFailed != 1 || stats.EventsSeen != 10 || stats.EventsInserted != 8 {
		t.Fatalf("bad source: %+v, %v", stats, err)
	}
	if events, tokens := groupTotals(t, st); events != 8 || tokens != 4*23 {
		t.Fatalf("bad source left events=%d tokens=%d", events, tokens)
	}
	if cp, err := st.Checkpoint(ctx, model.ToolCodex, codexFile(root, 2)); err != nil || cp != nil {
		t.Fatalf("bad source left a checkpoint: %+v, %v", cp, err)
	}
	if _, err := raw.Exec(`DROP TRIGGER bad_source`); err != nil {
		t.Fatal(err)
	}
	stats, err = RunOnce(ctx, reg, st, codexConfig(root))
	if err != nil || len(stats.Errors) != 0 || stats.EventsInserted != 2 {
		t.Fatalf("retry: %+v, %v", stats, err)
	}
	if events, tokens := groupTotals(t, st); events != 10 || tokens != 5*23 {
		t.Fatalf("after retry: events=%d tokens=%d", events, tokens)
	}
}

// groupAdapter discovers the given paths and reads each one with read.
type groupAdapter struct {
	fakeAdapter
	paths []string
	read  func(path string, cp *model.SourceCheckpoint) (adapter.Observation, error)
}

func (a *groupAdapter) Discover(context.Context, adapter.DiscoverConfig) ([]adapter.Source, error) {
	var out []adapter.Source
	for _, p := range a.paths {
		out = append(out, adapter.Source{Tool: a.id, Class: a.class, Path: p})
	}
	return out, nil
}

func (a *groupAdapter) CollectIncremental(_ context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	return a.read(src.Path, cp)
}

func TestCanceledPassKeepsOnlyCompleteSources(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := realStore(t)
	ad := &groupAdapter{fakeAdapter: fakeAdapter{id: model.ToolCodex, class: model.EventLevel}, paths: []string{"complete", "partial"}}
	ad.read = func(path string, _ *model.SourceCheckpoint) (adapter.Observation, error) {
		obs := adapter.Observation{Events: []model.UsageEvent{cycleEvent(path, ad.id, refDay, 10)}}
		if path == "partial" {
			cancel()
			return obs, ctx.Err()
		}
		obs.Checkpoint = &model.SourceCheckpoint{Tool: ad.id, SourcePath: path}
		return obs, nil
	}
	stats, err := RunOnce(ctx, adapter.NewRegistry(ad), st, adapter.DiscoverConfig{})
	if !errors.Is(err, context.Canceled) || !stats.Canceled || stats.EventsInserted != 1 || stats.SourcesFailed != 1 {
		t.Fatalf("canceled pass: %+v, %v", stats, err)
	}
	if events, _ := groupTotals(t, st); events != 1 {
		t.Fatalf("canceled pass stored %d events, want the complete source only", events)
	}
	if cp, err := st.Checkpoint(context.Background(), ad.id, "complete"); err != nil || cp == nil {
		t.Fatalf("complete source has no checkpoint: %+v, %v", cp, err)
	}
}

func TestRepeatedSourceReadsItsPendingCheckpoint(t *testing.T) {
	st := realStore(t)
	ad := &groupAdapter{fakeAdapter: fakeAdapter{id: model.ToolCrush, class: model.EventLevel}, paths: []string{"same", "same"}}
	reads := 0
	ad.read = func(path string, cp *model.SourceCheckpoint) (adapter.Observation, error) {
		if reads++; reads == 2 && (cp == nil || cp.Offset != 1) {
			t.Errorf("second read got the checkpoint %+v", cp)
		}
		return adapter.Observation{Checkpoint: &model.SourceCheckpoint{Tool: ad.id, SourcePath: path, Offset: int64(reads)}}, nil
	}
	if stats, err := RunOnce(context.Background(), adapter.NewRegistry(ad), st, adapter.DiscoverConfig{}); err != nil || len(stats.Errors) != 0 || reads != 2 {
		t.Fatalf("reads=%d stats=%+v err=%v", reads, stats, err)
	}
}

// An error that a flush reports belongs to the earlier source, not to the
// healthy source that caused the flush.
func TestFlushErrorIsNotCountedForTheNextSource(t *testing.T) {
	bad := func(path string) adapter.Observation {
		poison := cycleEvent("poison", model.ToolCodex, refDay, 10)
		poison.InputTokens = -1
		return adapter.Observation{
			Events:     []model.UsageEvent{cycleEvent("good", model.ToolCodex, refDay, 10), poison},
			Checkpoint: &model.SourceCheckpoint{Tool: model.ToolCodex, SourcePath: path},
		}
	}
	t.Run("own transaction", func(t *testing.T) {
		first := &groupAdapter{fakeAdapter: fakeAdapter{id: model.ToolCodex, class: model.EventLevel}, paths: []string{"a"}}
		first.read = func(path string, _ *model.SourceCheckpoint) (adapter.Observation, error) { return bad(path), nil }
		empty := &fakeAdapter{id: model.ToolClaudeCode, class: model.EventLevel, emit: func(int) adapter.Observation { return adapter.Observation{} }}
		stats, err := RunOnce(context.Background(), adapter.NewRegistry(first, empty), realStore(t), adapter.DiscoverConfig{}, WithClaudeReconciliation())
		if err != nil || len(stats.Errors) != 1 || stats.EventsInserted != 1 || stats.SourcesFailed != 0 {
			t.Fatalf("stats=%+v err=%v", stats, err)
		}
	})
	t.Run("repeated source", func(t *testing.T) {
		ad := &groupAdapter{fakeAdapter: fakeAdapter{id: model.ToolCodex, class: model.EventLevel}, paths: []string{"a", "a"}}
		ad.read = func(path string, cp *model.SourceCheckpoint) (adapter.Observation, error) {
			if cp != nil {
				return adapter.Observation{}, nil
			}
			return bad(path), nil
		}
		stats, err := RunOnce(context.Background(), adapter.NewRegistry(ad), realStore(t), adapter.DiscoverConfig{})
		if err != nil || len(stats.Errors) != 1 || stats.EventsInserted != 1 || stats.SourcesFailed != 0 {
			t.Fatalf("stats=%+v err=%v", stats, err)
		}
	})
}
