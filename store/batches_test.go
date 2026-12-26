package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

func TestApplyBatchesIsolatesAFailedBatch(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	b := func(key, cpTool string) ObservationBatch {
		return ObservationBatch{
			Events:     []model.UsageEvent{{Tool: "codex", Model: "m", EventTime: time.Now(), InputTokens: 5, TotalTokens: 5, DedupKey: key, Kind: model.KindUsage}},
			Checkpoint: &model.SourceCheckpoint{Tool: cpTool, SourcePath: "/" + key},
		}
	}
	res, err := st.ApplyBatches(ctx, []ObservationBatch{b("a", "codex"), b("bad", ""), b("c", "codex")})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Err != nil || res[1].Err == nil || res[2].Err != nil || res[0].Applied.Events != 1 || res[1].Applied.Events != 0 || res[2].Applied.Events != 1 {
		t.Fatalf("results = %+v", res)
	}
	var events, rollup int
	if err := st.db.QueryRow(`SELECT (SELECT COUNT(*) FROM usage_events),(SELECT SUM(events) FROM usage_rollup)`).Scan(&events, &rollup); err != nil {
		t.Fatal(err)
	}
	bad, _ := st.Checkpoint(ctx, "", "/bad")
	good, _ := st.Checkpoint(ctx, "codex", "/c")
	if stale, err := st.RollupStale(ctx); err != nil || stale || events != 2 || rollup != 2 || bad != nil || good == nil {
		t.Fatalf("events=%d rollup=%d stale=%v bad=%v good=%v err=%v", events, rollup, stale, bad, good, err)
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.ApplyBatches(done, []ObservationBatch{b("d", "codex")}); err == nil {
		t.Fatal("canceled group reported success")
	}
}

func TestApplyBatchesWaitsOnceForTheWriteLock(t *testing.T) {
	st := openTemp(t)
	ctx := context.Background()
	const timeout = 100 * time.Millisecond
	st.db.SetMaxOpenConns(1) // The pragma applies to one connection.
	if _, err := st.db.Exec(`PRAGMA busy_timeout=100`); err != nil {
		t.Fatal(err)
	}
	other, err := Open(st.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.Exec(`UPDATE schema_meta SET value=value`); err != nil {
		t.Fatal(err)
	}
	batches := make([]ObservationBatch, 50)
	for i := range batches {
		batches[i].Checkpoint = &model.SourceCheckpoint{Tool: "codex", SourcePath: fmt.Sprint(i)}
	}
	start := time.Now()
	if res, err := st.ApplyBatches(ctx, batches); err == nil || res != nil {
		t.Fatalf("locked ledger: %+v, %v", res, err)
	}
	if waited := time.Since(start); waited > 20*timeout {
		t.Fatalf("waited %v for one lock with a timeout of %v", waited, timeout)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if res, err := st.ApplyBatches(ctx, batches); err != nil || len(res) != len(batches) {
		t.Fatalf("after the lock: %v", err)
	}
}
