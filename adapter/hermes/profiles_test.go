package hermes

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/collect"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// These tests use the 1.1.1 captures with constructed changes. The captures
// hold 6796 tokens ("before"), 10269 tokens ("after", the same session) and
// 4030 tokens ("profile": 3775 in the session and 255 in title generation).

// homeLedger returns a Hermes home and a check of the total that one ledger
// holds after one more collection cycle. errorsWanted is the number of source
// errors of that cycle.
func homeLedger(t *testing.T) (string, func(want int64, errorsWanted int)) {
	t.Helper()
	root := t.TempDir()
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	cfg := adapter.DiscoverConfig{Overrides: map[string]string{model.ToolHermes: root}}
	return root, func(want int64, errorsWanted int) {
		t.Helper()
		stats, err := collect.RunOnce(t.Context(), adapter.NewRegistry(Adapter{}), ledger, cfg)
		if err != nil || len(stats.Errors) != errorsWanted {
			t.Fatalf("run = %+v, %v", stats, err)
		}
		events, err := ledger.ListEvents(t.Context(), store.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		var total int64
		for _, ev := range events {
			total += ev.TotalTokens
		}
		if total != want {
			t.Fatalf("ledger = %d, want %d", total, want)
		}
	}
}

func profileHome(root, name string) string { return filepath.Join(root, "profiles", name) }

func TestSessionCopiesCountOnce(t *testing.T) {
	const clear = "DELETE FROM session_model_usage; DELETE FROM sessions"
	t.Run("stale copy in a second profile", func(t *testing.T) {
		root, check := homeLedger(t)
		live111DB(t, profileHome(root, "a"), "after")
		check(10269, 0)
		live111DB(t, profileHome(root, "b"), "before")
		check(10269, 0)
	})
	t.Run("older root database appears later", func(t *testing.T) {
		root, check := homeLedger(t)
		live111DB(t, profileHome(root, "a"), "after")
		check(10269, 0)
		live111DB(t, root, "before")
		check(10269, 0)
	})
	t.Run("largest copy is deleted", func(t *testing.T) {
		root, check := homeLedger(t)
		main := live111DB(t, root, "after")
		stale := live111DB(t, profileHome(root, "a"), "before")
		check(10269, 0)
		execDB(t, main, clear)
		execDB(t, stale, "CREATE TABLE unrelated(x)")
		check(10269, 0)
		execDB(t, stale, "CREATE TABLE unrelated2(x)")
		check(10269, 0)
	})
	t.Run("session moves to an older copy", func(t *testing.T) {
		root, check := homeLedger(t)
		main := live111DB(t, root, "after")
		check(10269, 0)
		execDB(t, main, clear)
		live111DB(t, profileHome(root, "a"), "before")
		check(10269, 0)
	})
	t.Run("profile is renamed and removed", func(t *testing.T) {
		root, check := homeLedger(t)
		live111DB(t, profileHome(root, "a"), "profile")
		check(4030, 0)
		if err := os.Rename(profileHome(root, "a"), profileHome(root, "b")); err != nil {
			t.Fatal(err)
		}
		check(4030, 0)
		if err := os.RemoveAll(profileHome(root, "b")); err != nil {
			t.Fatal(err)
		}
		check(4030, 0)
	})
}

// A copy that grows after the clone adds its growth. When both copies grow,
// only the growth above the highest value counts.
func TestResumedSessionCopyAddsGrowth(t *testing.T) {
	grow := func(main, title string) string {
		return "UPDATE sessions SET input_tokens = input_tokens + " + main + `;
			UPDATE session_model_usage SET input_tokens = input_tokens + ` + main + ` WHERE task = '';
			UPDATE session_model_usage SET input_tokens = input_tokens + ` + title + ` WHERE task = 'title_generation'`
	}
	root, check := homeLedger(t)
	original := live111DB(t, root, "profile")
	clone := live111DB(t, profileHome(root, "clone"), "profile")
	check(4030, 0)
	execDB(t, clone, grow("10", "5"))
	check(4045, 0)
	execDB(t, original, grow("7", "2"))
	check(4045, 0)
	execDB(t, original, grow("7", "2"))
	check(4049, 0) // main 14 passes 10 by 4; title 4 stays under 5
}

// A session in one database keeps the reset rule of the collector.
func TestSingleSessionResetStillCounts(t *testing.T) {
	root, check := homeLedger(t)
	live111DB(t, root, "after")
	check(10269, 0)
	live111DB(t, root, "before")
	check(10269+6796, 0)
}

func TestAuxiliaryKeysDoNotCollide(t *testing.T) {
	root, check := homeLedger(t)
	path := live111DB(t, root, "profile")
	execDB(t, path, `UPDATE session_model_usage SET model = 'org/m' WHERE task = 'title_generation';
		INSERT INTO session_model_usage (session_id, task, model, billing_provider, input_tokens)
		SELECT id, 'title_generation', 'm', 'custom/org', 100 FROM sessions`)
	check(4130, 0)
	execDB(t, path, "CREATE TABLE unrelated(x)")
	check(4130, 0)
}

func TestDamagedAuxiliaryCounterHoldsCell(t *testing.T) {
	root, check := homeLedger(t)
	path := live111DB(t, root, "profile")
	check(4030, 0)
	for _, value := range []string{"'bad'", "1.5", "x'00'"} {
		execDB(t, path, "UPDATE session_model_usage SET input_tokens = "+value+" WHERE task = 'title_generation'")
		check(4030, 1)
		obs, err := (Adapter{}).Collect(t.Context(), adapter.Source{Tool: model.ToolHermes, Path: path})
		if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Snapshots) != 1 {
			t.Fatalf("damaged = %+v, %v", obs, err)
		}
	}
	execDB(t, path, "UPDATE session_model_usage SET input_tokens = 242 WHERE task = 'title_generation'")
	check(4030, 0)
}

func TestDamagedRootKeepsProfiles(t *testing.T) {
	root, check := homeLedger(t)
	execDB(t, filepath.Join(root, dbName), "CREATE TABLE partial(x)")
	live111DB(t, profileHome(root, "work"), "profile")
	check(4030, 1)
	check(4030, 1)
}

// A damaged database must not stop the adapter from remembering the copies of
// the healthy ones.
func TestDamagedDatabaseKeepsCopyMarks(t *testing.T) {
	root, check := homeLedger(t)
	execDB(t, filepath.Join(root, dbName), "CREATE TABLE partial(x)")
	live111DB(t, profileHome(root, "a"), "after")
	check(10269, 1)
	if err := os.RemoveAll(profileHome(root, "a")); err != nil {
		t.Fatal(err)
	}
	live111DB(t, profileHome(root, "b"), "before")
	check(10269, 1)
}

// An older version of this adapter stored the file stamps and the session
// hashes only. It did not read session_model_usage.
func TestOldCheckpointReadsAuxiliaryUsage(t *testing.T) {
	path := live111DB(t, t.TempDir(), "profile")
	src := adapter.Source{Tool: model.ToolHermes, Path: path}
	size, mtime := fileStamp(path)
	walSize, walMTime := fileStamp(path + "-wal")
	old, err := json.Marshal(map[string]any{"dbSize": size, "dbMtime": mtime, "walSize": walSize, "walMtime": walMTime,
		// The hash that the older adapter stored for this capture.
		"sessions": map[string]string{live111Profile: "e464e5ac569cfe74"}})
	if err != nil {
		t.Fatal(err)
	}
	next, err := (Adapter{}).CollectIncremental(t.Context(), src, &model.SourceCheckpoint{State: string(old)})
	if err != nil || len(next.Snapshots) != 1 || next.Snapshots[0].Key != live111Aux || next.Snapshots[0].TotalTokens != 255 || next.Checkpoint == nil {
		t.Fatalf("after upgrade = %+v, %v", next, err)
	}
}

// The source of a home reads its profiles, also when HERMES_HOME names one of
// them too.
func TestProfileSourceFolding(t *testing.T) {
	root := t.TempDir()
	live111DB(t, profileHome(root, "work"), "profile")
	t.Setenv(HomeEnv, profileHome(root, "work")+","+root)
	srcs, err := (Adapter{}).Discover(t.Context(), adapter.DiscoverConfig{})
	if err != nil || len(srcs) != 1 || srcs[0].Path != filepath.Join(root, dbName) {
		t.Fatalf("sources = %+v, %v", srcs, err)
	}
	obs, err := (Adapter{}).Collect(t.Context(), srcs[0])
	if err != nil || len(obs.Snapshots) != 2 {
		t.Fatalf("observation = %+v, %v", obs, err)
	}
}
