package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// TestUpgradeReadsFinishedSessionEvents: a release that did not know
// skill.invoked_ref left a checkpoint on a file that never changes again. The
// file must be read once more, with the same keys for the rows already stored.
func TestUpgradeReadsFinishedSessionEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s", eventsFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := eventLine("session.start", "e0", "55.000", `{}`) +
		eventLine("skill.invoked", "e1", "55.316", `{"name":"demo-skill"}`) +
		eventLine("skill.invoked_ref", "e2", "56.028", `{"name":"demo-skill"}`)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	src := adapter.Source{Tool: model.ToolCopilot, Path: path, Meta: map[string]string{metaKind: kindEvents, metaSession: "s"}}
	old := &model.SourceCheckpoint{Tool: model.ToolCopilot, SourcePath: path, Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano()}

	obs, err := Adapter{}.CollectIncremental(context.Background(), src, old)
	if err != nil || obs.Checkpoint == nil || len(obs.Activity) != 2 {
		t.Fatalf("after the upgrade: err=%v checkpoint=%v activity=%+v, want two skill rows", err, obs.Checkpoint, obs.Activity)
	}
	if a, b := obs.Activity[0].DedupKey, obs.Activity[1].DedupKey; a != "copilot|skill|s:e1" || b != "copilot|skill|s:e2" {
		t.Errorf("keys = %q, %q", a, b)
	}
	obs, err = Adapter{}.CollectIncremental(context.Background(), src, obs.Checkpoint)
	if err != nil || obs.Checkpoint != nil || len(obs.Activity) != 0 {
		t.Fatalf("next pass: err=%v checkpoint=%v rows=%d, want no read", err, obs.Checkpoint, len(obs.Activity))
	}
}

// TestExporterPipeIsNotASource: the export path comes from the environment. An
// open of a named pipe would wait for a writer and stop the whole pass.
func TestExporterPipeIsNotASource(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "export.jsonl")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("named pipes unsupported: %v", err)
	}
	t.Setenv(ExporterEnv, pipe)
	watchdog := time.AfterFunc(10*time.Second, func() { panic("the adapter waits on a named pipe") })
	defer watchdog.Stop()
	if obs := collectObs(t, t.TempDir()); len(obs.Events) != 0 {
		t.Fatalf("events = %+v, want none", obs.Events)
	}
}

// TestOversizedLineHidesNothingElse: a line above the limit is dropped and
// reported. The records around it count, and the file gets its checkpoint.
func TestOversizedLineHidesNothingElse(t *testing.T) {
	huge := strings.Repeat("x", maxLineBytes)
	check := func(t *testing.T, src adapter.Source) adapter.Observation {
		t.Helper()
		obs, err := New().Collect(context.Background(), src)
		if err == nil || !strings.Contains(err.Error(), "skipped 1 oversized record(s)") {
			t.Errorf("err = %v, want one oversized record", err)
		}
		if obs.Checkpoint == nil {
			t.Error("the read completed, so it needs a checkpoint")
		}
		return obs
	}

	t.Run("export", func(t *testing.T) {
		home := writeOTEL(t, strings.TrimSpace(rollChat), `{"attributes":{"x":"`+huge+`"}}`,
			strings.TrimSpace(strings.ReplaceAll(rollChat, "trace-r", "trace-s")))
		obs := check(t, adapter.Source{Tool: model.ToolCopilot, Path: filepath.Join(home, ".copilot", "otel", "copilot.jsonl")})
		if len(obs.Events) != 2 {
			t.Errorf("events = %+v, want the two calls", obs.Events)
		}
	})
	t.Run("session events", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), eventsFileName)
		body := eventLine("skill.invoked", "e1", "55.000", `{"name":"a"}`) +
			eventLine("tool.execution_complete", "e2", "56.000", `{"result":"`+huge+`"}`) +
			eventLine("skill.invoked", "e3", "57.000", `{"name":"b"}`)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		obs := check(t, adapter.Source{Tool: model.ToolCopilot, Path: path, Meta: map[string]string{metaKind: kindEvents, metaSession: "s"}})
		if len(obs.Activity) != 2 {
			t.Errorf("activity = %+v, want both skills", obs.Activity)
		}
	})
}
