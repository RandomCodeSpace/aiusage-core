package store

import (
	"context"
	"fmt"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// TurnContextBucket attributes a turn's full usage to a single dimension.
type TurnContextBucket struct {
	Keys                                                 map[string]string
	OrderedKeys                                          []string
	Turns, Sessions                                      int64
	InputTokens, OutputTokens, TotalTokens, CostMicroUSD int64
	UnjoinedTurns, UnpricedTurns, ComputedCostTurns      int64
}

// TurnContextSummary covers one dimension. Adding dimensions counts turns more than once.
type TurnContextSummary struct {
	Dimension model.TurnDimension
	GroupBy   []string
	Buckets   []TurnContextBucket
	Totals    TurnContextBucket
}

// SkillCostBucket preserves the skill-specific name for a turn bucket.
type SkillCostBucket = TurnContextBucket

// SkillCostSummary preserves the skill-specific name for a turn summary.
type SkillCostSummary = TurnContextSummary

var turnContextSelectSQL = attributionMeasures("c.", "")

const turnContextFromSQL = `usage_turn_context c
	LEFT JOIN usage_events u ON u.dedup_key = c.usage_dedup_key`

func checkTurnContextFilter(dim model.TurnDimension, f ActivityFilter) error {
	if !dim.Valid() {
		return fmt.Errorf("store: unknown turn-context dimension %q; want one of %v",
			dim, model.TurnDimensions())
	}
	if len(f.Kinds) > 0 {
		return fmt.Errorf("store: ActivityFilter.Kinds selects activity kinds and cannot restrict turn contexts; drop it")
	}
	if len(f.Names) > 0 {
		return fmt.Errorf("store: ActivityFilter.Names selects tool/skill/hook call names and cannot restrict turn contexts; use Values instead")
	}

	if len(f.Skills) > 0 && dim != model.DimensionSkill {
		return fmt.Errorf(
			"store: ActivityFilter.Skills restricts the %q dimension and cannot restrict %q; use Values instead",
			model.DimensionSkill, dim)
	}
	return nil
}

// SummarizeTurnContext attributes each matching turn once along dim.
func (s *Reader) SummarizeTurnContext(ctx context.Context, dim model.TurnDimension, f ActivityFilter) (*TurnContextSummary, error) {
	return s.turns(ctx, dim, f, nil, 0)
}

// TopTurnContext ranks values within a single dimension.
func (s *Reader) TopTurnContext(ctx context.Context, dim model.TurnDimension, f ActivityFilter, by ActivityOrder, limit int) ([]TurnContextBucket, error) {
	sum, err := s.turns(ctx, dim, f, &by, limit)
	if err != nil {
		return nil, err
	}
	return sum.Buckets, nil
}

func (s *Reader) turns(ctx context.Context, dim model.TurnDimension, f ActivityFilter, by *ActivityOrder, limit int) (*TurnContextSummary, error) {
	if err := checkTurnContextFilter(dim, f); err != nil {
		return nil, err
	}
	q, err := buildAttribution(f, dim, by, limit)
	if err != nil {
		return nil, err
	}
	var b TurnContextBucket
	buckets, err := scanGroups(ctx, s.db, q.sql, q.args, f.GroupBy, &b, &b.Keys, &b.OrderedKeys, &b.Turns, &b.Sessions,
		&b.InputTokens, &b.OutputTokens, &b.TotalTokens, &b.CostMicroUSD, &b.UnjoinedTurns,
		&b.UnpricedTurns, &b.ComputedCostTurns)
	if err != nil {
		return nil, err
	}
	sum := &TurnContextSummary{Dimension: dim, Buckets: buckets}
	if by != nil {
		return sum, nil
	}
	sum.GroupBy = append([]string{}, f.GroupBy...)
	if len(f.GroupBy) == 0 {
		sum.Totals = b
		return sum, nil
	}
	for _, b := range buckets {
		sum.Totals.Turns += b.Turns
		sum.Totals.InputTokens += b.InputTokens
		sum.Totals.OutputTokens += b.OutputTokens
		sum.Totals.TotalTokens += b.TotalTokens
		sum.Totals.CostMicroUSD += b.CostMicroUSD
		sum.Totals.UnjoinedTurns += b.UnjoinedTurns
		sum.Totals.UnpricedTurns += b.UnpricedTurns
		sum.Totals.ComputedCostTurns += b.ComputedCostTurns
	}
	if len(buckets) > 0 {
		n, err := distinctSessions(ctx, s.db, q.prefix, q.sessions, q.args)
		if err != nil {
			return nil, err
		}
		sum.Totals.Sessions = n
	}
	return sum, nil
}

// SummarizeSkillCost reports usage for the skill dimension.
func (s *Reader) SummarizeSkillCost(ctx context.Context, f ActivityFilter) (*SkillCostSummary, error) {
	return s.SummarizeTurnContext(ctx, model.DimensionSkill, f)
}

// TopSkillCost ranks values in the skill dimension.
func (s *Reader) TopSkillCost(ctx context.Context, f ActivityFilter, by ActivityOrder, limit int) ([]SkillCostBucket, error) {
	return s.TopTurnContext(ctx, model.DimensionSkill, f, by, limit)
}
