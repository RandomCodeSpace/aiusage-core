package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	priceClassUnpriced = "unpriced"
	priceClassComputed = "computed"
	priceClassVendor   = "vendor"
)

const rollupWatermarkKey = "rollup_watermark"

const rollupBucketSeconds = 900

func bucketStartUnix(sec int64) int64 {
	return sec - ((sec%rollupBucketSeconds)+rollupBucketSeconds)%rollupBucketSeconds
}

const bucketStartSQL = `(event_time_unix - ((event_time_unix % 900) + 900) % 900)`

var rollupPriceClassSQL = `CASE
	WHEN cost_micro_usd IS NULL THEN '` + priceClassUnpriced + `'
	WHEN ` + vendorPriceSourceSQL("price_source") + ` THEN '` + priceClassVendor + `'
	ELSE '` + priceClassComputed + `' END`

type rollupKey struct {
	bucket                                                           int64
	tool, model, project, session, provider, serviceTier, priceClass string
}
type rollupCell struct {
	input, output, cacheCreation, cacheRead, reasoning, total, events, costMicroUSD, unpriced int64
}

type rollupDelta struct {
	first rollupKey
	cell  rollupCell
	more  map[rollupKey]*rollupCell
	maxID int64
}

// Every populated key has a price class, even when its event has ID zero.
func (d *rollupDelta) empty() bool { return d.first.priceClass == "" }

func (d *rollupDelta) cells(yield func(rollupKey, *rollupCell) bool) {
	if d.empty() || !yield(d.first, &d.cell) {
		return
	}
	for k, c := range d.more {
		if !yield(k, c) {
			return
		}
	}
}

func (d *rollupDelta) add(e model.UsageEvent, id int64) {
	d.adjust(e, id, 1)
}

func (d *rollupDelta) adjust(e model.UsageEvent, id, sign int64) {
	k := rollupKey{bucketStartUnix(e.EventTime.Unix()), e.Tool, e.Model, e.Project, e.SessionID, e.Provider, e.ServiceTier, eventPriceClass(e)}
	c := &d.cell
	if d.empty() {
		d.first = k
	} else if k != d.first {
		c = d.more[k]
		if c == nil {
			if d.more == nil {
				d.more = make(map[rollupKey]*rollupCell)
			}
			c = &rollupCell{}
			d.more[k] = c
		}
	}
	c.input += sign * e.InputTokens
	c.output += sign * e.OutputTokens
	c.cacheCreation += sign * e.CacheCreationTokens
	c.cacheRead += sign * e.CacheReadTokens
	c.reasoning += sign * e.ReasoningTokens
	c.total += sign * e.TotalTokens
	c.events += sign
	if cost, ok := e.Cost(); ok {
		c.costMicroUSD += sign * cost
	} else {
		c.unpriced += sign
	}
	d.maxID = max(d.maxID, id)
}

func eventPriceClass(e model.UsageEvent) string {
	if _, ok := e.Cost(); !ok {
		return priceClassUnpriced
	}
	if model.PriceProvenance(e.PriceSource) == model.CostVendor {
		return priceClassVendor
	}
	return priceClassComputed
}

const rollupColumns = `bucket_start_unix,tool,model,project,session_id,provider,service_tier,price_class,
 input_tokens,output_tokens,cache_creation_tokens,cache_read_tokens,reasoning_tokens,total_tokens,
 events,cost_micro_usd,unpriced_events`

const rollupUpsertSQL = `INSERT INTO usage_rollup (` + rollupColumns + `) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(bucket_start_unix,tool,model,project,session_id,provider,service_tier,price_class) DO UPDATE SET
 input_tokens=input_tokens+excluded.input_tokens,output_tokens=output_tokens+excluded.output_tokens,
 cache_creation_tokens=cache_creation_tokens+excluded.cache_creation_tokens,
 cache_read_tokens=cache_read_tokens+excluded.cache_read_tokens,
 reasoning_tokens=reasoning_tokens+excluded.reasoning_tokens,total_tokens=total_tokens+excluded.total_tokens,
 events=events+excluded.events,cost_micro_usd=cost_micro_usd+excluded.cost_micro_usd,
 unpriced_events=unpriced_events+excluded.unpriced_events`

func (d *rollupDelta) apply(ctx context.Context, tx *batchTx) error {
	if d.empty() {
		return nil
	}
	for k, c := range d.cells {
		if _, err := tx.ExecContext(ctx, rollupUpsertSQL,
			k.bucket, k.tool, k.model, k.project, k.session,
			k.provider, k.serviceTier, k.priceClass,
			c.input, c.output, c.cacheCreation, c.cacheRead,
			c.reasoning, c.total, c.events, c.costMicroUSD, c.unpriced,
		); err != nil {
			return fmt.Errorf("store: rollup upsert (bucket=%d tool=%s): %w", k.bucket, k.tool, err)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO schema_meta(key,value) VALUES(?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value
 WHERE CAST(excluded.value AS INTEGER)>CAST(schema_meta.value AS INTEGER)`, rollupWatermarkKey, d.maxID)
	if err != nil {
		return fmt.Errorf("store: record rollup watermark: %w", err)
	}
	return nil
}

func rollupWatermark(ctx context.Context, q rowQuerier) (int64, error) {
	var mark int64
	err := q.QueryRowContext(ctx, `SELECT value FROM schema_meta WHERE key=?`, rollupWatermarkKey).Scan(&mark)
	if err == sql.ErrNoRows {
		return -1, nil
	}
	return mark, err
}

// RebuildRollup replaces the UTC quarter-hour totals in one transaction.
func (l *Ledger) RebuildRollup(ctx context.Context) error {
	return l.rebuild(ctx, `DELETE FROM usage_rollup;
 INSERT INTO usage_rollup (`+rollupColumns+`)
 SELECT `+bucketStartSQL+`,tool,model,project,session_id,provider,service_tier,`+rollupPriceClassSQL+`,
 `+tokenSums+`,SUM(total_tokens),COUNT(*),COALESCE(SUM(cost_micro_usd),0),COUNT(*)-COUNT(cost_micro_usd)
 FROM usage_events GROUP BY 1,2,3,4,5,6,7,8;
 INSERT INTO schema_meta(key,value) VALUES('rollup_watermark',(SELECT COALESCE(MAX(id),0) FROM usage_events))
 ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
}

func (l *Ledger) rebuild(ctx context.Context, script string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, script); err != nil {
		return fmt.Errorf("store: rebuild derived data: %w", err)
	}
	return tx.Commit()
}

// EnsureRollup checks both derived tables and reports whether it repaired either.
func (l *Ledger) EnsureRollup(ctx context.Context) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.refresh(ctx); err != nil {
		return false, err
	}
	if l.cache.clean {
		return false, nil
	}

	stale, err := l.RollupStale(ctx)
	if err != nil {
		return false, err
	}
	if stale {
		if err := l.RebuildRollup(ctx); err != nil {
			return false, err
		}
	}
	activityStale, err := l.activityUsageCountsStale(ctx)
	if err != nil {
		return stale, err
	}
	if activityStale {
		if err := l.rebuildActivityUsageCounts(ctx); err != nil {
			return stale, err
		}
	}
	l.cache.clean = !stale && !activityStale
	return !l.cache.clean, nil
}

const rollupStatusSQL = `COALESCE((SELECT value FROM schema_meta WHERE key='rollup_watermark'),'0'),
 (SELECT COALESCE(MAX(id),0) FROM usage_events),(SELECT COALESCE(SUM(events),0) FROM usage_rollup)`

// RollupStale compares the watermark and event counts with the ledger.
func (s *Reader) RollupStale(ctx context.Context) (bool, error) {
	var mark, last, events, count int64
	err := s.db.QueryRowContext(ctx, "SELECT "+rollupStatusSQL+",(SELECT COUNT(*) FROM usage_events)").Scan(&mark, &last, &events, &count)
	if err != nil {
		return false, fmt.Errorf("store: check rollup: %w", err)
	}
	return max(0, mark) != last || events != count, nil
}

const rollupCurrentSQL = `(COALESCE((
	SELECT CAST(value AS INTEGER) FROM schema_meta WHERE key='rollup_watermark'
),0) = (SELECT COALESCE(MAX(id),0) FROM usage_events))`

func rollupRangeAligned(since, until time.Time) bool {
	aligned := func(t time.Time) bool {
		return t.IsZero() || (t.Nanosecond() == 0 && bucketStartUnix(t.UTC().Unix()) == t.UTC().Unix())
	}
	return aligned(since) && aligned(until)
}

func exactEndingRollupSource(f Filter) (string, []any) {
	from, _, args := endingSources(f)
	return from, args
}

func endingSources(f Filter) (string, string, []any) {
	boundary := time.Unix(bucketStartUnix(f.Until.Unix()), 0).UTC()
	head := f
	head.Until = boundary
	rollupWhere, args := usageWhere(head, "bucket_start_unix")
	tail := f
	if tail.Since.IsZero() || tail.Since.Before(boundary) {
		tail.Since = boundary
	}
	eventWhere, eventArgs := usageWhere(tail, "event_time_unix")
	args = append(args, eventArgs...)
	const dimensions = "tool, model, project, session_id, provider, service_tier, "
	const tokens = "input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, reasoning_tokens, total_tokens, "
	from := "(SELECT bucket_start_unix, " + dimensions + tokens +
		"events, cost_micro_usd, unpriced_events, price_class FROM usage_rollup" + rollupWhere +
		" UNION ALL SELECT event_time_unix AS bucket_start_unix, " + dimensions + tokens +
		"1 AS events, COALESCE(cost_micro_usd,0) AS cost_micro_usd, " +
		"CASE WHEN cost_micro_usd IS NULL THEN 1 ELSE 0 END AS unpriced_events, " +
		rollupPriceClassSQL + " AS price_class FROM usage_events" + eventWhere + ")"
	sessions := "(SELECT session_id FROM usage_rollup" + rollupWhere + " UNION ALL SELECT session_id FROM usage_events" + eventWhere + ")"
	return from, sessions, args
}

func snapRollupRange(since, until time.Time) (time.Time, time.Time) {
	var lo, hi time.Time
	if !since.IsZero() {
		lo = time.Unix(bucketStartUnix(since.UTC().Unix()), 0).UTC()
	}
	if !until.IsZero() {
		u := until.UTC().Unix()
		b := bucketStartUnix(u)
		if b != u {
			b += rollupBucketSeconds
		}
		hi = time.Unix(b, 0).UTC()
	}
	return lo, hi
}
