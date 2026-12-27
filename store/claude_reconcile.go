package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// ReconcileClaudeBatch applies monotonic Claude growth for matching identities.
// Run EnsureRollup first. Supply the full revised cost. Counts include only inserts.
// Conflicting growth or replacement of vendor pricing with an estimate aborts the batch.
func (l *Ledger) ReconcileClaudeBatch(ctx context.Context, b ObservationBatch) (Applied, error) {
	for _, e := range b.Events {
		if e.Tool != model.ToolClaudeCode || (e.Kind != "" && e.Kind != model.KindUsage) {
			return Applied{}, fmt.Errorf("store: Claude reconciliation only accepts Claude usage events")
		}
	}
	return l.applyBatch(ctx, b, true)
}

func reconcileClaudeTx(ctx context.Context, tx *batchTx, events []model.UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, "SELECT "+eventColumnsNoRaw+" FROM usage_events WHERE dedup_key=? AND total_tokens<?")
	if err != nil {
		return err
	}
	var scan eventScan
	dest := scan.dest(false)
	var d rollupDelta
	for _, incoming := range events {
		err := stmt.QueryRowContext(ctx, incoming.DedupKey, incoming.TotalTokens).Scan(dest...)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		old := scan.event()
		if old.Tool != model.ToolClaudeCode || old.Kind != model.KindUsage ||
			old.Model != incoming.Model || old.Provider != incoming.Provider ||
			old.ServiceTier != incoming.ServiceTier || old.SessionID != incoming.SessionID ||
			old.Project != incoming.Project || old.RequestID != incoming.RequestID || old.MessageID != incoming.MessageID {
			return fmt.Errorf("store: conflicting Claude identity %q", incoming.DedupKey)
		}
		for _, pair := range [][2]int64{
			{old.InputTokens, incoming.InputTokens}, {old.OutputTokens, incoming.OutputTokens},
			{old.CacheCreationTokens, incoming.CacheCreationTokens}, {old.CacheReadTokens, incoming.CacheReadTokens},
			{old.ReasoningTokens, incoming.ReasoningTokens},
		} {
			if pair[1] < pair[0] {
				return fmt.Errorf("store: non-monotonic Claude counters for %q", incoming.DedupKey)
			}
		}
		if model.PriceProvenance(old.PriceSource) == model.CostVendor &&
			(incoming.CostMicroUSD == nil || model.PriceProvenance(incoming.PriceSource) != model.CostVendor) {
			return fmt.Errorf("store: cannot replace vendor cost for %q with an estimate", incoming.DedupKey)
		}

		if d.empty() {
			if err := openUsageUpdateGuard(ctx, tx.Tx); err != nil {
				return err
			}
		}
		if err := updateUsage(ctx, tx, `UPDATE usage_events SET input_tokens=?,output_tokens=?,
 cache_creation_tokens=?,cache_read_tokens=?,reasoning_tokens=?,total_tokens=?,cost_micro_usd=?,price_source=?
 WHERE dedup_key=? AND total_tokens<?`, incoming.InputTokens, incoming.OutputTokens, incoming.CacheCreationTokens,
			incoming.CacheReadTokens, incoming.ReasoningTokens, incoming.TotalTokens, nullCost(incoming), incoming.PriceSource,
			incoming.DedupKey, incoming.TotalTokens); err != nil {
			return fmt.Errorf("store: reconcile Claude usage: %w", err)
		}
		d.adjust(old, old.ID, -1)
		incoming.EventTime = old.EventTime
		d.add(incoming, old.ID)
	}
	return finishUsageUpdate(ctx, tx, &d)
}
