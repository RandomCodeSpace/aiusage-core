package collect

import (
	"context"
	"fmt"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// Limits of one group. They bound the memory that waits for a commit and the
// work that a crash makes the next pass repeat.
const (
	groupMaxSources = 256
	groupMaxRows    = 8192
)

// batchStore is the optional store method that commits many sources at once.
type batchStore interface {
	ApplyBatches(context.Context, []store.ObservationBatch) ([]store.BatchResult, error)
}

// groupSource keeps what the statistics need about one waiting source.
type groupSource struct {
	tool, path                          string
	failed                              bool // the read reported an error
	events, activity, contexts, changes int
}

// batchGroup collects the observations of several sources for one commit.
type batchGroup struct {
	store   batchStore
	sources []groupSource
	batches []store.ObservationBatch
	rows    int
}

// holds reports whether an observation of src waits for the commit.
func (g *batchGroup) holds(src adapter.Source) bool {
	for _, b := range g.batches {
		if cp := b.Checkpoint; cp != nil && cp.Tool == src.Tool && cp.SourcePath == src.Path {
			return true
		}
	}
	return false
}

// add queues one source and commits the group when it is full. A single large
// source can exceed the row limit, because a source is never divided.
func (g *batchGroup) add(ctx context.Context, stats *CycleStats, tool, path string, obs adapter.Observation, b store.ObservationBatch, failed bool) {
	if emptyBatch(b) {
		if failed {
			stats.SourcesFailed++
		}
		return
	}
	g.sources = append(g.sources, groupSource{tool: tool, path: path, failed: failed,
		events: len(obs.Events), activity: len(obs.Activity), contexts: len(obs.TurnContexts), changes: len(obs.CodeChanges)})
	g.batches = append(g.batches, b)
	g.rows += len(b.Events) + len(b.Activity) + len(b.TurnContexts) + len(b.CodeChanges)
	if len(g.batches) >= groupMaxSources || g.rows >= groupMaxRows {
		g.flush(ctx, stats)
	}
}

// flush commits the group and records the result of each source. Cancellation
// does not stop it: the sources are read, and the commit is bounded.
func (g *batchGroup) flush(ctx context.Context, stats *CycleStats) {
	if len(g.batches) == 0 {
		return
	}
	results, err := g.store.ApplyBatches(context.WithoutCancel(ctx), g.batches)
	for i, src := range g.sources {
		var r store.BatchResult
		if err != nil {
			r.Err = err
		} else {
			r = results[i]
		}
		stats.EventsSeen += src.events
		stats.EventsInserted += r.Applied.Events
		stats.ActivitySeen += src.activity
		stats.ActivityInserted += r.Applied.Activity
		stats.TurnContextsSeen += src.contexts
		stats.TurnContextsInserted += r.Applied.TurnContexts
		stats.CodeChangesUpdated += r.Applied.CodeChanges
		if r.Err != nil {
			stats.Errors = append(stats.Errors, fmt.Sprintf("insert events %s %s: %v", src.tool, src.path, r.Err))
		}
		progressed := r.Applied.Events > 0 || r.Applied.Activity > 0 || r.Applied.CodeChanges > 0 ||
			(r.Err == nil && src.events+src.activity+src.changes > 0)
		if (src.failed || r.Err != nil) && !progressed {
			stats.SourcesFailed++
		}
	}
	g.sources, g.batches, g.rows = nil, nil, 0
}
