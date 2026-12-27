package store

import (
	"context"
	"fmt"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

const rebuildActivityUsageCountsSQL = "INSERT INTO activity_usage_counts(usage_dedup_key,activity_count) " + expectedActivity

// The empty string sorts first, so SQLite can seek past calls without a usage key.
const expectedActivity = `SELECT usage_dedup_key,COUNT(*) AS activity_count FROM activity_events
 WHERE usage_dedup_key>'' GROUP BY usage_dedup_key`

const activityStaleSQL = `SELECT COUNT(*)<>(SELECT COUNT(*) FROM activity_usage_counts)
 OR COUNT(*)<>COUNT(c.activity_count)
 FROM (` + expectedActivity + `) a LEFT JOIN activity_usage_counts c
 ON c.usage_dedup_key=a.usage_dedup_key AND c.activity_count=a.activity_count`

// Matching every group and the cardinality also detects orphan counts.
func (s *Reader) activityUsageCountsStale(ctx context.Context) (bool, error) {
	var stale bool
	err := s.db.QueryRowContext(ctx, activityStaleSQL).Scan(&stale)
	return stale, err
}

func (l *Ledger) rebuildActivityUsageCounts(ctx context.Context) error {
	return l.rebuild(ctx, "DELETE FROM activity_usage_counts;"+rebuildActivityUsageCountsSQL)
}

// ActivityFilter selects calls or turns in [Since, Until). Empty lists allow all values.
type ActivityFilter struct {
	Since, Until                                               time.Time
	Tools, Kinds, Names, Projects, Sessions, Models, Providers []string
	Values, Skills                                             []string // Turn values and the skill-only shorthand
	GroupBy                                                    []string
}

// ActivityBucket divides each turn's tokens and cost among all its calls, including filtered calls.
type ActivityBucket struct {
	Keys                                                                       map[string]string
	OrderedKeys                                                                []string
	Calls, Sessions                                                            int64
	AttributedInput, AttributedOutput, AttributedTotal, AttributedCostMicroUSD int64
	UnattributedCalls, UnpricedCalls, ComputedCostCalls                        int64
}

// ActivitySummary includes distinct session counts per bucket and across the whole query.
type ActivitySummary struct {
	GroupBy []string
	Buckets []ActivityBucket
	Totals  ActivityBucket
}

// ActivityOrder selects the descending measure for call or turn rankings.
type ActivityOrder string

const (
	ActivityByCalls  ActivityOrder = "calls"  // Rank by invocation count.
	ActivityByCost   ActivityOrder = "cost"   // Rank by attributed cost.
	ActivityByTokens ActivityOrder = "tokens" // Rank by attributed tokens.
)

func (o ActivityOrder) orderExpr() (string, error) {
	switch o {
	case ActivityByCalls, "":
		return "calls", nil
	case ActivityByCost:
		return "attributed_cost", nil
	case ActivityByTokens:
		return "attributed_tokens", nil
	default:
		return "", fmt.Errorf("store: invalid activity order %q", o)
	}
}

// Calls split one usage row. Within a single dimension each turn gets the full row.
func attributionMeasures(prefix, divisor string) string {
	sum := func(column string) string { return "COALESCE(SUM(u." + column + divisor + "),0)" }
	return "COUNT(*) AS calls,COUNT(DISTINCT NULLIF(" + prefix + "session_id,''))," +
		sum("input_tokens") + "," + sum("output_tokens") + "," + sum("total_tokens") + " AS attributed_tokens," +
		sum("cost_micro_usd") + ` AS attributed_cost, COUNT(*)-COUNT(u.dedup_key),
 COUNT(u.dedup_key)-COUNT(u.cost_micro_usd),` + computedCostCountSQL("u.cost_micro_usd", "u.price_source")
}

var activitySelectSQL = attributionMeasures("a.", " / COALESCE(c.activity_count,1)")

const activityFromSQL = `
	LEFT JOIN usage_events u ON u.dedup_key = a.usage_dedup_key
	LEFT JOIN expected_activity_counts c ON c.usage_dedup_key = a.usage_dedup_key`

func activityGroupExprs(f ActivityFilter) ([]string, error) {
	return groupColumns(f.GroupBy, "a.", "event_time_unix", "")
}

func activityBucketQuery(groups []string, where, rank string) string {
	prefix := "WITH expected_activity_counts AS (" + expectedActivity + ") "
	from := "activity_events a"
	if where != "" {
		// Restrict the keys, but count all calls for each selected key.
		prefix = `WITH selected_activity AS MATERIALIZED (
 SELECT a.tool,a.kind,a.name,a.session_id,a.project,a.model,a.event_time_unix,a.usage_dedup_key
 FROM activity_events a` + where + `), expected_activity_counts AS (
 SELECT s.usage_dedup_key,COUNT(*) AS activity_count
 FROM (SELECT DISTINCT usage_dedup_key FROM selected_activity WHERE usage_dedup_key<>'') k
 CROSS JOIN activity_events s ON s.usage_dedup_key=k.usage_dedup_key
 GROUP BY s.usage_dedup_key) `
		from = "selected_activity a"
	}
	return prefix + groupedSelect(groups, activitySelectSQL, from+activityFromSQL, rank)
}

type attributionQuery struct {
	sql, prefix, sessions string
	args                  []any
}

func buildAttribution(f ActivityFilter, dim model.TurnDimension, by *ActivityOrder, limit int) (attributionQuery, error) {
	var q attributionQuery
	var rank string
	var err error
	if by != nil {
		if len(f.GroupBy) == 0 {
			return q, fmt.Errorf("store: ranking needs at least one group dimension")
		}
		rank, err = by.orderExpr()
		if err != nil {
			return q, err
		}
	}
	where, args := activityWhere(f, dim)
	if dim == "" {
		groups, err := activityGroupExprs(f)
		if err != nil {
			return q, err
		}
		q.sql = activityBucketQuery(groups, where, rank)
		q.prefix, q.sessions = "a.", "activity_events a"+where
	} else {
		groups, err := groupColumns(f.GroupBy, "c.", "event_time_unix", dim)
		if err != nil {
			return q, err
		}
		q.prefix, q.sessions = "c.", turnContextFromSQL+where
		q.sql = groupedSelect(groups, turnContextSelectSQL, q.sessions, rank)
	}
	if limit > 0 {
		q.sql += " LIMIT ?"
		args = append(args, limit)
	}
	q.args = args
	return q, nil
}

// SummarizeActivity reports call counts and integer shares of usage.
func (s *Reader) SummarizeActivity(ctx context.Context, f ActivityFilter) (*ActivitySummary, error) {
	return s.activity(ctx, f, nil, 0)
}

// TopActivity ranks grouped calls. A nonpositive limit returns all groups.
func (s *Reader) TopActivity(ctx context.Context, f ActivityFilter, by ActivityOrder, limit int) ([]ActivityBucket, error) {
	sum, err := s.activity(ctx, f, &by, limit)
	if err != nil {
		return nil, err
	}
	return sum.Buckets, nil
}

func (s *Reader) activity(ctx context.Context, f ActivityFilter, by *ActivityOrder, limit int) (*ActivitySummary, error) {
	q, err := buildAttribution(f, "", by, limit)
	if err != nil {
		return nil, err
	}
	buckets, err := s.queryActivityBuckets(ctx, q.sql, q.args, f.GroupBy)
	if err != nil {
		return nil, err
	}
	sum := &ActivitySummary{Buckets: buckets}
	if by != nil {
		return sum, nil
	}
	sum.GroupBy = append([]string{}, f.GroupBy...)
	if len(f.GroupBy) == 0 {
		sum.Totals = buckets[0]
		return sum, nil
	}
	for _, b := range buckets {
		t := &sum.Totals
		t.Calls += b.Calls
		t.AttributedInput += b.AttributedInput
		t.AttributedOutput += b.AttributedOutput
		t.AttributedTotal += b.AttributedTotal
		t.AttributedCostMicroUSD += b.AttributedCostMicroUSD
		t.UnattributedCalls += b.UnattributedCalls
		t.UnpricedCalls += b.UnpricedCalls
		t.ComputedCostCalls += b.ComputedCostCalls
	}
	if len(buckets) > 0 {
		sum.Totals.Sessions, err = distinctSessions(ctx, s.db, q.prefix, q.sessions, q.args)
		if err != nil {
			return nil, err
		}
	}
	return sum, nil
}

func (s *Reader) queryActivityBuckets(ctx context.Context, q string, args []any, groupBy []string) ([]ActivityBucket, error) {
	var b ActivityBucket
	return scanGroups(ctx, s.db, q, args, groupBy, &b, &b.Keys, &b.OrderedKeys, &b.Calls, &b.Sessions,
		&b.AttributedInput, &b.AttributedOutput, &b.AttributedTotal, &b.AttributedCostMicroUSD, &b.UnattributedCalls,
		&b.UnpricedCalls, &b.ComputedCostCalls)
}

// ListActivity returns calls ordered by event time and row ID.
func (s *Reader) ListActivity(ctx context.Context, f ActivityFilter) ([]model.ActivityEvent, error) {
	where, args := buildActivityWhere(f)

	q := `SELECT a.id, a.dedup_key, a.tool, a.kind, a.name, a.session_id, a.project, a.model,
		a.event_time_unix, a.observed_time_unix, a.usage_dedup_key, a.message_id, a.request_id,
		a.turn_seq, a.calls_in_turn, a.source_path
		FROM activity_events a` + where + ` ORDER BY a.event_time_unix, a.id`

	var out []model.ActivityEvent
	var a model.ActivityEvent
	var kind string
	var eventUnix, obsUnix int64
	err := scanRows(ctx, s.db, q, args, func() {
		a.Kind = model.ActivityKind(kind)
		a.EventTime = time.Unix(eventUnix, 0).UTC()
		a.ObservedTime = time.Unix(obsUnix, 0).UTC()
		out = append(out, a)
	}, &a.ID, &a.DedupKey, &a.Tool, &kind, &a.Name, &a.SessionID, &a.Project, &a.Model,
		&eventUnix, &obsUnix, &a.UsageDedupKey, &a.MessageID, &a.RequestID, &a.TurnSeq, &a.CallsInTurn, &a.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("store: list activity: %w", err)
	}
	return out, nil
}
