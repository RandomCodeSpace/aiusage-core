// Package model holds the core domain types shared by adapters, storage,
// collection, and pricing.
package model

import "time"

// SourceClass distinguishes how a source exposes usage data.
type SourceClass string

const (
	EventLevel SourceClass = "event"
	Aggregate  SourceClass = "aggregate"
)

// Tool identifiers for agent CLIs. ToolGemini is retained for append-only history.
const (
	ToolClaudeCode = "claude-code"
	ToolCodex      = "codex"
	ToolCopilot    = "copilot"
	ToolOpenCode   = "opencode"
	ToolHermes     = "hermes"
	ToolGemini     = "gemini"
	ToolAgy        = "agy"
	ToolPi         = "pi"
	ToolOpenClaw   = "openclaw"
	ToolCrush      = "crush"
	ToolKimiCode   = "kimi-code"
	ToolReasonix   = "reasonix"
	ToolDSH        = "dsh"
	ToolQwenCode   = "qwen-code"
	ToolGoose      = "goose"
	ToolCline      = "cline"
)

// Billing provider identities. Empty means unknown.
const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"
	ProviderGoogle    = "google"
	ProviderGitHub    = "github"
)

// ReasoningMode describes how reported reasoning tokens relate to output tokens.
type ReasoningMode string

const (
	ReasoningSubset   ReasoningMode = "subset"
	ReasoningAdditive ReasoningMode = "additive"
)

var reasoningModes = map[string]ReasoningMode{
	ToolClaudeCode: ReasoningSubset, ToolCodex: ReasoningSubset, ToolOpenCode: ReasoningAdditive,
	ToolGemini: ReasoningAdditive, ToolAgy: ReasoningSubset, ToolHermes: ReasoningSubset,
	ToolCopilot: ReasoningSubset, ToolPi: ReasoningSubset, ToolOpenClaw: ReasoningSubset,
	ToolReasonix: ReasoningSubset, ToolDSH: ReasoningSubset, ToolQwenCode: ReasoningSubset,
}

func reasoningModeKnown(tool string) (ReasoningMode, bool) {
	switch tool {
	case ToolOpenCode, ToolGemini:
		return ReasoningAdditive, true
	case ToolClaudeCode, ToolCodex, ToolAgy, ToolHermes, ToolCopilot,
		ToolPi, ToolOpenClaw, ToolReasonix, ToolDSH, ToolQwenCode:
		return ReasoningSubset, true
	default:
		return ReasoningSubset, false
	}
}

// ReasoningModeFor returns the reasoning billing mode for a tool id, defaulting to ReasoningSubset.
func ReasoningModeFor(tool string) ReasoningMode {
	m, _ := reasoningModeKnown(tool)
	return m
}

// CacheWriteTTL splits cache-creation writes by requested entry lifetime.
type CacheWriteTTL struct {
	Ephemeral5m int64
	Ephemeral1h int64
}

// EventKind marks a normal usage record vs an appended correction.
type EventKind string

const (
	KindUsage      EventKind = "usage"
	KindAdjustment EventKind = "adjustment"
)

// UsageEvent is one immutable observed usage record, deduplicated on DedupKey.
type UsageEvent struct {
	ID                  int64 `json:"-"`
	Tool                string
	Model               string
	Provider            string
	ServiceTier         string
	SessionID           string
	Project             string
	EventTime           time.Time
	ObservedTime        time.Time
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	ReasoningTokens     int64
	TotalTokens         int64
	CacheTTL            CacheWriteTTL `json:"-"`
	CostMicroUSD        *int64
	PriceSource         string
	RequestID           string
	MessageID           string
	SourcePath          string
	DedupKey            string
	Kind                EventKind
	Raw                 string `json:"-"`
}

// ComputedTotal sums input, output, cache creation, and cache read tokens.
func (e UsageEvent) ComputedTotal() int64 {
	return e.InputTokens + e.OutputTokens + e.CacheCreationTokens + e.CacheReadTokens
}

// Cost returns the stamped cost in micro-USD and whether one is present.
func (e UsageEvent) Cost() (int64, bool) {
	if e.CostMicroUSD == nil {
		return 0, false
	}
	return *e.CostMicroUSD, true
}

// SetCost stamps a priced cost and its price source.
func (e *UsageEvent) SetCost(microUSD int64, source string) {
	c := microUSD
	e.CostMicroUSD = &c
	e.PriceSource = source
}

// AggregateSnapshot holds cumulative counters for a growing accumulator cell.
type AggregateSnapshot struct {
	Tool                string
	Key                 string
	Model               string
	Provider            string
	SessionID           string
	Project             string
	ObservedTime        time.Time
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	ReasoningTokens     int64
	TotalTokens         int64
	SourcePath          string
	Raw                 string
}

// SourceCheckpoint holds mutable per-source incremental collection state.
type SourceCheckpoint struct {
	Tool       string
	SourcePath string
	Size       int64
	MTimeNS    int64
	Offset     int64
	Watermark  int64
	State      string
}
