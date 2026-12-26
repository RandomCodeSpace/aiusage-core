package crush

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// TestLive121CostReplay replays two snapshots of one Crush 1.2.1 session. The
// second turn started a subagent. The child session keeps its own cost, and the
// cost of the parent includes it, so only the parent counts.
//
// The expected cost is the token counters in the proxy log multiplied by the
// published rates in capture.json: 554.99 micro-USD, then 325.45 more, of which
// the child used 86.10.
func TestLive121CostReplay(t *testing.T) {
	const session = "abee81b9-8d85-4ecf-a484-319ce8e0f695"
	const child = "bd35a05a-016d-4a42-9b6e-e8802379e86d$$call_2op5k1hj"
	fixtures := filepath.Join("testdata", "live-1.2.1-ollama-cloud")
	path := filepath.Join(t.TempDir(), dbName)
	apply := func(mtime int64, reset string, files ...string) {
		t.Helper()
		db, err := sql.Open(driverName, path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		script := reset
		for _, f := range files {
			b, err := os.ReadFile(filepath.Join(fixtures, f))
			if err != nil {
				t.Fatal(err)
			}
			script += string(b)
		}
		if _, err := db.Exec(script); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Unix(mtime, 0), time.Unix(mtime, 0)); err != nil {
			t.Fatal(err)
		}
	}
	src := adapter.Source{Tool: model.ToolCrush, Class: model.EventLevel, Path: path,
		Meta: map[string]string{"project": "/workspace/project"}}
	read := func(cp *model.SourceCheckpoint) adapter.Observation {
		t.Helper()
		obs, err := Adapter{}.CollectIncremental(context.Background(), src, cp)
		if err != nil {
			t.Fatal(err)
		}
		return obs
	}
	check := func(obs adapter.Observation, delta, total, prompt, completion, when int64, key string) {
		t.Helper()
		if len(obs.Events) != 1 || len(obs.Snapshots)+len(obs.Activity)+len(obs.TurnContexts) != 0 {
			t.Fatalf("want one cost-only event: %+v", obs)
		}
		e := obs.Events[0]
		cost, known := e.Cost()
		if !known || cost != delta || e.PriceSource != PriceSourceReported || e.Kind != model.KindUsage ||
			e.Tool != model.ToolCrush || e.SessionID != session || e.Project != "/workspace/project" ||
			e.Provider != "ollama-cloud" || e.Model != "" || e.DedupKey != key ||
			!e.EventTime.Equal(time.Unix(when, 0)) {
			t.Fatalf("wrong cost event: %+v", e)
		}
		if e.InputTokens|e.OutputTokens|e.CacheCreationTokens|e.CacheReadTokens|e.ReasoningTokens|e.TotalTokens != 0 {
			t.Fatalf("assigned counters became usage: %+v", e)
		}
		var raw rawPayload
		if err := json.Unmarshal([]byte(e.Raw), &raw); err != nil {
			t.Fatal(err)
		}
		if raw.Model != "glm-5.3-flash:cloud" || raw.Provider != "ollama-cloud" || raw.ModelsSeen != 1 ||
			raw.CostMicroUSD != total || raw.CostDeltaMicroUSD != delta ||
			raw.PromptTokensAssigned != prompt || raw.CompletionTokensAssigned != completion {
			t.Fatalf("wrong audit evidence: %+v", raw)
		}
		marks := state(t, obs).Cost
		if _, counted := marks[child]; counted || marks[session] != total {
			t.Fatalf("watermarks %v, want only %s at %d", marks, session, total)
		}
	}

	apply(1, "", "schema.sql", "first.sql")
	first := read(nil)
	check(first, 555, 555, 2426, 3, 1798310827, "crush|cost|"+session+"|555")
	if again := read(first.Checkpoint); len(again.Events) != 0 {
		t.Fatalf("unchanged first snapshot charged again: %+v", again.Events)
	}

	apply(2, "DELETE FROM messages; DELETE FROM sessions;", "second.sql")
	second := read(first.Checkpoint)
	check(second, 325, 880, 2522, 3, 1798310837, "crush|cost|"+session+"|880")
	if again := read(second.Checkpoint); len(again.Events) != 0 {
		t.Fatalf("unchanged second snapshot charged again: %+v", again.Events)
	}
	check(read(nil), 880, 880, 2522, 3, 1798310837, "crush|cost|"+session+"|880")
}
