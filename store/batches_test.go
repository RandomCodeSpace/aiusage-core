package store

import (
	"context"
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
