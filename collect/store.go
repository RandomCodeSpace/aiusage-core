package collect

import (
	"context"

	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// Store commits observations, baselines and checkpoints for a collection pass.
type Store interface {
	EnsureRollup(ctx context.Context) (bool, error)
	Checkpoint(ctx context.Context, tool, sourcePath string) (*model.SourceCheckpoint, error)
	ApplyBatch(ctx context.Context, b store.ObservationBatch) (store.Applied, error)
	ApplyEvents(ctx context.Context, events []model.UsageEvent, cp *model.SourceCheckpoint) (int, error)
	LastState(ctx context.Context, tool, key string) (*model.AggregateSnapshot, error)
	ApplySnapshot(ctx context.Context, events []model.UsageEvent, state model.AggregateSnapshot, cp *model.SourceCheckpoint) (int, error)
}

var _ Store = (*store.Ledger)(nil)
