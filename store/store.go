// Package store maintains SQLite usage history, derived reports and recovery snapshots.
// Readers can query a live WAL ledger. Use a single collector for aggregate baselines.
package store

import (
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// Filter selects events in [Since, Until). Zero times and empty lists leave a bound open.
type Filter struct {
	Since, Until                                 time.Time
	Tools, Models, Providers, Projects, Sessions []string
	GroupBy                                      []string // hour, day, week, month, tool, model, provider, project or session
}

// Bucket reports stamped costs only. Sessions counts distinct nonempty IDs.
type Bucket struct {
	Keys                                                      map[string]string
	OrderedKeys                                               []string
	Events, Sessions                                          int64
	Input, Output, CacheCreation, CacheRead, Reasoning, Total int64
	CostMicroUSD, UnpricedEvents, ComputedCostEvents          int64
}

// UnpricedGroup contains the inputs for pricing events without a stored cost.
type UnpricedGroup struct {
	Keys                                                       map[string]string
	OrderedKeys                                                []string
	Tool, Model, Provider, ServiceTier                         string
	Events, Input, Output, CacheCreation, CacheRead, Reasoning int64
}

// Summary contains grouped usage and the totals across all groups.
type Summary struct {
	GroupBy []string
	Buckets []Bucket
	Totals  Bucket
}

// RollupSummary includes the actual UTC quarter-hour bounds used for the report.
type RollupSummary struct {
	GroupBy      []string
	Buckets      []Bucket
	Totals       Bucket
	Since, Until time.Time
}

// ListOption configures the projection or cursor of ListEvents.
type ListOption func(*listOptions)

type listOptions struct {
	includeRaw, keyset bool
	afterEventTime     time.Time
	afterID            int64
	limit              int
}

// WithKeyset selects IDs after afterID in ID order. Nonpositive limits are unlimited.
func WithKeyset(afterID int64, limit int) ListOption {
	return func(o *listOptions) { o.keyset, o.afterID, o.limit = true, afterID, limit }
}

// WithEventTimeKeyset pages in event time and ID order. A zero ID starts the walk.
func WithEventTimeKeyset(after time.Time, afterID int64, limit int) ListOption {
	return func(o *listOptions) { o.keyset, o.afterEventTime, o.afterID, o.limit = false, after, afterID, limit }
}

// WithRaw includes audit data that can contain private transcripts.
func WithRaw() ListOption { return func(o *listOptions) { o.includeRaw = true } }

// Applied counts new history rows and changed code snapshots.
type Applied struct{ Events, Activity, TurnContexts, CodeChanges int }

// ObservationBatch groups one source read with its optional checkpoint.
type ObservationBatch struct {
	Events       []model.UsageEvent
	Activity     []model.ActivityEvent
	TurnContexts []model.TurnContext
	Checkpoint   *model.SourceCheckpoint
	CodeChanges  []model.CodeChange
}

// SourceStat reports counts and time coverage for a tool.
type SourceStat struct {
	Tool                                string
	Models                              []string
	Sessions, Events, Total             int64
	FirstEvent, LastEvent, LastObserved time.Time
}

// DBStats reports database size, schema version and usage coverage.
type DBStats struct {
	Path                                                       string
	Events, Snapshots, DistinctTools, DistinctModel, SizeBytes int64
	EarliestEvent, LatestEvent                                 time.Time
	SchemaVersion                                              int
}
