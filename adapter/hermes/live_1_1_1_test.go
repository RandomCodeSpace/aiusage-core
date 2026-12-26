package hermes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/collect"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

const (
	live111Root    = "local-015f1cb64c3d020d9b1d6c2fdce2b954ab7ce998f28ae8e0a054f784d35bd236"
	live111Profile = "local-ba356c3365c3ff20ef75b6a18850daf3bbc8fa2c3ca03bf0540a3d6f26f2587a"
	live111Aux     = live111Profile + `/aux/["title_generation","custom","glm-5.3-flash"]`
)

type cell111 struct {
	key, session, model, db         string
	input, output, cacheRead, total int64
	observed                        float64
}

// live111DB replaces the database in home with one 1.1.1 capture and returns
// its path.
func live111DB(t *testing.T, home, stage string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/live-1.1.1-" + stage + ".sql")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"before":  "47d60248cffd3b611d33d126f042b964b532ff974ef8ade9f7ece84455e84bcd",
		"after":   "09c23735c3d6bc2cb0297e787a08078777629e221a5cc21dec5ce632a7cbd3aa",
		"profile": "6c3b04ef93d757251171bdf5a7c3a668e55d3dbc3e06147ffbbe5f8a6ba4673a",
	}[stage]
	if fmt.Sprintf("%x", sha256.Sum256(body)) != want {
		t.Fatal("captured fixture hash changed")
	}
	path := filepath.Join(home, dbName)
	execDB(t, path, "DROP TABLE IF EXISTS sessions; DROP TABLE IF EXISTS session_model_usage;"+string(body))
	return path
}

func execDB(t *testing.T, path, query string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(driverName, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// TestLive111ProfilesAndAuxiliaryUsage replays a default home and a named
// profile. The expected counters are those that the model server reported.
func TestLive111ProfilesAndAuxiliaryUsage(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	work := filepath.Join(root, "profiles", "work")
	live111DB(t, root, "before")
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	a := Adapter{}
	cfg := adapter.DiscoverConfig{Overrides: map[string]string{model.ToolHermes: root}}
	run := func(want int) {
		t.Helper()
		stats, err := collect.RunOnce(ctx, adapter.NewRegistry(a), ledger, cfg)
		if err != nil || len(stats.Errors) != 0 || stats.EventsInserted != want || stats.ActivityInserted != 0 || stats.TurnContextsInserted != 0 {
			t.Fatalf("run = %+v, %v, want %d", stats, err, want)
		}
	}
	type cell struct {
		key, session, model             string
		input, output, cacheRead, total int64
		observed                        float64
	}
	// One source covers the home and its profiles.
	source := func() adapter.Source {
		t.Helper()
		srcs, err := a.Discover(ctx, cfg)
		if err != nil || len(srcs) != 1 || srcs[0].Path != filepath.Join(root, dbName) {
			t.Fatalf("sources = %+v, %v", srcs, err)
		}
		return srcs[0]
	}
	check := func(want ...cell111) {
		t.Helper()
		obs, err := a.Collect(ctx, source())
		if err != nil || len(obs.Snapshots) != len(want) || len(obs.Events)+len(obs.Activity)+len(obs.TurnContexts) != 0 {
			t.Fatalf("observation = %+v, %v", obs, err)
		}
		for i, w := range want {
			s := obs.Snapshots[i]
			at := time.Unix(0, int64(w.observed*1e9))
			if s.Key != w.key || s.SessionID != w.session || s.Tool != model.ToolHermes || s.Model != w.model || s.Provider != "custom" || s.Project != "hermes" || s.SourcePath != filepath.Join(root, w.db) ||
				s.InputTokens != w.input || s.OutputTokens != w.output || s.CacheReadTokens != w.cacheRead || s.CacheCreationTokens != 0 || s.ReasoningTokens != 0 || s.TotalTokens != w.total || s.ObservedTime.Sub(at).Abs() > time.Microsecond {
				t.Fatalf("snapshot %d = %+v, want %+v", i, s, w)
			}
		}
	}
	workDB := filepath.Join("profiles", "work", dbName)
	profileCells := []cell111{
		{live111Profile, live111Profile, "glm-5.3-flash:cloud", workDB, 3752, 23, 0, 3775, 1798310931.8397317},
		{live111Aux, live111Profile, "glm-5.3-flash", workDB, 242, 13, 0, 255, 1798310878.4574072},
	}

	check(cell111{live111Root, live111Root, "glm-5.3-flash:cloud", dbName, 3638, 86, 3072, 6796, 1798310767.3968782})
	run(1)
	run(0)

	live111DB(t, work, "profile")
	check(append([]cell111{{live111Root, live111Root, "glm-5.3-flash:cloud", dbName, 3638, 86, 3072, 6796, 1798310767.3968782}}, profileCells...)...)
	run(2)
	run(0)

	live111DB(t, root, "after")
	check(append([]cell111{{live111Root, live111Root, "glm-5.3-flash:cloud", dbName, 3882, 115, 6272, 10269, 1798310831.3983579}}, profileCells...)...)
	run(1)
	run(0)
	// The same rows again, past the file stamp gate.
	live111DB(t, root, "after")
	live111DB(t, work, "profile")
	run(0)

	// An old profile clone holds a copy of the root sessions.
	live111DB(t, filepath.Join(root, "profiles", "clone"), "before")
	run(0)

	events, err := ledger.ListEvents(ctx, store.Filter{})
	if err != nil || len(events) != 4 {
		t.Fatalf("events = %d, %v", len(events), err)
	}
	var total int64
	for _, ev := range events {
		total += ev.TotalTokens
		if ev.CostMicroUSD != nil || ev.PriceSource != "" || ev.ReasoningTokens != 0 {
			t.Fatalf("invented accounting = %+v", ev)
		}
		if ev.TotalTokens == 3473 && (ev.InputTokens != 244 || ev.OutputTokens != 29 || ev.CacheReadTokens != 3200) {
			t.Fatalf("delta = %+v", ev)
		}
	}
	// 10269 root + 3775 profile + 255 title generation.
	if total != 14299 {
		t.Fatalf("stored total = %d", total)
	}

	// Constructed edges. A voice_chat row repeats session counters. A second
	// title call grows the auxiliary cell. Reasoning is part of output.
	execDB(t, filepath.Join(work, dbName), `INSERT INTO session_model_usage (session_id, model, billing_provider, task, input_tokens, output_tokens)
		VALUES ('`+live111Profile+`', 'glm-5.3-flash:cloud', 'custom', 'voice_chat', 1000, 100);
		UPDATE session_model_usage SET input_tokens = 250, output_tokens = 20, reasoning_tokens = 4 WHERE task = 'title_generation'`)
	run(1)
	events, err = ledger.ListEvents(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	total = 0
	var reasoning int64
	for _, ev := range events {
		total += ev.TotalTokens
		reasoning += ev.ReasoningTokens
	}
	if total != 14299+15 || reasoning != 4 {
		t.Fatalf("total = %d, reasoning = %d", total, reasoning)
	}
}

func TestLive111AuxiliarySchemaHoldsCheckpoint(t *testing.T) {
	path := live111DB(t, t.TempDir(), "profile")
	execDB(t, path, "ALTER TABLE session_model_usage RENAME COLUMN last_seen TO renamed")
	obs, err := (Adapter{}).Collect(context.Background(), adapter.Source{Tool: model.ToolHermes, Path: path})
	if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Snapshots) != 1 {
		t.Fatalf("damaged = %+v, %v", obs, err)
	}
}
