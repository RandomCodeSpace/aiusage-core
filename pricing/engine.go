package pricing

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// RefreshURL is the upstream LiteLLM price table URL.
const RefreshURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

// ModelsDevURL is the upstream Models.dev price catalog URL.
const ModelsDevURL = "https://models.dev/api.json"

const (
	cacheFile          = "prices-litellm.tsv"
	modelsDevCacheFile = "prices-modelsdev.tsv"
	legacyCacheFile    = "prices-litellm.json"
	refreshInterval    = 24 * time.Hour
	refreshTimeout     = 10 * time.Second
	maxTableBytes      = 32 << 20
	maxMemo            = 4096
)

//go:embed data/litellm.tsv
var litellmRows string

//go:embed data/modelsdev.tsv
var modelsDevRows string

var (
	defaultEmbedded          = newTable("embedded", rows(litellmRows), false)
	defaultModelsDevEmbedded = newTable("embedded-modelsdev", rows(modelsDevRows), true)
	defaultHTTPClient        = &http.Client{Timeout: refreshTimeout}
	defaultEmbeddedRevision  = buildRevision(ladder{nil, nil, nil, defaultEmbedded, defaultModelsDevEmbedded})
	nowFn                    = func() time.Time { return time.Now().UTC() }
)

func today() string { return nowFn().UTC().Format("2006-01-02") }

// Options configures the pricing engine.
type Options struct {
	DataDir   string
	Refresh   bool
	Overrides map[string]Rates
}

// Engine resolves charges through the price ladder and is safe for concurrent use.
type Engine struct {
	overrides, embedded, modelsDevEmbedded *Table

	mu                   sync.RWMutex
	refreshed            *Table
	modelsDevRefreshed   *Table
	modelsDevLastAttempt time.Time
	memo                 *memo

	dataDir, url, modelsDevURL string
	refresh                    bool
	client                     *http.Client
}

type ladder [5]*Table

type memo struct {
	ladder
	hits     map[[2]string][]hit
	revision string
}

type hit struct {
	Rates
	source, long string
	merged       *hit
}

func newHit(r Rates, source string) hit {
	if r.Free {
		source += "+free"
	}
	return hit{Rates: r, source: source, long: source + longContextStamp}
}

func newTable(prefix string, text rows, scoped bool) *Table {
	date, _ := text.head()
	return &Table{Source: prefix + "-" + date, ProviderScoped: scoped, rows: text}
}

// New loads local caches without network requests.
func New(opt Options) *Engine {
	e := &Engine{
		embedded: defaultEmbedded, modelsDevEmbedded: defaultModelsDevEmbedded,
		dataDir: opt.DataDir, refresh: opt.Refresh, client: defaultHTTPClient,
		url: RefreshURL, modelsDevURL: ModelsDevURL,
	}
	if len(opt.Overrides) > 0 {
		models := make(map[string]Rates, len(opt.Overrides))
		for k, v := range opt.Overrides {
			if v.Priceable() {
				models[k] = v
			}
		}
		if len(models) > 0 {
			e.overrides = &Table{Source: SourceOverride, Models: models}
		}
	}
	if opt.DataDir == "" {
		return e
	}
	if data, err := os.ReadFile(filepath.Join(opt.DataDir, cacheFile)); err == nil && rows(data).valid() {
		e.refreshed = newTable("litellm", rows(data), false)
	} else if data, err := os.ReadFile(filepath.Join(opt.DataDir, legacyCacheFile)); err == nil {
		e.refreshed = legacyTable(data)
	}
	if path := filepath.Join(opt.DataDir, modelsDevCacheFile); fresh(path) {
		if data, err := os.ReadFile(path); err == nil && rows(data).valid() {
			e.modelsDevRefreshed = newTable("modelsdev", rows(data), true)
		}
	}
	return e
}

func legacyTable(data []byte) *Table {
	var doc struct {
		Meta   struct{ Fetched string }   `json:"_meta"`
		Models map[string]json.RawMessage `json:"models"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	if doc.Meta.Fetched == "" {
		doc.Meta.Fetched = "unknown"
	}
	return newTable("litellm", pack(doc.Meta.Fetched, decodeModels(doc.Models)), false)
}

func (e *Engine) rungs() ladder {
	return ladder{e.overrides, e.refreshed, e.modelsDevRefreshed, e.embedded, e.modelsDevEmbedded}
}

func (e *Engine) remember(l ladder, save func(*memo)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.memo == nil || e.memo.ladder != l || len(e.memo.hits) >= maxMemo {
		e.memo = &memo{ladder: l, hits: make(map[[2]string][]hit)}
	}
	save(e.memo)
}

func (e *Engine) recall() (ladder, *memo) {
	l := e.rungs()
	if e.memo == nil || e.memo.ladder != l {
		return l, nil
	}
	return l, e.memo
}

func buildRevision(l ladder) string {
	revision := "prices-v2"
	for _, t := range l {
		digest := "-"
		if t != nil && t.rows == "" {
			for _, r := range t.Models {
				for _, rate := range r.cells() {
					if math.IsNaN(*rate) || math.IsInf(*rate, 0) {
						return ""
					}
				}
			}
			t = newTable("", pack("", t.Models), false)
		}
		if t != nil {
			_, digest = t.rows.head()
		}
		revision += "-" + digest[:min(len(digest), 16)]
	}
	return revision
}

// Revision identifies the loaded rates, ignoring fetch dates.
func (e *Engine) Revision() string {
	if e == nil {
		return ""
	}
	e.mu.RLock()
	l, m := e.recall()
	var rev string
	if m != nil {
		rev = m.revision
	}
	e.mu.RUnlock()
	if rev != "" {
		return rev
	}
	if l == (ladder{nil, nil, nil, defaultEmbedded, defaultModelsDevEmbedded}) {
		return defaultEmbeddedRevision
	}
	if rev = buildRevision(l); rev == "" {
		return ""
	}
	e.remember(l, func(m *memo) { m.revision = rev })
	return rev
}

func (e *Engine) hits(provider, name string) []hit {
	key := [2]string{provider, name}
	e.mu.RLock()
	l, m := e.recall()
	var hits []hit
	var ok bool
	if m != nil {
		hits, ok = m.hits[key]
	}
	e.mu.RUnlock()
	if ok {
		return hits
	}
	for i, t := range l {
		r, ok := t.Lookup(provider, name)
		if !ok {
			continue
		}
		h := newHit(r, t.Source)
		if i == 0 {
			for _, low := range l[1:] {
				if base, ok := low.Lookup(provider, name); ok {
					merged := newHit(r.fill(base), t.Source+"+"+low.Source)
					h.merged = &merged
					break
				}
			}
		}
		hits = append(hits, h)
	}
	e.remember(l, func(m *memo) { m.hits[[2]string{strings.Clone(provider), strings.Clone(name)}] = hits })
	return hits
}

// Price resolves a charge against the price ladder in micro-USD.
func (e *Engine) Price(c Charge) (int64, string, bool) {
	if e == nil {
		return 0, "", false
	}
	return price(e.hits(c.Provider, c.Model), &c)
}

func price(hits []hit, c *Charge) (int64, string, bool) {
	for i := range hits {
		h := &hits[i]
		micro := h.cost(c)
		if h.merged != nil {
			if m := h.merged.cost(c); m != micro {
				h, micro = h.merged, m
			}
		}
		switch {
		case h.Free:
			return 0, h.source, true
		case micro == 0 && c.Tokens() > 0:
			continue
		case h.longApplies(*c):
			return micro, h.long, true
		}
		return micro, h.source, true
	}
	return 0, "", false
}

// PriceEvent prices a usage event (satisfies collect.Pricer).
func (e *Engine) PriceEvent(ev model.UsageEvent) (int64, string, bool) {
	return e.Price(ChargeFor(ev))
}

// PriceStoredEvent prices an event without relying on transient CacheTTL splits.
func (e *Engine) PriceStoredEvent(ev model.UsageEvent) (int64, string, bool) {
	if e == nil {
		return 0, "", false
	}
	c := ChargeFor(ev)
	hits := e.hits(c.Provider, c.Model)
	c.CacheWrite5m, c.CacheWrite1h = ev.CacheCreationTokens, 0
	cost, source, ok := price(hits, &c)
	if !ok || ev.CacheCreationTokens == 0 {
		return cost, source, ok
	}
	c.CacheWrite5m, c.CacheWrite1h = 0, ev.CacheCreationTokens
	if other, otherSource, ok := price(hits, &c); !ok || cost != other || source != otherSource {
		return 0, "", false
	}
	return cost, source, true
}

// Refresh independently updates the LiteLLM and Models.dev feeds when due.
func (e *Engine) Refresh(ctx context.Context) error {
	if e == nil || !e.refresh || e.dataDir == "" {
		return nil
	}
	var lite, dev error
	if !fresh(filepath.Join(e.dataDir, cacheFile)) {
		lite = e.pull(ctx, e.url, "litellm", cacheFile, litellmRates, &e.refreshed)
	}
	if e.modelsDevDue() {
		if dev = e.pull(ctx, e.modelsDevURL, "modelsdev", modelsDevCacheFile, modelsDevRates, &e.modelsDevRefreshed); dev != nil {
			dev = fmt.Errorf("pricing: models.dev refresh: %w", dev)
		}
	}
	return errors.Join(lite, dev)
}

func (e *Engine) modelsDevDue() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := nowFn()
	if e.modelsDevURL == "" || (!e.modelsDevLastAttempt.IsZero() && now.Sub(e.modelsDevLastAttempt) < refreshInterval) ||
		(e.modelsDevRefreshed != nil && fresh(filepath.Join(e.dataDir, modelsDevCacheFile))) {
		return false
	}
	e.modelsDevLastAttempt = now
	return true
}

func (e *Engine) pull(ctx context.Context, url, prefix, file string, decode func([]byte) (map[string]Rates, error), rung **Table) error {
	data, err := e.fetch(ctx, url)
	var models map[string]Rates
	if err == nil {
		models, err = decode(data)
	}
	e.mu.Lock()
	if err != nil {
		if rung == &e.modelsDevRefreshed {
			*rung = nil
		}
		e.mu.Unlock()
		return err
	}
	text := pack(today(), models)
	*rung = newTable(prefix, text, rung == &e.modelsDevRefreshed)
	e.mu.Unlock()
	return writeCache(e.dataDir, file, string(text))
}

func (e *Engine) fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("pricing: build refresh request: %w", err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pricing: fetch price table: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pricing: fetch price table: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTableBytes+1))
	if err != nil {
		return nil, fmt.Errorf("pricing: read price table: %w", err)
	}
	if len(data) > maxTableBytes {
		return nil, errors.New("pricing: price table exceeds size limit")
	}
	return data, nil
}

func fresh(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && nowFn().Sub(fi.ModTime()) < refreshInterval
}

func writeCache(dir, name, text string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pricing: create data dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, name+".tmp*")
	if err != nil {
		return fmt.Errorf("pricing: create price cache: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(text)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		return fmt.Errorf("pricing: write price cache: %w", err)
	}
	return nil
}
