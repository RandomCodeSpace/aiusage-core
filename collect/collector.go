// Package collect reads adapter sources and commits observations with their checkpoints.
package collect

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

var nowFn = func() time.Time { return time.Now().UTC() }

// Pricer values an unstamped event in micro-USD. A false result leaves the cost unknown.
type Pricer interface {
	PriceEvent(e model.UsageEvent) (microUSD int64, source string, ok bool)
}

// Refresher lets a pricer refresh its rates before a pass.
type Refresher interface {
	Refresh(ctx context.Context) error
}

// Option configures collection.
type Option func(*cycleOptions)

type cycleOptions struct {
	pricer          Pricer
	noRaw           bool
	onCycle         func(CycleStats, error)
	reconcileClaude bool
	trigger         <-chan struct{}
	minInterval     time.Duration
}

// WithPricer prices new events and enables historical sync for revisioned pricers.
func WithPricer(p Pricer) Option {
	return func(o *cycleOptions) { o.pricer = p }
}

// WithClaudeReconciliation rereads Claude sources to reconcile growing counters.
func WithClaudeReconciliation() Option {
	return func(o *cycleOptions) { o.reconcileClaude = true }
}

type claudeReconciler interface {
	ReconcileClaudeBatch(context.Context, store.ObservationBatch) (store.Applied, error)
}

// WithCycleCallback runs fn after each pass of Run, before the next pass.
func WithCycleCallback(fn func(CycleStats, error)) Option {
	return func(o *cycleOptions) { o.onCycle = fn }
}

// WithTrigger lets Run coalesce collection requests from ch.
func WithTrigger(ch <-chan struct{}) Option {
	return func(o *cycleOptions) { o.trigger = ch }
}

// WithMinInterval sets the minimum gap between pass starts, with a one-second floor.
func WithMinInterval(interval time.Duration) Option {
	return func(o *cycleOptions) { o.minInterval = interval }
}

// WithoutRaw omits raw payloads from both usage and aggregate state.
func WithoutRaw() Option {
	return func(o *cycleOptions) { o.noRaw = true }
}

// CycleStats reports observed rows before deduplication and committed changes.
type CycleStats struct {
	Adapters, Sources, SourcesFailed       int
	EventsInserted, EventsSeen, Snapshots  int
	Errors                                 []string
	PricesSynced                           int
	ActivitySeen, ActivityInserted         int
	TurnContextsSeen, TurnContextsInserted int
	RollupRebuilt, Canceled                bool
	CodeChangesUpdated                     int
}

// AllFailed reports whether errors prevented progress on every source.
func (s CycleStats) AllFailed() bool {
	return len(s.Errors) > 0 && s.SourcesFailed == s.Sources
}

func options(opts []Option) cycleOptions {
	if len(opts) == 0 {
		return cycleOptions{}
	}
	var o cycleOptions
	for _, fn := range opts {
		fn(&o)
	}
	return o
}

// RunOnce collects one pass. Per-source errors are reported in CycleStats.
func RunOnce(ctx context.Context, reg *adapter.Registry, st Store, dc adapter.DiscoverConfig, opts ...Option) (stats CycleStats, err error) {
	o := options(opts)
	defer func() { stats.Canceled = err != nil && ctx.Err() != nil }()
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	at := nowFn()
	reconciler, _ := st.(claudeReconciler)
	if o.reconcileClaude && reconciler == nil {
		return stats, fmt.Errorf("collect: Claude reconciliation requires a store with ReconcileClaudeBatch")
	}
	if rebuilt, err := st.EnsureRollup(ctx); err != nil {
		stats.Errors = append(stats.Errors, fmt.Sprintf("rollup: %v", err))
	} else {
		stats.RollupRebuilt = rebuilt
	}
	if o.pricer != nil {
		stats.PricesSynced, err = syncPrices(ctx, st, o.pricer)
		if err != nil {
			stats.Errors = append(stats.Errors, fmt.Sprintf("price sync: %v", err))
		}
	}
	var group batchGroup
	group.store, _ = st.(batchStore)
	if group.store != nil {
		defer group.flush(ctx, &stats)
	}
	for _, ad := range reg.All() {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.Adapters++
		tool := ad.ID()
		reconcile := o.reconcileClaude && tool == model.ToolClaudeCode
		sources, err := ad.Discover(ctx, dc)
		if err != nil {
			stats.Errors = append(stats.Errors, fmt.Sprintf("discover %s: %v", tool, err))
		}
		for _, src := range sources {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			stats.Sources++
			if group.holds(src) {
				group.flush(ctx, &stats)
			}
			obs, readErr := collectSource(ctx, ad, st, src, reconcile)
			if readErr != nil {
				stats.Errors = append(stats.Errors, fmt.Sprintf("collect %s %s: %v", tool, src.Path, readErr))
			}
			source := groupSource{tool, src.Path, readErr != nil}
			grouped := group.store != nil && len(obs.Snapshots) == 0 && !reconcile
			if grouped && ctx.Err() != nil {
				if source.failed {
					stats.SourcesFailed++
				}
				return stats, ctx.Err()
			}
			if !grouped {
				group.flush(ctx, &stats)
			}
			b := o.stamp(obs, at)
			if grouped {
				group.add(ctx, &stats, source, b)
				continue
			}
			var r store.BatchResult
			if !emptyBatch(b) {
				if reconcile {
					r.Applied, r.Err = reconciler.ReconcileClaudeBatch(ctx, b)
				} else {
					r.Applied, r.Err = st.ApplyBatch(ctx, b)
				}
			}
			progressed := stats.record(source, b, r)
			clean := r.Err == nil
			for i, snap := range obs.Snapshots {
				stats.Snapshots++
				if o.noRaw {
					snap.Raw = ""
				}
				// Only the last successful baseline can advance a source checkpoint.
				var cp *model.SourceCheckpoint
				if clean && i == len(obs.Snapshots)-1 {
					cp = obs.Checkpoint
				}
				n, advanced, err := storeSnapshot(ctx, st, snap, at, cp, o.pricer)
				clean = clean && advanced
				if err != nil {
					stats.Errors = append(stats.Errors, fmt.Sprintf("snapshot %s %s: %v", snap.Tool, snap.Key, err))
					source.failed = true
					continue
				}
				stats.EventsInserted += n
				progressed = true
			}
			if (source.failed || r.Err != nil) && !progressed {
				stats.SourcesFailed++
			}
		}
	}
	return stats, ctx.Err()
}

func syncPrices(ctx context.Context, st Store, p Pricer) (int, error) {
	if r, ok := p.(Refresher); ok {
		_ = r.Refresh(ctx)
	}
	versioned, ok := p.(interface{ Revision() string })
	if !ok {
		return 0, nil
	}
	revision := versioned.Revision()
	syncer, ok := st.(interface {
		SyncUnpriced(context.Context, string, func(model.UsageEvent) (int64, string, bool)) (int, error)
	})
	if !ok || revision == "" {
		return 0, nil
	}
	price := p.PriceEvent
	if stored, ok := p.(interface {
		PriceStoredEvent(model.UsageEvent) (int64, string, bool)
	}); ok {
		price = stored.PriceStoredEvent
	}
	return syncer.SyncUnpriced(ctx, revision, price)
}

func collectSource(ctx context.Context, ad adapter.Adapter, st Store, src adapter.Source, reconcile bool) (adapter.Observation, error) {
	inc, ok := ad.(adapter.Incremental)
	if !ok || reconcile {
		return ad.Collect(ctx, src)
	}
	cp, err := st.Checkpoint(ctx, src.Tool, src.Path)
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("load checkpoint: %w", err)
	}
	return inc.CollectIncremental(ctx, src, cp)
}

func emptyBatch(b store.ObservationBatch) bool {
	return len(b.Events) == 0 && len(b.Activity) == 0 && len(b.TurnContexts) == 0 && len(b.CodeChanges) == 0 && b.Checkpoint == nil
}

// Adapters can reuse their slices. Stamp private copies in a single pass.
func (o *cycleOptions) stamp(obs adapter.Observation, at time.Time) store.ObservationBatch {
	var b store.ObservationBatch
	if len(obs.Snapshots) == 0 {
		b.Checkpoint = obs.Checkpoint
	}
	if n := len(obs.Events); n > 0 {
		b.Events = make([]model.UsageEvent, n)
		for i, e := range obs.Events {
			if o.noRaw {
				e.Raw = ""
			}
			if e.ObservedTime.IsZero() {
				e.ObservedTime = at
			}
			stampCost(o.pricer, &e)
			b.Events[i] = e
		}
	}
	if n := len(obs.Activity); n > 0 {
		b.Activity = make([]model.ActivityEvent, n)
		for i, a := range obs.Activity {
			if a.ObservedTime.IsZero() {
				a.ObservedTime = at
			}
			b.Activity[i] = a
		}
	}
	if n := len(obs.TurnContexts); n > 0 {
		b.TurnContexts = make([]model.TurnContext, n)
		for i, c := range obs.TurnContexts {
			if c.ObservedTime.IsZero() {
				c.ObservedTime = at
			}
			b.TurnContexts[i] = c
		}
	}
	if n := len(obs.CodeChanges); n > 0 {
		b.CodeChanges = make([]model.CodeChange, n)
		for i, c := range obs.CodeChanges {
			if c.ObservedTime.IsZero() {
				c.ObservedTime = at
			}
			b.CodeChanges[i] = c
		}
	}
	return b
}

func stampCost(p Pricer, e *model.UsageEvent) {
	if p == nil || e.CostMicroUSD != nil {
		return
	}
	if micro, source, ok := p.PriceEvent(*e); ok {
		e.SetCost(micro, source)
	}
}

func storeSnapshot(ctx context.Context, st Store, s model.AggregateSnapshot, observedAt time.Time, cp *model.SourceCheckpoint, p Pricer) (int, bool, error) {
	last, err := st.LastState(ctx, s.Tool, s.Key)
	if err != nil {
		return 0, false, fmt.Errorf("last state: %w", err)
	}

	if last != nil && snapshotUnchanged(*last, s) {
		if cp != nil {
			if _, err := st.ApplyEvents(ctx, nil, cp); err != nil {
				return 0, false, fmt.Errorf("checkpoint: %w", err)
			}
		}
		return 0, true, nil
	}

	d := snapshotDelta(last, s)

	var events []model.UsageEvent
	if d.hasPositive() {
		ev := syntheticEvent(s, d, observedAt)
		stampCost(p, &ev)
		events = []model.UsageEvent{ev}
	}

	s.ObservedTime = observedAt
	n, err := st.ApplySnapshot(ctx, events, s, cp)
	if err != nil {
		return 0, false, fmt.Errorf("apply snapshot: %w", err)
	}
	advanced := len(events) == 0 || n > 0
	return n, advanced, nil
}

func snapshotUnchanged(last, cur model.AggregateSnapshot) bool {
	// Only fields persisted for this accumulator affect the baseline.
	last.Tool, last.Key, last.Provider, last.ObservedTime = cur.Tool, cur.Key, cur.Provider, cur.ObservedTime
	return last == cur
}

type delta struct{ input, output, cacheCreation, cacheRead, reasoning, total int64 }

func (d delta) hasPositive() bool {
	return d.input > 0 || d.output > 0 || d.cacheCreation > 0 ||
		d.cacheRead > 0 || d.reasoning > 0 || d.total > 0
}

func fieldDelta(last, cur int64) int64 {
	if cur >= last {
		return cur - last
	}
	return cur
}

func snapshotDelta(last *model.AggregateSnapshot, cur model.AggregateSnapshot) delta {
	if last == nil {
		return delta{max(0, cur.InputTokens), max(0, cur.OutputTokens), max(0, cur.CacheCreationTokens),
			max(0, cur.CacheReadTokens), max(0, cur.ReasoningTokens), max(0, cur.TotalTokens)}
	}
	return delta{fieldDelta(last.InputTokens, cur.InputTokens), fieldDelta(last.OutputTokens, cur.OutputTokens),
		fieldDelta(last.CacheCreationTokens, cur.CacheCreationTokens), fieldDelta(last.CacheReadTokens, cur.CacheReadTokens),
		fieldDelta(last.ReasoningTokens, cur.ReasoningTokens), fieldDelta(last.TotalTokens, cur.TotalTokens)}
}

func syntheticEvent(s model.AggregateSnapshot, d delta, observedAt time.Time) model.UsageEvent {
	eventTime := s.ObservedTime
	if eventTime.IsZero() {
		eventTime = observedAt
	}

	return model.UsageEvent{
		Tool: s.Tool, Model: s.Model, Provider: s.Provider, SessionID: s.SessionID, Project: s.Project,
		EventTime: eventTime, ObservedTime: observedAt, InputTokens: d.input, OutputTokens: d.output,
		CacheCreationTokens: d.cacheCreation, CacheReadTokens: d.cacheRead, ReasoningTokens: d.reasoning, TotalTokens: d.total,
		SourcePath: s.SourcePath, Kind: model.KindUsage, Raw: s.Raw,
		DedupKey: "agg|" + s.Tool + "|" + s.Key + "|" + strconv.FormatInt(observedAt.UnixNano(), 10),
	}
}
