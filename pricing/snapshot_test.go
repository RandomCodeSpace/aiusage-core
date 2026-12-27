package pricing

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	update    = flag.Bool("update", false, "rewrite the embedded price tables from upstream")
	updateDir = flag.String("update-dir", "data", "where -update writes")
)

// embeddedTable and embeddedModelsDevTable expand the packed embedded tables
// for tests that iterate over every model. The engine never does this.
var (
	embeddedTable          = sync.OnceValue(func() *Table { return expand(New(Options{}).embedded) })
	embeddedModelsDevTable = sync.OnceValue(func() *Table { return expand(New(Options{}).modelsDevEmbedded) })
)

func expand(t *Table) *Table {
	out := *t
	out.Models = map[string]Rates{}
	_, body, _ := strings.Cut(string(t.rows), "\n")
	for line := range strings.Lines(body) {
		if key, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); key != "" {
			out.Models[key] = unpack(rest)
		}
	}
	return &out
}

func decodeModelsDevSnapshot(data []byte, prefix string) (*Table, error) {
	var doc modelsDevDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	_, models, err := filterModelsDev(doc.Providers)
	if err != nil {
		return nil, err
	}
	if _, err := time.Parse("2006-01-02", doc.Meta.Fetched); doc.Meta.Fetched != "" && err != nil {
		return nil, fmt.Errorf("fetch date: %w", err)
	}
	t := newTable(prefix, pack(doc.Meta.Fetched, models), true)
	return expand(t), nil
}

// TestUpdateEmbeddedTables regenerates the embedded tables from upstream:
//
//	go test ./pricing -run UpdateEmbeddedTables -update
//
// The rows are sorted text, so review them as a diff.
func TestUpdateEmbeddedTables(t *testing.T) {
	if !*update {
		t.Skip("needs -update and the network")
	}
	providers := []string{"anthropic", "openai", "gemini", "github_copilot", "vertex_ai-anthropic_models", "vertex_ai-language-models"}
	e := New(Options{})
	data, err := e.fetch(t.Context(), RefreshURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := decodeUpstream(data)
	if err != nil {
		t.Fatal(err)
	}
	for name, msg := range raw {
		var head struct {
			Provider string `json:"litellm_provider"`
			Mode     string `json:"mode"`
		}
		if json.Unmarshal(msg, &head) != nil || !slices.Contains(providers, head.Provider) || !slices.Contains([]string{"chat", "responses", "completion"}, head.Mode) {
			delete(raw, name)
		}
	}
	if data, err = e.fetch(t.Context(), ModelsDevURL); err != nil {
		t.Fatal(err)
	}
	dev, err := modelsDevRates(data)
	if err != nil {
		t.Fatal(err)
	}
	// Each table carries its notice, because the linker can drop modelsDevLicense.
	for name, table := range map[string]struct {
		notice string
		models map[string]Rates
	}{
		"litellm.tsv":   {"Source: https://github.com/BerriAI/litellm (MIT)", decodeModels(raw)},
		"modelsdev.tsv": {strings.TrimSpace(modelsDevLicense), dev},
	} {
		head, body, _ := strings.Cut(string(pack(today(), table.models)), "\n")
		text := head + "\n\t" + strings.ReplaceAll(table.notice, "\n", "\n\t") + "\n" + body
		if err := os.WriteFile(filepath.Join(*updateDir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEmbeddedTablesCarryTheirNotice(t *testing.T) {
	if !strings.Contains(modelsDevRows, "Copyright (c) 2025 models.dev") || !strings.Contains(litellmRows, "BerriAI/litellm") {
		t.Fatal("an embedded table lost its license notice")
	}
	if _, ok := rows(modelsDevRows).find("opencode/big-pickle"); !ok {
		t.Fatal("the notice broke the lookup")
	}
}
