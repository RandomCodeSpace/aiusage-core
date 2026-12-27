package model

import "slices"

// ActivityCapture describes how an adapter captures and attributes tool calls.
type ActivityCapture string

const (
	ActivityExact        ActivityCapture = "exact join"
	ActivityUnattributed ActivityCapture = "recorded, unattributed"
	ActivityNone         ActivityCapture = "none"
)

// ReasoningReport describes how a tool reports reasoning tokens.
type ReasoningReport string

const (
	ReasoningReportSubset   ReasoningReport = "subset"
	ReasoningReportAdditive ReasoningReport = "additive"
	ReasoningReportNone     ReasoningReport = "not reported"
)

// VerificationTier describes how an adapter is verified.
type VerificationTier string

const (
	TierLive    VerificationTier = "live"
	TierFixture VerificationTier = "fixture"
)

// ToolCapability declares a tool adapter's accounting capabilities.
type ToolCapability struct {
	Tool      string
	Cost      CostProvenance
	Activity  ActivityCapture
	Reasoning ReasoningReport
	Tier      VerificationTier
}

var retiredCapabilities = []ToolCapability{
	{Tool: ToolGemini, Cost: CostComputed, Activity: ActivityNone, Tier: TierLive},
}

// ReasoningReportFor reports how tool exposes reasoning tokens.
func ReasoningReportFor(tool string) ReasoningReport {
	if m, ok := reasoningModeKnown(tool); ok {
		return ReasoningReport(m)
	}
	return ReasoningReportNone
}

// RetiredCapabilities returns declarations for tools no longer collected.
func RetiredCapabilities() []ToolCapability {
	out := slices.Clone(retiredCapabilities)
	for i := range out {
		out[i].Reasoning = ReasoningReportFor(out[i].Tool)
	}
	return out
}
