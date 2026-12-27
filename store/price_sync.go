package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	priceSyncRevisionKey = "price_sync_revision"
	priceSyncCursorKey   = "price_sync_cursor"
	priceSyncBatchSize   = 512
	usageNoUpdateSQL     = `CREATE TRIGGER trg_events_no_update
BEFORE UPDATE ON usage_events
BEGIN SELECT RAISE(ABORT, 'usage_events is append-only: UPDATE forbidden'); END`
)

// Historical updates are only allowed while the canonical guard is suspended
// inside a write transaction. Both callers restore it before committing.
func openUsageUpdateGuard(ctx context.Context, tx *sql.Tx) error {
	var triggerSQL string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master
		WHERE type='trigger' AND name='trg_events_no_update' AND tbl_name='usage_events'`).Scan(&triggerSQL); err != nil {
		return fmt.Errorf("store: read usage update guard: %w", err)
	}
	normalize := func(s string) string {
		s = strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(s), ";")), " ")
		return strings.Replace(s, "CREATE TRIGGER IF NOT EXISTS", "CREATE TRIGGER", 1)
	}
	if normalize(triggerSQL) != normalize(usageNoUpdateSQL) {
		return fmt.Errorf("store: historical update requires the canonical usage update guard")
	}
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER trg_events_no_update`); err != nil {
		return fmt.Errorf("store: open usage update guard: %w", err)
	}
	return nil
}

// SyncUnpriced prices up to 512 unstamped rows per pass and saves a revision cursor.
// The callback receives stored fields only, without raw data or transient cache TTLs.
func (l *Ledger) SyncUnpriced(ctx context.Context, revision string,
	price func(model.UsageEvent) (int64, string, bool)) (int, error) {
	if revision == "" || price == nil {
		return 0, nil
	}
	c0, v0, skip := l.priceSyncCached(ctx, revision)
	if skip {
		return 0, nil
	}
	unchanged := false
	n, err := transact(ctx, l.db, func(tx *batchTx) (int, error) {
		var oldRevision, cursorValue, mark string
		var maxID int64
		if err := tx.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT value FROM schema_meta WHERE key=?),''),
 COALESCE((SELECT value FROM schema_meta WHERE key=?),'0'),
 COALESCE((SELECT value FROM schema_meta WHERE key=?),''),
 (SELECT COALESCE(MAX(id),0) FROM usage_events)`,
			priceSyncRevisionKey, priceSyncCursorKey, rollupWatermarkKey).Scan(&oldRevision, &cursorValue, &mark, &maxID); err != nil {
			return 0, fmt.Errorf("store: read price sync state: %w", err)
		}
		var cursor int64
		if oldRevision == revision {
			var err error
			cursor, err = strconv.ParseInt(cursorValue, 10, 64)
			if err != nil || cursor < 0 {
				return 0, fmt.Errorf("store: invalid price sync cursor %q", cursorValue)
			}
		}
		if oldRevision == revision && cursor == maxID {
			unchanged = true
			return 0, nil
		}
		if cursor > maxID {
			cursor = 0
		}

		events, err := readEvents(ctx, tx, `SELECT `+eventColumnsNoRaw+` FROM usage_events
 WHERE cost_micro_usd IS NULL AND id>? AND id<=? ORDER BY id LIMIT ?`, []any{cursor, maxID, priceSyncBatchSize}, false, 0)
		if err != nil {
			return 0, fmt.Errorf("store: read unpriced batch: %w", err)
		}
		if len(events) == priceSyncBatchSize {
			cursor = events[len(events)-1].ID
		} else {
			cursor = maxID
		}

		var roll rollupDelta
		priced := events[:0]
		for _, e := range events {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			cost, source, ok := price(e)
			if !ok || cost < 0 || (cost == 0 && !strings.HasSuffix(source, "+free")) || model.PriceProvenance(source) != model.CostComputed {
				continue
			}
			roll.adjust(e, e.ID, -1)
			e.SetCost(cost, source)
			roll.add(e, e.ID)
			priced = append(priced, e)
		}
		if len(priced) > 0 {
			if mark != strconv.FormatInt(maxID, 10) {
				return 0, fmt.Errorf("store: price sync requires a current usage rollup")
			}
			if err := checkPriceSyncRollup(ctx, tx.Tx, &roll); err != nil {
				return 0, err
			}
			if err := openUsageUpdateGuard(ctx, tx.Tx); err != nil {
				return 0, err
			}
			for _, e := range priced {
				if err := updateUsage(ctx, tx, `UPDATE usage_events SET cost_micro_usd=?,price_source=?
 WHERE id=? AND cost_micro_usd IS NULL`, *e.CostMicroUSD, e.PriceSource, e.ID); err != nil {
					return 0, err
				}
			}
			if err := finishUsageUpdate(ctx, tx, &roll); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_meta(key,value) VALUES(?,?),(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			priceSyncRevisionKey, revision, priceSyncCursorKey, strconv.FormatInt(cursor, 10)); err != nil {
			return 0, fmt.Errorf("store: save price sync state: %w", err)
		}
		return len(priced), nil
	})
	if err == nil && unchanged {
		l.recordPriceSync(ctx, c0, v0, revision)
	}
	return n, err
}

func (l *Ledger) priceSyncCached(ctx context.Context, revision string) (*readerCache, int64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.refresh(ctx); err != nil {
		return nil, 0, false
	}
	if l.cache.syncedRevision == revision {
		return nil, 0, true
	}
	return l.cache, l.cache.last, false
}

func (l *Ledger) recordPriceSync(ctx context.Context, c0 *readerCache, v0 int64, revision string) {
	if c0 == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refresh(ctx) == nil && l.cache == c0 && l.cache.last == v0 {
		l.cache.syncedRevision = revision
	}
}

const priceSyncRollupKeySQL = `bucket_start_unix=? AND tool=? AND model=? AND project=?
	AND session_id=? AND provider=? AND service_tier=? AND price_class=?`

func priceSyncRollupArgs(k rollupKey) []any {
	return []any{k.bucket, k.tool, k.model, k.project, k.session, k.provider, k.serviceTier, k.priceClass}
}

// Refuse to subtract from a missing/stale cell instead of creating negative
// derived measures. A fully consumed cell must become exactly empty.
func checkPriceSyncRollup(ctx context.Context, tx *sql.Tx, roll *rollupDelta) error {
	for k, c := range roll.cells {
		if c.events >= 0 {
			continue
		}
		var old rollupCell
		err := tx.QueryRowContext(ctx, `SELECT input_tokens, output_tokens, cache_creation_tokens,
			cache_read_tokens, reasoning_tokens, total_tokens, events, cost_micro_usd, unpriced_events
			FROM usage_rollup WHERE `+priceSyncRollupKeySQL, priceSyncRollupArgs(k)...).Scan(
			&old.input, &old.output, &old.cacheCreation, &old.cacheRead, &old.reasoning,
			&old.total, &old.events, &old.costMicroUSD, &old.unpriced)
		if err != nil {
			return fmt.Errorf("store: read unpriced rollup cell: %w", err)
		}
		if old.costMicroUSD != 0 || old.unpriced != old.events {
			return fmt.Errorf("store: inconsistent unpriced rollup cell")
		}
		for _, pair := range [][2]int64{
			{old.input, c.input}, {old.output, c.output}, {old.cacheCreation, c.cacheCreation},
			{old.cacheRead, c.cacheRead}, {old.reasoning, c.reasoning}, {old.total, c.total},
			{old.events, c.events}, {old.unpriced, c.unpriced},
		} {
			if pair[0]+pair[1] < 0 || (old.events+c.events == 0 && pair[0]+pair[1] != 0) {
				return fmt.Errorf("store: insufficient unpriced rollup cell")
			}
		}
	}
	return nil
}

func updateUsage(ctx context.Context, tx *batchTx, q string, args ...any) error {
	result, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("store: usage changed during historical update")
	}
	return nil
}

func finishUsageUpdate(ctx context.Context, tx *batchTx, d *rollupDelta) error {
	if d.empty() {
		return nil
	}
	if err := d.apply(ctx, tx); err != nil {
		return err
	}
	for k, c := range d.cells {
		if c.events < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM usage_rollup WHERE `+priceSyncRollupKeySQL+` AND events=0`, priceSyncRollupArgs(k)...); err != nil {
				return err
			}
		}
	}
	_, err := tx.Tx.ExecContext(ctx, usageNoUpdateSQL)
	return err
}
