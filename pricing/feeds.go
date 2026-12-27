package pricing

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// litellmEntry mirrors the price fields of LiteLLM's
// model_prices_and_context_window.json under upstream's own names.
type litellmEntry struct {
	Input        float64 `json:"input_cost_per_token"`
	Output       float64 `json:"output_cost_per_token"`
	CacheRead    float64 `json:"cache_read_input_token_cost"`
	CacheWrite   float64 `json:"cache_creation_input_token_cost"`
	CacheWrite1h float64 `json:"cache_creation_input_token_cost_above_1hr"`
	InputBatch   float64 `json:"input_cost_per_token_batches"`
	OutputBatch  float64 `json:"output_cost_per_token_batches"`
	// Long is the above-threshold card. LiteLLM puts the threshold in the field
	// NAME, so it cannot be a tag; longContextCard fills it.
	Long LongContext `json:"-"`
}

// litellmFixedFields are the price keys litellmEntry names as tags.
var litellmFixedFields = map[string]bool{
	"input_cost_per_token":                      true,
	"output_cost_per_token":                     true,
	"cache_read_input_token_cost":               true,
	"cache_creation_input_token_cost":           true,
	"cache_creation_input_token_cost_above_1hr": true,
	"input_cost_per_token_batches":              true,
	"output_cost_per_token_batches":             true,
}

// longContextRateField matches the keys that publish an above-threshold rate
// for a bucket this package bills. Both anchors matter: "_priority" and "_flex"
// are service tiers this package does not model, and per-character, per-image
// and per-second units are not token rates.
var longContextRateField = regexp.MustCompile(
	`^(input_cost_per_token|output_cost_per_token|cache_read_input_token_cost|cache_creation_input_token_cost|cache_creation_input_token_cost_above_1hr)_above_([0-9]+)k_tokens$`)

// SnapshotField reports whether the decoder reads a LiteLLM price key, i.e.
// whether the snapshot generator must keep it.
func SnapshotField(key string) bool {
	return litellmFixedFields[key] || longContextRateField.MatchString(key)
}

// longContextCard assembles the above-threshold card. The LOWEST boundary wins
// and only its own rates count: a card blended from two boundaries would price
// both of them wrong.
func longContextCard(fields map[string]json.RawMessage) (card LongContext) {
	for key, raw := range fields {
		m := longContextRateField.FindStringSubmatch(key)
		if m == nil {
			continue
		}
		k, err := strconv.ParseInt(m[2], 10, 64)
		var rate float64
		if err != nil || k <= 0 || json.Unmarshal(raw, &rate) != nil || rate <= 0 || card.Threshold != 0 && k*1000 > card.Threshold {
			continue
		}
		if k*1000 != card.Threshold {
			card = LongContext{Threshold: k * 1000}
		}
		switch m[1] {
		case "input_cost_per_token":
			card.Input = rate
		case "output_cost_per_token":
			card.Output = rate
		case "cache_read_input_token_cost":
			card.CacheRead = rate
		case "cache_creation_input_token_cost":
			card.CacheWrite5m = rate
		default:
			card.CacheWrite1h = rate
		}
	}
	return card
}

// decodeModels turns a raw model map into rates. An entry that does not decode
// or has no usable price is skipped: one odd record must not cost every price.
func decodeModels(raw map[string]json.RawMessage) map[string]Rates {
	out := make(map[string]Rates, len(raw))
	for name, msg := range raw {
		var e litellmEntry
		var fields map[string]json.RawMessage
		if json.Unmarshal(msg, &e) != nil || json.Unmarshal(msg, &fields) != nil {
			continue
		}
		r := Rates{Input: e.Input, Output: e.Output, CacheRead: e.CacheRead, CacheWrite5m: e.CacheWrite,
			CacheWrite1h: e.CacheWrite1h, InputBatch: e.InputBatch, OutputBatch: e.OutputBatch, Long: longContextCard(fields)}
		if r.Priceable() {
			out[name] = r
		}
	}
	return out
}

// decodeUpstream parses LiteLLM's own bare model map.
func decodeUpstream(data []byte) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("pricing: parse upstream price table: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("pricing: upstream price table is empty")
	}
	return raw, nil
}

func litellmRates(data []byte) (map[string]Rates, error) {
	raw, err := decodeUpstream(data)
	if err != nil {
		return nil, err
	}
	models := decodeModels(raw)
	if len(models) == 0 {
		return nil, errors.New("pricing: price snapshot has no priceable models")
	}
	return models, nil
}

//go:embed data/modelsdev_LICENSE
var modelsDevLicense string

type modelsDevDoc struct {
	Meta struct {
		Source  string `json:"source"`
		Fetched string `json:"fetched"`
		License string `json:"license"`
	} `json:"_meta"`
	Providers map[string]modelsDevProvider `json:"providers"`
}

type modelsDevProvider struct {
	ID     string                     `json:"id,omitempty"`
	Models map[string]json.RawMessage `json:"models"`
}

// devPrice is one published price in USD per million tokens. set tells an
// explicit zero from an absent price; null, negative and non-numeric values
// are errors, so they reject the model.
type devPrice struct {
	usd float64
	set bool
}

func (p *devPrice) UnmarshalJSON(b []byte) error {
	p.set = true
	if err := json.Unmarshal(b, &p.usd); err != nil {
		return err
	}
	if p.usd < 0 || string(b) == "null" {
		return errors.New("pricing: unusable price")
	}
	return nil
}
func (p devPrice) MarshalJSON() ([]byte, error) { return json.Marshal(p.usd) }
func (p devPrice) IsZero() bool                 { return p.usd == 0 }

type devCard struct {
	Input       devPrice `json:"input"`
	Output      devPrice `json:"output"`
	CacheRead   devPrice `json:"cache_read,omitzero"`
	CacheWrite  devPrice `json:"cache_write,omitzero"`
	Reasoning   devPrice `json:"reasoning,omitzero"`
	InputAudio  devPrice `json:"input_audio,omitzero"`
	OutputAudio devPrice `json:"output_audio,omitzero"`
}

type devTier struct {
	devCard
	Tier struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	} `json:"tier"`
}

type devCost struct {
	devCard
	Tiers json.RawMessage `json:"tiers,omitempty"`
	Over  json.RawMessage `json:"context_over_200k,omitempty"`
}

// usable rejects a card that Rates cannot express: a separate reasoning price,
// an explicitly free cache beside paid input (zero means "use the input rate"),
// and a zero-priced model that charges for something else. It then drops the
// prices this package does not bill.
func (c *devCard) usable() bool {
	in, out := c.Input.usd, c.Output.usd
	hidden := c.CacheRead.usd + c.CacheWrite.usd + c.Reasoning.usd + c.InputAudio.usd + c.OutputAudio.usd
	ok := c.Input.set && c.Output.set && !(c.Reasoning.set && c.Reasoning.usd != out) &&
		!(in > 0 && (c.CacheRead.free() || c.CacheWrite.free())) && !(in == 0 && out == 0 && hidden > 0)
	c.Reasoning, c.InputAudio, c.OutputAudio = devPrice{}, devPrice{}, devPrice{}
	return ok
}
func (p devPrice) free() bool { return p.set && p.usd == 0 }

func strict(raw []byte, v any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil
}

// modelsDevCost decodes one cost object and normalizes its long-context card.
// Upstream emits context_over_200k even for larger thresholds, so an explicit
// tier is authoritative. A tier that lowers a paid rate to free cannot be
// represented: LongContext uses zero to inherit the base rate.
func modelsDevCost(raw []byte) (c devCost, r Rates, ok bool) {
	if !strict(raw, &c) || !c.usable() {
		return c, r, false
	}
	r = Rates{Input: c.Input.usd / 1e6, Output: c.Output.usd / 1e6, CacheRead: c.CacheRead.usd / 1e6, CacheWrite5m: c.CacheWrite.usd / 1e6}
	var tiers []devTier
	switch {
	case c.Tiers != nil:
		if !strict(c.Tiers, &tiers) || tiers == nil || len(tiers) > 1 || len(tiers) == 0 && c.Over != nil {
			return c, r, false
		}
	case c.Over != nil:
		tiers = make([]devTier, 1)
		tiers[0].Tier.Type, tiers[0].Tier.Size = "context", 200_000
		if !strict(c.Over, &tiers[0].devCard) {
			return c, r, false
		}
	}
	c.Tiers, c.Over = nil, nil
	if len(tiers) == 0 {
		return c, r, true
	}
	t := &tiers[0]
	in, out := c.Input.usd, c.Output.usd
	if !t.usable() || t.Tier.Type != "context" || t.Tier.Size <= 0 || t.Input.usd == 0 && in > 0 || t.Output.usd == 0 && out > 0 ||
		t.CacheRead.free() && c.CacheRead.usd+in > 0 || t.CacheWrite.free() && c.CacheWrite.usd+in > 0 {
		return c, r, false
	}
	r.Long = LongContext{Threshold: t.Tier.Size, Input: t.Input.usd / 1e6, Output: t.Output.usd / 1e6,
		CacheRead: t.CacheRead.usd / 1e6, CacheWrite5m: t.CacheWrite.usd / 1e6}
	c.Tiers, _ = json.Marshal(tiers)
	return c, r, true
}

// filterModelsDev keeps the models this package can price. A bad model must not
// discard its neighbors; a feed with none left is an error, so that a failed
// refresh cannot replace a working table with an empty one.
func filterModelsDev(providers map[string]modelsDevProvider) (map[string]modelsDevProvider, map[string]Rates, error) {
	kept, models := make(map[string]modelsDevProvider), make(map[string]Rates)
	for provider, data := range providers {
		if provider == "" || provider != strings.TrimSpace(provider) || strings.Contains(provider, "/") || (data.ID != "" && data.ID != provider) {
			continue
		}
		entries := make(map[string]json.RawMessage)
		for name, raw := range data.Models {
			var m struct {
				ID   string          `json:"id"`
				Cost json.RawMessage `json:"cost"`
			}
			if name == "" || name != strings.TrimSpace(name) || json.Unmarshal(raw, &m) != nil || (m.ID != "" && m.ID != name) {
				continue
			}
			cost, rates, ok := modelsDevCost(m.Cost)
			// Zero is frequently a placeholder in this feed. These exact
			// OpenCode offers are the only confirmed free exceptions.
			rates.Free = provider == "opencode" && (name == "hy3-free" || name == "big-pickle") && rates == (Rates{})
			if !ok || !rates.Priceable() {
				continue
			}
			encoded, err := json.Marshal(map[string]devCost{"cost": cost})
			if err != nil {
				return nil, nil, fmt.Errorf("pricing: encode Models.dev model: %w", err)
			}
			entries[name], models[provider+"/"+name] = encoded, rates
		}
		if len(entries) > 0 {
			kept[provider] = modelsDevProvider{Models: entries}
		}
	}
	if len(models) == 0 {
		return nil, nil, errors.New("pricing: Models.dev table has no priceable models")
	}
	return kept, models, nil
}

func parseModelsDev(data []byte) (map[string]modelsDevProvider, map[string]Rates, error) {
	var providers map[string]modelsDevProvider
	if err := json.Unmarshal(data, &providers); err != nil {
		return nil, nil, fmt.Errorf("pricing: parse Models.dev data: %w", err)
	}
	return filterModelsDev(providers)
}

func modelsDevRates(data []byte) (map[string]Rates, error) {
	_, models, err := parseModelsDev(data)
	return models, err
}

func modelsDevSnapshot(data []byte) ([]byte, error) {
	kept, _, err := parseModelsDev(data)
	if err != nil {
		return nil, err
	}
	doc := modelsDevDoc{Providers: kept}
	doc.Meta.Source, doc.Meta.License, doc.Meta.Fetched = ModelsDevURL, modelsDevLicense, today()
	return json.MarshalIndent(doc, "", " ")
}

// BuildModelsDevSnapshot filters Models.dev API data into the reviewed JSON
// snapshot. Used by the offline snapshot generator.
func BuildModelsDevSnapshot(data []byte) ([]byte, error) { return modelsDevSnapshot(data) }
