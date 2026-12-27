package collect

import (
	"context"
	"fmt"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

const (
	groupMaxSources = 256
	groupMaxRows    = 8192
)

type batchStore interface {
	ApplyBatches(context.Context, []store.ObservationBatch) ([]store.BatchResult, error)
}

type groupSource struct {
	tool, path string
	failed     bool
}

type batchGroup struct {
	store   batchStore
	sources []groupSource
	batches []store.ObservationBatch
	rows    int
}

func (g *batchGroup) holds(src adapter.Source) bool {
	for _, b := range g.batches {
		if cp := b.Checkpoint; cp != nil && cp.Tool == src.Tool && cp.SourcePath == src.Path {
			return true
		}
	}
	return false
}

func (g *batchGroup) add(ctx context.Context, stats *CycleStats, source groupSource, b store.ObservationBatch) {
	if emptyBatch(b) {
		if source.failed {
			stats.SourcesFailed++
		}
		return
	}
	g.sources = append(g.sources, source)
	g.batches = append(g.batches, b)
	g.rows += len(b.Events) + len(b.Activity) + len(b.TurnContexts) + len(b.CodeChanges)
	if len(g.batches) >= groupMaxSources || g.rows >= groupMaxRows {
		g.flush(ctx, stats)
	}
}

func (g *batchGroup) flush(ctx context.Context, stats *CycleStats) {
	if len(g.batches) == 0 {
		return
	}
	// Cancellation stops new reads. Commit sources already read in full.
	results, err := g.store.ApplyBatches(context.WithoutCancel(ctx), g.batches)
	for i, src := range g.sources {
		r := store.BatchResult{Err: err}
		if err == nil {
			r = results[i]
		}
		if !stats.record(src, g.batches[i], r) && (src.failed || r.Err != nil) {
			stats.SourcesFailed++
		}
	}
	clear(g.sources)
	clear(g.batches)
	g.sources, g.batches, g.rows = g.sources[:0], g.batches[:0], 0
}

func (s *CycleStats) record(src groupSource, b store.ObservationBatch, r store.BatchResult) bool {
	s.EventsSeen += len(b.Events)
	s.ActivitySeen += len(b.Activity)
	s.TurnContextsSeen += len(b.TurnContexts)
	s.EventsInserted += r.Applied.Events
	s.ActivityInserted += r.Applied.Activity
	s.TurnContextsInserted += r.Applied.TurnContexts
	s.CodeChangesUpdated += r.Applied.CodeChanges
	if r.Err != nil {
		s.Errors = append(s.Errors, fmt.Sprintf("insert events %s %s: %v", src.tool, src.path, r.Err))
	}
	return r.Applied.Events > 0 || r.Applied.Activity > 0 || r.Applied.CodeChanges > 0 ||
		(r.Err == nil && len(b.Events)+len(b.Activity)+len(b.CodeChanges) > 0)
}
