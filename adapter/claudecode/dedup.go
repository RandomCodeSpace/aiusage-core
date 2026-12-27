package claudecode

import (
	"slices"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// deduper joins the records of one root into turns.
//
// Claude Code writes one API response as several records. They repeat its usage,
// but each has only a part of its tool calls. So one record gives the usage row
// and all records give the calls and the attribution.
//
// Records are one turn when message id and request id agree. A sidechain replay
// has its own request id, so with a sidechain record the message id is enough.
type deduper struct {
	turns []*candidate // in first-seen order
	loose []*candidate // without a message id: each is its own turn
	byKey map[[2]string]*candidate
	byID  map[string]*candidate
	hooks []model.ActivityEvent
}

// add takes ownership of c.
func (d *deduper) add(c *candidate) {
	if c.messageID == "" {
		d.loose = append(d.loose, c)
		return
	}
	if d.byKey == nil {
		d.byKey, d.byID = map[[2]string]*candidate{}, map[string]*candidate{}
	}
	key := [2]string{c.messageID, c.requestID}
	t := d.byKey[key]
	if other := d.byID[c.messageID]; t == nil && other != nil && (other.isSidechain || c.isSidechain) {
		t = other
	}
	if t == nil {
		c.calls = union(c.calls[:0], c.calls, toolCall.same)
		d.byKey[key], d.byID[c.messageID] = c, c
		d.turns = append(d.turns, c)
		return
	}
	calls := union(t.calls, c.calls, toolCall.same)
	// The first value of a dimension wins.
	contexts := union(t.contexts, c.contexts, func(a, b turnContext) bool { return a.dim == b.dim })
	if c.better(t) {
		*t = *c
	}
	t.calls, t.contexts = calls, contexts
}

func union[T any](have, more []T, same func(a, b T) bool) []T {
	for _, m := range more {
		if !slices.ContainsFunc(have, func(h T) bool { return same(h, m) }) {
			have = append(have, m)
		}
	}
	return have
}

// better orders the records of a turn: not a sidechain, then more tokens, then
// a higher cost, then a speed field.
func (c *candidate) better(than *candidate) bool {
	switch {
	case c.isSidechain != than.isSidechain:
		return than.isSidechain
	case c.total != than.total:
		return c.total > than.total
	case c.cost != than.cost:
		return c.cost > than.cost
	}
	return c.hasSpeed && !than.hasSpeed
}

// observation returns the rows of every turn. A call and an attribution name the
// usage row of their turn, so that the ledger can join them.
func (d *deduper) observation() (obs adapter.Observation) {
	turns := append(d.turns, d.loose...)
	calls := len(d.hooks)
	for _, t := range turns {
		calls += len(t.calls)
	}
	obs.Events = make([]model.UsageEvent, 0, len(turns))
	obs.Activity = make([]model.ActivityEvent, 0, calls)
	for _, t := range turns {
		ev := &t.event
		obs.Events = append(obs.Events, *ev)
		for i, c := range t.calls {
			obs.Activity = append(obs.Activity, model.ActivityEvent{
				Tool: model.ToolClaudeCode, Kind: c.kind, Name: c.name, SessionID: ev.SessionID, Project: ev.Project,
				Model: ev.Model, EventTime: ev.EventTime, UsageDedupKey: ev.DedupKey, MessageID: ev.MessageID,
				RequestID: t.requestID, TurnSeq: i, CallsInTurn: len(t.calls), SourcePath: ev.SourcePath, DedupKey: c.dedupKey(),
			})
		}
		for _, c := range t.contexts {
			obs.TurnContexts = append(obs.TurnContexts, model.TurnContext{
				UsageDedupKey: ev.DedupKey, Tool: model.ToolClaudeCode, Dimension: c.dim, Value: c.value,
				SessionID: ev.SessionID, Project: ev.Project, Model: ev.Model, EventTime: ev.EventTime, SourcePath: ev.SourcePath,
			})
		}
	}
	obs.Activity = append(obs.Activity, d.hooks...)
	return obs
}
