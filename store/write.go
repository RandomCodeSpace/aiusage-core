package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The transaction owns all prepared statements and closes them on commit or rollback.
type batchTx struct {
	*sql.Tx
	stmts map[string]*sql.Stmt
}

// transact returns counts only after a successful commit. A BatchResult carries
// any nonfatal row errors separately from the transaction error.
func transact[T any](ctx context.Context, db *sql.DB, write func(*batchTx) (T, error)) (T, error) {
	var zero T
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, fmt.Errorf("store: begin tx: %w", err)
	}
	defer tx.Rollback()
	out, err := write(&batchTx{Tx: tx})
	if err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, fmt.Errorf("store: commit: %w", err)
	}
	return out, nil
}

func (tx *batchTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	stmt := tx.stmts[q]
	if stmt == nil {
		var err error
		stmt, err = tx.PrepareContext(ctx, q)
		if err != nil {
			return nil, err
		}
		if tx.stmts == nil {
			tx.stmts = make(map[string]*sql.Stmt)
		}
		tx.stmts[q] = stmt
	}
	return stmt.ExecContext(ctx, args...)
}

func observed(event, stamp time.Time) int64 {
	if stamp.IsZero() {
		return event.Unix()
	}
	return stamp.Unix()
}

// Deduplication is an SQL no-op. Only missing keys and CHECK failures are row-local.
func insertRows[T any](ctx context.Context, table string, rows []T, key func(*T) string,
	insert func(*T) (sql.Result, error), added func(*T, int64)) (int, error, error) {
	var n int
	var skipped []SkippedRow
	for i := range rows {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		row := &rows[i]
		k := key(row)
		if k == "" {
			skipped = append(skipped, SkippedRow{k, fmt.Errorf("store: %s row with empty dedup key", table)})
			continue
		}
		r, err := insert(row)
		if err != nil {
			failure := fmt.Errorf("store: insert %s %s: %w", table, k, err)
			if !isSkippableRowError(err) {
				return 0, nil, failure
			}
			skipped = append(skipped, SkippedRow{k, failure})
			continue
		}
		count, err := r.RowsAffected()
		if err != nil {
			return 0, nil, err
		}
		if count == 0 {
			continue
		}
		n++
		if added != nil {
			id, err := r.LastInsertId()
			if err != nil {
				return 0, nil, err
			}
			added(row, id)
		}
	}
	if len(skipped) > 0 {
		return n, &SkippedRowsError{Table: table, Total: len(rows), Rows: skipped}, nil
	}
	return n, nil, nil
}

func insertEventsTx(ctx context.Context, tx *sql.Tx, events []model.UsageEvent) (int, error, error) {
	return insertEvents(ctx, &batchTx{Tx: tx}, events)
}

func insertEvents(ctx context.Context, tx *batchTx, events []model.UsageEvent) (int, error, error) {
	if len(events) == 0 {
		return 0, nil, nil
	}
	var d rollupDelta
	n, skips, err := insertRows(ctx, tableUsageEvents, events, func(e *model.UsageEvent) string { return e.DedupKey },
		func(e *model.UsageEvent) (sql.Result, error) {
			kind := e.Kind
			if kind == "" {
				kind = model.KindUsage
			}
			return tx.ExecContext(ctx, `INSERT INTO usage_events (
 dedup_key, tool, model, session_id, project, event_time_unix, observed_time_unix,
 input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, reasoning_tokens, total_tokens,
 request_id, message_id, source_path, kind, raw, provider, service_tier, cost_micro_usd, price_source)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dedup_key) DO NOTHING`,
				e.DedupKey, e.Tool, e.Model, e.SessionID, e.Project, e.EventTime.Unix(), observed(e.EventTime, e.ObservedTime),
				e.InputTokens, e.OutputTokens, e.CacheCreationTokens, e.CacheReadTokens, e.ReasoningTokens, e.TotalTokens,
				e.RequestID, e.MessageID, e.SourcePath, string(kind), nullString(e.Raw), e.Provider, e.ServiceTier, nullCost(*e), e.PriceSource)
		}, func(e *model.UsageEvent, id int64) { d.add(*e, id) })
	if err == nil {
		err = d.apply(ctx, tx)
	}
	return n, skips, err
}

func insertActivityTx(ctx context.Context, tx *batchTx, activity []model.ActivityEvent) (int, error, error) {
	if len(activity) == 0 {
		return 0, nil, nil
	}
	counts := map[string]int64{}
	n, skips, err := insertRows(ctx, tableActivityEvents, activity, func(a *model.ActivityEvent) string { return a.DedupKey },
		func(a *model.ActivityEvent) (sql.Result, error) {
			return tx.ExecContext(ctx, `INSERT INTO activity_events (
 dedup_key,tool,kind,name,session_id,project,model,event_time_unix,observed_time_unix,
 usage_dedup_key,message_id,request_id,turn_seq,calls_in_turn,source_path)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(dedup_key) DO NOTHING`,
				a.DedupKey, a.Tool, string(a.Kind), a.Name, a.SessionID, a.Project, a.Model, a.EventTime.Unix(), observed(a.EventTime, a.ObservedTime),
				a.UsageDedupKey, a.MessageID, a.RequestID, a.TurnSeq, max(1, a.CallsInTurn), a.SourcePath)
		}, func(a *model.ActivityEvent, _ int64) {
			if a.UsageDedupKey != "" {
				counts[a.UsageDedupKey]++
			}
		})
	if err != nil {
		return 0, nil, err
	}
	for key, count := range counts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO activity_usage_counts(usage_dedup_key,activity_count) VALUES(?,?)
 ON CONFLICT(usage_dedup_key) DO UPDATE SET activity_count=activity_count+excluded.activity_count`, key, count); err != nil {
			return 0, nil, fmt.Errorf("store: update activity usage count %s: %w", key, err)
		}
	}
	return n, skips, nil
}

func insertTurnContextsTx(ctx context.Context, tx *batchTx, contexts []model.TurnContext) (int, error, error) {
	return insertRows(ctx, tableTurnContext, contexts, func(c *model.TurnContext) string { return c.UsageDedupKey },
		func(c *model.TurnContext) (sql.Result, error) {
			return tx.ExecContext(ctx, `INSERT INTO usage_turn_context (
 usage_dedup_key,dimension,value,tool,session_id,project,model,event_time_unix,observed_time_unix,source_path)
 VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(usage_dedup_key,dimension) DO NOTHING`,
				c.UsageDedupKey, string(c.Dimension), c.Value, c.Tool, c.SessionID, c.Project, c.Model, c.EventTime.Unix(),
				observed(c.EventTime, c.ObservedTime), c.SourcePath)
		}, nil)
}

// InsertEvents appends new usage keys. Counts remain valid on a SkippedRowsError.
func (l *Ledger) InsertEvents(ctx context.Context, events []model.UsageEvent) (int, error) {
	return l.ApplyEvents(ctx, events, nil)
}

var applySnapshotFault func() error

// ApplySnapshot commits a delta, its new baseline and its checkpoint together.
func (l *Ledger) ApplySnapshot(ctx context.Context, events []model.UsageEvent, state model.AggregateSnapshot, cp *model.SourceCheckpoint) (int, error) {
	return transact(ctx, l.db, func(tx *batchTx) (int, error) {
		inserted, skipErr, err := insertEvents(ctx, tx, events)
		if err != nil {
			return 0, err
		}
		if skipErr != nil {
			return 0, fmt.Errorf("store: snapshot rolled back: %v", skipErr)
		}
		if applySnapshotFault != nil {
			if err := applySnapshotFault(); err != nil {
				return 0, err
			}
		}
		if len(events) == 0 || inserted > 0 {
			if err := upsertState(ctx, tx, state); err != nil {
				return 0, err
			}
			if cp != nil {
				if err := upsertCheckpoint(ctx, tx, *cp); err != nil {
					return 0, err
				}
			}
		}
		return inserted, nil
	})
}

// ApplyEvents commits usage and an optional source checkpoint.
func (l *Ledger) ApplyEvents(ctx context.Context, events []model.UsageEvent, cp *model.SourceCheckpoint) (int, error) {
	res, err := l.ApplyObservation(ctx, events, nil, cp)
	return res.Events, err
}

// ApplyObservation commits events, activity and the source checkpoint together.
func (l *Ledger) ApplyObservation(ctx context.Context, events []model.UsageEvent, activity []model.ActivityEvent, cp *model.SourceCheckpoint) (Applied, error) {
	return l.ApplyBatch(ctx, ObservationBatch{Events: events, Activity: activity, Checkpoint: cp})
}

// ApplyBatch commits one source. SkippedRowsError reports rejected rows after commit.
func (l *Ledger) ApplyBatch(ctx context.Context, b ObservationBatch) (Applied, error) {
	return l.applyBatch(ctx, b, false)
}

func (l *Ledger) applyBatch(ctx context.Context, b ObservationBatch, reconcileClaude bool) (Applied, error) {
	if len(b.Events) == 0 && len(b.Activity) == 0 && len(b.TurnContexts) == 0 && len(b.CodeChanges) == 0 && b.Checkpoint == nil {
		return Applied{}, nil
	}
	r, err := transact(ctx, l.db, func(tx *batchTx) (BatchResult, error) {
		if reconcileClaude {
			var current bool
			if err := tx.QueryRowContext(ctx, `SELECT `+rollupCurrentSQL).Scan(&current); err != nil {
				return BatchResult{}, fmt.Errorf("store: check reconciliation rollup: %w", err)
			}
			if !current {
				return BatchResult{}, fmt.Errorf("store: Claude reconciliation requires a current rollup; call EnsureRollup first")
			}
		}

		return applyBatchTx(ctx, tx, b, reconcileClaude)
	})
	if err != nil {
		return Applied{}, err
	}
	return r.Applied, r.Err
}

// BatchResult reports one source in a committed group.
type BatchResult struct {
	Applied Applied
	Err     error
}

// ApplyBatches isolates each source with a savepoint and commits the group once.
func (l *Ledger) ApplyBatches(ctx context.Context, batches []ObservationBatch) ([]BatchResult, error) {
	if len(batches) == 0 {
		return nil, nil
	}
	return transact(ctx, l.db, func(tx *batchTx) ([]BatchResult, error) {
		if _, err := tx.Tx.ExecContext(ctx, `DELETE FROM source_checkpoints WHERE 0`); err != nil {
			return nil, fmt.Errorf("store: lock ledger: %w", err)
		}
		out := make([]BatchResult, len(batches))
		for i, b := range batches {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT batch`); err != nil {
				return nil, fmt.Errorf("store: open savepoint: %w", err)
			}
			r, err := applyBatchTx(ctx, tx, b, false)
			if err != nil {
				if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO batch`); rerr != nil {
					return nil, errors.Join(err, fmt.Errorf("store: roll back savepoint: %w", rerr))
				}
				r = BatchResult{Err: err}
			}
			if _, err := tx.ExecContext(ctx, `RELEASE batch`); err != nil {
				return nil, fmt.Errorf("store: release savepoint: %w", err)
			}
			out[i] = r
		}
		return out, nil
	})
}

func applyBatchTx(ctx context.Context, tx *batchTx, b ObservationBatch, reconcile bool) (BatchResult, error) {
	var out Applied
	var events, activity, contexts, err error
	out.Events, events, err = insertEvents(ctx, tx, b.Events)
	if err == nil && reconcile {
		err = reconcileClaudeTx(ctx, tx, b.Events)
	}
	if err == nil {
		out.Activity, activity, err = insertActivityTx(ctx, tx, b.Activity)
	}
	if err == nil {
		out.TurnContexts, contexts, err = insertTurnContextsTx(ctx, tx, b.TurnContexts)
	}
	if err == nil {
		out.CodeChanges, err = upsertCodeChangesTx(ctx, tx, b.CodeChanges)
	}
	if err == nil && b.Checkpoint != nil {
		err = upsertCheckpoint(ctx, tx, *b.Checkpoint)
	}
	if err != nil {
		return BatchResult{}, err
	}
	if activity != nil || contexts != nil {
		events = errors.Join(events, activity, contexts)
	}
	return BatchResult{out, events}, nil
}
