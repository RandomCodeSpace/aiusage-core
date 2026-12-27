package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

type conditions struct {
	where string
	args  []any
}

func and(where, clause string) string {
	if where == "" {
		return " WHERE " + clause
	}
	return where + " AND " + clause
}

func (c *conditions) filter(column string, values []string) {
	if len(values) == 0 {
		return
	}
	c.where = and(c.where, column+" IN (?"+strings.Repeat(",?", len(values)-1)+")")
	for _, v := range values {
		c.args = append(c.args, v)
	}
}

func (c *conditions) period(column string, since, until time.Time) {
	if !since.IsZero() {
		c.where = and(c.where, column+" >= ?")
		c.args = append(c.args, since.Unix())
	}
	if !until.IsZero() {
		c.where = and(c.where, column+" < ?")
		c.args = append(c.args, until.Unix())
	}
}

func usageWhere(f Filter, stamp string) (string, []any) {
	var c conditions
	c.period(stamp, f.Since, f.Until)
	c.filter("tool", f.Tools)
	c.filter("model", f.Models)
	c.filter("provider", f.Providers)
	c.filter("project", f.Projects)
	c.filter("session_id", f.Sessions)
	return c.where, c.args
}

func buildActivityWhere(f ActivityFilter) (string, []any) { return activityWhere(f, "") }

func activityWhere(f ActivityFilter, dim model.TurnDimension) (string, []any) {
	var c conditions
	prefix, provider := "a.", "(SELECT u.provider FROM usage_events u WHERE u.dedup_key=a.usage_dedup_key)"
	if dim != "" {
		prefix, provider = "c.", "u.provider"
		c.where, c.args = " WHERE c.dimension=?", []any{string(dim)}
		c.filter("c.value", f.Values)
		c.filter("c.value", f.Skills)
	} else {
		c.filter("a.kind", f.Kinds)
		c.filter("a.name", f.Names)
	}
	c.period(prefix+"event_time_unix", f.Since, f.Until)
	c.filter(prefix+"tool", f.Tools)
	c.filter(prefix+"project", f.Projects)
	c.filter(prefix+"session_id", f.Sessions)
	c.filter(prefix+"model", f.Models)
	c.filter(provider, f.Providers)
	return c.where, c.args
}

var timeFormats = map[string]string{"hour": "%Y-%m-%d %H", "day": "%Y-%m-%d", "week": "%Y-W%W", "month": "%Y-%m"}

// Only fixed column names and validated turn dimensions may enter SQL.
func groupColumns(names []string, prefix, stamp string, dim model.TurnDimension) ([]string, error) {
	cols := make([]string, len(names))
	for i, name := range names {
		switch {
		case timeFormats[name] != "":
			cols[i] = "strftime('" + timeFormats[name] + "', " + prefix + stamp + ", 'unixepoch', 'localtime')"
		case name == "session":
			cols[i] = prefix + "session_id"
		case name == "tool" || name == "model" || name == "project":
			cols[i] = prefix + name
		case prefix == "" && name == "provider":
			cols[i] = name
		case prefix == "a." && (name == "kind" || name == "name"):
			cols[i] = prefix + name
		case dim != "" && (name == "value" || name == string(dim)):
			cols[i] = "c.value"
		default:
			return nil, fmt.Errorf("store: invalid group dimension %q", name)
		}
	}
	return cols, nil
}

func groupedSelect(groups []string, measures, source, rank string) string {
	if len(groups) == 0 {
		return "SELECT " + measures + " FROM " + source
	}
	cols := strings.Join(groups, ", ")
	if rank != "" {
		rank += " DESC, "
	}
	return "SELECT " + cols + ", " + measures + " FROM " + source + " GROUP BY " + cols + " ORDER BY " + rank + cols
}

// scanRows reuses the same destinations on every row. Capture values by copy in accept.
func scanRows(ctx context.Context, db rowsQuerier, q string, args []any, accept func(), dest ...any) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		accept()
	}
	return rows.Err()
}

// Reuse scan storage. Each result owns its keys and their order.
func scanGroups[T any](ctx context.Context, db rowsQuerier, q string, args []any, names []string,
	row *T, keys *map[string]string, order *[]string, measures ...any) ([]T, error) {
	vals := make([]string, len(names))
	dest := make([]any, len(names), len(names)+len(measures))
	for i := range vals {
		dest[i] = &vals[i]
	}
	dest = append(dest, measures...)
	var out []T
	err := scanRows(ctx, db, q, args, func() {
		if len(names) > 0 {
			m := make(map[string]string, len(names))
			for i, k := range names {
				m[k] = vals[i]
			}
			*keys, *order = m, append([]string{}, names...)
		}
		out = append(out, *row)
	}, dest...)
	if err != nil {
		return nil, fmt.Errorf("store: group query: %w", err)
	}
	return out, nil
}

func distinctSessions(ctx context.Context, db rowQuerier, prefix, source string, args []any) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(DISTINCT NULLIF("+prefix+"session_id,'')) FROM "+source, args...).Scan(&n)
	return n, err
}

const tokenSums = `COALESCE(SUM(input_tokens),0),COALESCE(SUM(output_tokens),0),
 COALESCE(SUM(cache_creation_tokens),0),COALESCE(SUM(cache_read_tokens),0),COALESCE(SUM(reasoning_tokens),0)`
const usageSums = `COUNT(DISTINCT NULLIF(session_id,'')),` + tokenSums + `,
 COALESCE(SUM(total_tokens),0),COALESCE(SUM(cost_micro_usd),0),`

var eventMeasures = "COUNT(*)," + usageSums + "COUNT(*)-COUNT(cost_micro_usd)," + computedCostCountSQL("cost_micro_usd", "price_source") + ",1"

const rollupMeasures = "COALESCE(SUM(events),0)," + usageSums + `COALESCE(SUM(unpriced_events),0),
 COALESCE(SUM(CASE WHEN price_class='computed' THEN events ELSE 0 END),0),`

// Summarize reports exact usage over [Since, Until), grouping calendar dates in local time.
func (s *Reader) Summarize(ctx context.Context, f Filter) (*Summary, error) {
	if rollupRangeAligned(f.Since, time.Time{}) {
		sum, err := s.summary(ctx, f, true, true)
		if sum != nil || err != nil {
			return sum, err
		}
	}
	return s.summarizeLedger(ctx, f)
}

func (s *Reader) summarizeLedger(ctx context.Context, f Filter) (*Summary, error) {
	return s.summary(ctx, f, false, false)
}

// SummarizeRollup reports the outward-rounded UTC quarter hours and their totals.
func (s *Reader) SummarizeRollup(ctx context.Context, f Filter) (*RollupSummary, error) {
	f.Since, f.Until = snapRollupRange(f.Since, f.Until)
	sum, err := s.summary(ctx, f, true, false)
	if err != nil {
		return nil, err
	}
	return &RollupSummary{sum.GroupBy, sum.Buckets, sum.Totals, f.Since, f.Until}, nil
}

func (s *Reader) summary(ctx context.Context, f Filter, rollup, check bool) (*Summary, error) {
	stamp, from, measures := "event_time_unix", "usage_events", eventMeasures
	if rollup {
		stamp, from, measures = "bucket_start_unix", "usage_rollup", rollupMeasures+"1"
	}
	groups, err := groupColumns(f.GroupBy, "", stamp, "")
	if err != nil {
		return nil, err
	}
	where, args := usageWhere(f, stamp)
	sessions := from + where
	if check {
		if !rollupRangeAligned(time.Time{}, f.Until) {
			from, sessions, args = endingSources(f)
			where = ""
		}
		measures = rollupMeasures + rollupCurrentSQL
		where = and(where, rollupCurrentSQL)
	}
	// The grouped pass and the total distinct count must observe one commit.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var b Bucket
	current := !check
	q := groupedSelect(groups, measures, from+where, "")
	buckets, err := scanGroups(ctx, tx, q, args, f.GroupBy, &b, &b.Keys, &b.OrderedKeys,
		&b.Events, &b.Sessions, &b.Input, &b.Output, &b.CacheCreation, &b.CacheRead, &b.Reasoning, &b.Total,
		&b.CostMicroUSD, &b.UnpricedEvents, &b.ComputedCostEvents, &current)
	if err != nil || !current {
		return nil, err
	}
	sum := &Summary{GroupBy: append([]string{}, f.GroupBy...), Buckets: buckets}
	if len(groups) == 0 {
		sum.Totals = b
		return sum, nil
	}
	t := &sum.Totals
	for _, r := range buckets {
		t.Events += r.Events
		t.Input += r.Input
		t.Output += r.Output
		t.CacheCreation += r.CacheCreation
		t.CacheRead += r.CacheRead
		t.Reasoning += r.Reasoning
		t.Total += r.Total
		t.CostMicroUSD += r.CostMicroUSD
		t.UnpricedEvents += r.UnpricedEvents
		t.ComputedCostEvents += r.ComputedCostEvents
	}
	if len(buckets) > 0 {
		t.Sessions, err = distinctSessions(ctx, tx, "", sessions, args)
		if err != nil {
			return nil, err
		}
	}
	return sum, nil
}

// UnpricedGroups splits unstamped usage by report keys and billing attributes.
func (s *Reader) UnpricedGroups(ctx context.Context, f Filter) ([]UnpricedGroup, error) {
	if rollupRangeAligned(f.Since, f.Until) {
		rows, err := s.unpriced(ctx, f, true)
		if len(rows) > 0 || err != nil {
			return rows, err
		}
		var current bool
		if err = s.db.QueryRowContext(ctx, "SELECT "+rollupCurrentSQL).Scan(&current); err != nil || current {
			return nil, err
		}
	}
	return s.unpricedGroupsLedger(ctx, f)
}

func (s *Reader) unpricedGroupsLedger(ctx context.Context, f Filter) ([]UnpricedGroup, error) {
	return s.unpriced(ctx, f, false)
}

func (s *Reader) unpriced(ctx context.Context, f Filter, rollup bool) ([]UnpricedGroup, error) {
	stamp, from, clause, count := "event_time_unix", "usage_events", "cost_micro_usd IS NULL", "COUNT(*)"
	if rollup {
		stamp, from, clause, count = "bucket_start_unix", "usage_rollup", "price_class='unpriced' AND "+rollupCurrentSQL, "SUM(events)"
	}
	groups, err := groupColumns(f.GroupBy, "", stamp, "")
	if err != nil {
		return nil, err
	}
	groups = append(groups, "tool", "model", "provider", "service_tier")
	where, args := usageWhere(f, stamp)
	q := groupedSelect(groups, count+","+tokenSums, from+and(where, clause), "")
	var g UnpricedGroup
	return scanGroups(ctx, s.db, q, args, f.GroupBy, &g, &g.Keys, &g.OrderedKeys, &g.Tool, &g.Model, &g.Provider,
		&g.ServiceTier, &g.Events, &g.Input, &g.Output, &g.CacheCreation, &g.CacheRead, &g.Reasoning)
}
