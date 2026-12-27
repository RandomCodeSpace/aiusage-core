// Package adapter defines the read-only interface every agent-CLI integration
// implements, plus the registry and shared helpers that wire them together.
//
// It imports no concrete adapter. Shared implementation helpers live under
// adapter/internal so they never leak into the public API.
//
// # Strictly observational
//
// An adapter only reads files and databases the harness has already written: no
// writes, no modification, no write locks, no rotation, no compaction, and no
// deletion. Every SQLite source must open with mode=ro, query_only(1), and a
// busy timeout; never use immutable=1, which can miss live WAL rows.
//
// # Observation shape, privacy, and checkpoints
//
// An Observation carries independent streams (usage events, activity, turn
// contexts, code changes) plus an optional checkpoint. Advance a checkpoint
// only after a complete read so a partial failure never skips unread data.
//
// Never store prompts, commands, tool arguments, or file contents in any
// Observation field or raw audit payload. Build Raw payloads strictly from an
// allow-list of usage, model, and identity fields. Return partial results plus
// a non-fatal error for damaged inputs rather than aborting other adapters.
//
// # Capabilities and frozen interface
//
// Capabilities is a required method: Tool must equal ID(), every field must be
// set, and Reasoning must come from model.ReasoningReportFor so declarations
// agree with pricing.
//
// The Adapter interface is frozen. New adapter capabilities must be added as
// optional interfaces discovered by type assertion (such as Incremental), never
// as new required methods on Adapter.
package adapter

import (
	"context"
	"errors"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// ErrSourceFormat marks a source whose required writer/schema anchors no longer match.
var ErrSourceFormat = errors.New("adapter source format incompatible")

// Source is a concrete usage source discovered by an adapter.
type Source struct {
	Tool  string
	Class model.SourceClass
	Path  string
	Label string
	Meta  map[string]string
}

// MetaNoUsage marks a discovered source carrying activity or turn context without token usage.
const MetaNoUsage = "no_usage"

// CarriesUsage reports whether this source can produce usage events.
func (s Source) CarriesUsage() bool {
	if s.Meta == nil {
		return true
	}
	_, marked := s.Meta[MetaNoUsage]
	return !marked
}

// CountUsageSources returns how many sources can produce usage events.
func CountUsageSources(srcs []Source) int {
	n := 0
	for _, s := range srcs {
		if s.CarriesUsage() {
			n++
		}
	}
	return n
}

// Observation is the result of reading a Source once.
type Observation struct {
	Events       []model.UsageEvent
	Snapshots    []model.AggregateSnapshot
	Activity     []model.ActivityEvent
	TurnContexts []model.TurnContext
	Checkpoint   *model.SourceCheckpoint
	CodeChanges  []model.CodeChange
}

// DiscoverConfig carries discovery roots and per-tool path overrides.
type DiscoverConfig struct {
	Home      string
	Overrides map[string]string
}

// Root returns the discovery root for a tool.
func (c DiscoverConfig) Root(tool, def string) string {
	if v := c.Overrides[tool]; v != "" {
		return v
	}
	if def != "" {
		return def
	}
	return c.Home
}

// Adapter reads one agent CLI's local usage data read-only.
type Adapter interface {
	ID() string
	DisplayName() string
	Discover(ctx context.Context, cfg DiscoverConfig) ([]Source, error)
	Collect(ctx context.Context, src Source) (Observation, error)
	Capabilities() model.ToolCapability
}

// Incremental is an optional Adapter capability for checkpoint-gated collection.
type Incremental interface {
	CollectIncremental(ctx context.Context, src Source, cp *model.SourceCheckpoint) (Observation, error)
}

// Registry holds the registered adapters.
type Registry struct{ adapters []Adapter }

// NewRegistry builds a registry from the given adapters.
func NewRegistry(as ...Adapter) *Registry { return &Registry{adapters: as} }

// All returns every registered adapter.
func (r *Registry) All() []Adapter { return r.adapters }

// Capabilities returns every registered adapter's declaration keyed by ID.
func (r *Registry) Capabilities() map[string]model.ToolCapability {
	out := make(map[string]model.ToolCapability, len(r.adapters))
	for _, a := range r.adapters {
		out[a.ID()] = a.Capabilities()
	}
	return out
}

// Get returns the adapter for id, if registered.
func (r *Registry) Get(id string) (Adapter, bool) {
	for _, a := range r.adapters {
		if a.ID() == id {
			return a, true
		}
	}
	return nil, false
}
