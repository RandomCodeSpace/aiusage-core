package model

import (
	"slices"
	"time"
)

// ActivityKind classifies an agent activity event.
type ActivityKind string

const (
	ActivityTool  ActivityKind = "tool"
	ActivitySkill ActivityKind = "skill"
	ActivityHook  ActivityKind = "hook"
)

// ActivityEvent records one tool call, skill invocation, or hook firing (names and counts only).
type ActivityEvent struct {
	ID            int64 `json:"-"`
	Tool          string
	Kind          ActivityKind
	Name          string
	SessionID     string
	Project       string
	Model         string
	EventTime     time.Time
	ObservedTime  time.Time
	UsageDedupKey string
	MessageID     string
	RequestID     string
	TurnSeq       int
	CallsInTurn   int
	SourcePath    string
	DedupKey      string
}

// TurnDimension names one orthogonal axis of turn attribution.
type TurnDimension string

const (
	DimensionAgent     TurnDimension = "agent"
	DimensionSkill     TurnDimension = "skill"
	DimensionMCPTool   TurnDimension = "mcp_tool"
	DimensionMCPServer TurnDimension = "mcp_server"
	DimensionPlugin    TurnDimension = "plugin"
)

var turnDimensions = []TurnDimension{
	DimensionAgent, DimensionSkill, DimensionMCPTool, DimensionMCPServer, DimensionPlugin,
}

// TurnDimensions returns a copy of the closed dimension vocabulary.
func TurnDimensions() []TurnDimension { return slices.Clone(turnDimensions) }

// Valid reports whether d is a known turn dimension.
func (d TurnDimension) Valid() bool { return slices.Contains(turnDimensions, d) }

// TurnContext attributes one usage event to one named context along one dimension.
type TurnContext struct {
	UsageDedupKey string
	Tool          string
	Dimension     TurnDimension
	Value         string
	SessionID     string
	Project       string
	Model         string
	EventTime     time.Time
	ObservedTime  time.Time
	SourcePath    string
}
