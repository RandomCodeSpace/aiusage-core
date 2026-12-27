// Package pricing values token usage in integer micro-USD using an offline-first
// ladder of price tables: config overrides, runtime-cached LiteLLM and Models.dev
// feeds, and embedded offline snapshots.
package pricing

import (
	"math"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// SourceOverride is the price_source stamped when a config override prices an event.
const SourceOverride = "override"

const longContextStamp = "+long-context"

// Rates are per-token USD rates for one model. Zero means unpublished; Cost
// resolves unset cache/batch fields to their standard fallbacks.
type Rates struct {
	Free         bool
	Input        float64
	Output       float64
	CacheRead    float64
	CacheWrite5m float64
	CacheWrite1h float64
	InputBatch   float64
	OutputBatch  float64
	Long         LongContext
}

// LongContext is a model's whole-request above-threshold rate card.
type LongContext struct {
	Threshold    int64
	Input        float64
	Output       float64
	CacheRead    float64
	CacheWrite5m float64
	CacheWrite1h float64
}

// Priceable reports whether the rates carry a price or verified free status.
func (r Rates) Priceable() bool { return r.Free || r.Input > 0 || r.Output > 0 }

func (r Rates) fill(base Rates) Rates {
	// Inherit long-context card whole; clear rates explicitly overridden at base.
	inherit := r.Long.Threshold == 0
	to, from := r.cells(), base.cells()
	for i := range 7 {
		if *to[i] == 0 {
			*to[i] = *from[i]
		} else if inherit && i < 5 {
			*from[7+i] = 0
		}
	}
	if inherit {
		r.Long = base.Long
	}
	return r
}

// Charge is the token shape and billing attributes for one valuation.
type Charge struct {
	Model             string
	Provider          string
	ServiceTier       string
	Input             int64
	Output            int64
	Reasoning         int64
	CacheRead         int64
	CacheWrite5m      int64
	CacheWrite1h      int64
	AdditiveReasoning bool
	Aggregate         bool
}

// Tokens returns the total token count represented by this charge.
func (c Charge) Tokens() int64 {
	return c.Input + c.Output + c.CacheRead + c.CacheWrite5m + c.CacheWrite1h + c.Reasoning
}

// ContextTokens returns the prompt size checked against long-context thresholds.
func (c Charge) ContextTokens() int64 {
	return c.Input + c.CacheRead + c.CacheWrite5m + c.CacheWrite1h
}

// ChargeFor derives a Charge from a UsageEvent.
func ChargeFor(e model.UsageEvent) Charge {
	w5, w1 := e.CacheTTL.Ephemeral5m, e.CacheTTL.Ephemeral1h
	if w5 < 0 || w1 < 0 || w5+w1 != e.CacheCreationTokens {
		w5, w1 = e.CacheCreationTokens, 0
	}
	return Charge{
		Model:             e.Model,
		Provider:          e.Provider,
		ServiceTier:       e.ServiceTier,
		Input:             e.InputTokens,
		Output:            e.OutputTokens,
		Reasoning:         e.ReasoningTokens,
		CacheRead:         e.CacheReadTokens,
		CacheWrite5m:      w5,
		CacheWrite1h:      w1,
		AdditiveReasoning: model.ReasoningModeFor(e.Tool) == model.ReasoningAdditive,
		Aggregate:         isAggregate(e.DedupKey, e.Tool),
	}
}

func isAggregate(key, tool string) bool {
	rest, ok := strings.CutPrefix(key, "agg|")
	rest, named := strings.CutPrefix(rest, tool)
	return ok && named && strings.HasPrefix(rest, "|")
}

func (r Rates) longApplies(c Charge) bool {
	return r.Long.Threshold > 0 && !c.Aggregate && c.ContextTokens() > r.Long.Threshold
}

// Cost values a charge in integer micro-USD, rounding half up and saturating at MaxInt64.
func (r Rates) Cost(c Charge) int64 { return r.cost(&c) }

func (r *Rates) cost(c *Charge) int64 {
	if r.Free {
		return 0
	}
	in, out := r.Input, r.Output
	cacheRead, write5m, write1h := r.CacheRead, r.CacheWrite5m, r.CacheWrite1h
	if r.longApplies(*c) {
		in, out = above(r.Long.Input, in), above(r.Long.Output, out)
		cacheRead, write5m, write1h = above(r.Long.CacheRead, cacheRead), above(r.Long.CacheWrite5m, write5m), r.Long.CacheWrite1h
	}
	if isBatchTier(c.ServiceTier) {
		in, out = above(r.InputBatch, in), above(r.OutputBatch, out)
	}
	if cacheRead == 0 {
		cacheRead = in
	}
	if write5m == 0 {
		write5m = in
	}
	if write1h == 0 {
		write1h = write5m
	}
	usd := float64(c.Input)*in +
		float64(c.Output)*out +
		float64(c.CacheRead)*cacheRead +
		float64(c.CacheWrite5m)*write5m +
		float64(c.CacheWrite1h)*write1h
	if c.AdditiveReasoning {
		usd += float64(c.Reasoning) * out
	}
	return microUSD(usd)
}

func above(rate, fallback float64) float64 {
	if rate > 0 {
		return rate
	}
	return fallback
}

func isBatchTier(tier string) bool {
	for i := 0; i+5 <= len(tier); i++ {
		if strings.EqualFold(tier[i:i+5], "batch") {
			return true
		}
	}
	return false
}

func microUSD(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	micro := math.Floor(usd*1e6 + 0.5)
	if micro >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(micro)
}

// Table is one rung of the price ladder.
type Table struct {
	Source         string
	Models         map[string]Rates
	ProviderScoped bool
	rows           rows
}

func (t *Table) get(key string) (Rates, bool) {
	r, ok := t.Models[key]
	if !ok {
		r, ok = t.rows.find(key)
	}
	if !ok || !r.Priceable() {
		return Rates{}, false
	}
	return r, true
}

// Lookup resolves rates for a (provider, model) pair, most specific key first.
func (t *Table) Lookup(provider, name string) (Rates, bool) {
	name = strings.TrimSpace(name)
	if t == nil || name == "" || t.ProviderScoped && provider == "" {
		return Rates{}, false
	}
	namespaces := []string{provider + "/"}
	switch {
	case t.ProviderScoped:
		if provider == model.ProviderGitHub {
			provider = "github-copilot"
		}
		return t.get(provider + "/" + strings.TrimPrefix(name, provider+"/"))
	case provider == model.ProviderGoogle:
		namespaces = []string{"gemini/", "vertex_ai/"}
	case provider == model.ProviderGitHub:
		namespaces[0] = "github_copilot/"
	case provider == "":
		namespaces = nil
	}
	for _, ns := range namespaces {
		if r, ok := t.get(ns + name); ok {
			return r, true
		}
	}
	for _, key := range []string{name, strings.ToLower(name), name[strings.IndexByte(name, '/')+1:]} {
		if r, ok := t.get(key); ok {
			return r, true
		}
	}
	return Rates{}, false
}
