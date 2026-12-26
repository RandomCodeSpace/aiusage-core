package opencode

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// The expected counters come from the raw captures and from the log of a proxy
// that recorded the usage of each model response. Every request has the local
// Ollama endpoint as provider. No response reported reasoning or cache write.

type liveUsage struct {
	id, session                       string
	created                           int64
	input, output, reasoning, cacheRd int64
	total                             int64
}

type liveCall struct {
	message, key, name string
}

type liveStage struct {
	marker string // comment that starts the stage; empty for the first one
	usage  []liveUsage
	calls  []liveCall
	// The number of usage records and calls that an earlier stage stored already.
	knownUsage, knownCalls int
}

// replayLive applies the stages of a fixture one after the other. In each stage
// it checks the new records, a repeated pass, a full read, and the ledger. It
// returns the source and the last checkpoint.
func replayLive(t *testing.T, fixture string, stages []liveStage) (adapter.Source, *model.SourceCheckpoint) {
	t.Helper()
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	rest := string(raw)
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	ctx := context.Background()
	src := adapter.Source{Tool: model.ToolOpenCode, Class: model.EventLevel, Path: path, Meta: map[string]string{"kind": kindDB}}
	collect := func(cp *model.SourceCheckpoint) adapter.Observation {
		t.Helper()
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		obs, err := (Adapter{}).CollectIncremental(ctx, src, cp)
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("collection changed source database bytes")
		}
		return obs
	}
	apply := func(obs adapter.Observation, events, calls int) {
		t.Helper()
		got, err := ledger.ApplyBatch(ctx, store.ObservationBatch{Events: obs.Events, Activity: obs.Activity, Checkpoint: obs.Checkpoint})
		if err != nil || got.Events != events || got.Activity != calls {
			t.Fatalf("apply = %+v, %v; want %d usage and %d calls", got, err, events, calls)
		}
	}
	var cp *model.SourceCheckpoint
	for i, stage := range stages {
		script := rest
		if i+1 < len(stages) {
			var ok bool
			script, rest, ok = strings.Cut(rest, "-- "+stages[i+1].marker+"\n")
			if !ok {
				t.Fatalf("fixture has no stage %q", stages[i+1].marker)
			}
		}
		if _, err := db.Exec(script); err != nil {
			t.Fatal(err)
		}
		obs := collect(cp)
		if obs.Checkpoint == nil {
			t.Fatalf("stage %d has no checkpoint", i)
		}
		var usage []liveUsage
		seen := map[string]model.UsageEvent{}
		for _, e := range obs.Events {
			usage = append(usage, liveUsage{e.MessageID, e.SessionID, e.EventTime.UnixMilli(),
				e.InputTokens, e.OutputTokens, e.ReasoningTokens, e.CacheReadTokens, e.TotalTokens})
			if e.DedupKey != "opencode|"+e.MessageID || e.Model != "deepseek-v4.1-flash:cloud" || e.Provider != "capture" ||
				e.Project != "/workspace/project" || e.CacheCreationTokens != 0 || e.CostMicroUSD != nil || e.Kind != model.KindUsage {
				t.Fatalf("stage %d usage = %+v", i, e)
			}
			seen[e.MessageID] = e
		}
		if !reflect.DeepEqual(usage, stage.usage) {
			t.Fatalf("stage %d usage:\n got %+v\nwant %+v", i, usage, stage.usage)
		}
		var calls []liveCall
		for _, c := range obs.Activity {
			calls = append(calls, liveCall{c.MessageID, c.DedupKey, c.Name})
			e := seen[c.MessageID]
			if c.UsageDedupKey != e.DedupKey || c.SessionID != e.SessionID || c.Project != e.Project || c.Model != e.Model ||
				!c.EventTime.Equal(e.EventTime) || c.CallsInTurn != 1 || c.TurnSeq != 0 || c.Kind != model.ActivityTool {
				t.Fatalf("stage %d call = %+v", i, c)
			}
		}
		if !reflect.DeepEqual(calls, stage.calls) {
			t.Fatalf("stage %d calls:\n got %+v\nwant %+v", i, calls, stage.calls)
		}
		apply(obs, len(stage.usage)-stage.knownUsage, len(stage.calls)-stage.knownCalls)
		apply(obs, 0, 0)
		cp = obs.Checkpoint
		if idle := collect(cp); len(idle.Events) != 0 || len(idle.Activity) != 0 {
			t.Fatalf("stage %d idle replay emitted data: %+v", i, idle)
		}
		// A full read gives no record that the incremental passes did not store.
		apply(collect(nil), 0, 0)
	}
	return src, cp
}

const readCall = "read"

// The 1.x line still writes message and part rows.
func TestLiveWriter1196DBReplay(t *testing.T) {
	const session = "ses_d4c4e43d9ffenn4s2DmmZepy8p"
	replayLive(t, "testdata/live-1.19.6.sql", []liveStage{
		{usage: []liveUsage{
			{"msg_2b3b1be90001k23SNVRs3dBMrn", session, 1798311100048, 5565, 117, 0, 1920, 7602},
			{"msg_2b3b1c484001f0LXKgRjZ3W2J8", session, 1798311101572, 302, 3, 0, 7424, 7729},
		}, calls: []liveCall{
			{"msg_2b3b1be90001k23SNVRs3dBMrn", "opencode|part|prt_2b3b1c40f001VvH9VO3LbuLASn", readCall},
		}},
		{marker: "second prompt", usage: []liveUsage{
			{"msg_2b3b1ccc10011pzLnmALXLhyCX", session, 1798311103681, 60, 29, 0, 7680, 7769},
		}},
	})
}

// A database that 2.6.7 created has no message table. The third stage is a
// committed revert: 2.6.7 deleted the rows of the second prompt, and the next
// prompt used their rowids again. The usage of the deleted answer stays in the
// ledger, and the new answer must not be missed.
func TestLiveWriter267DBReplay(t *testing.T) {
	const session = "ses_d4c52a6b8ffeFIuh08D6jCwxYP"
	replayLive(t, "testdata/live-2.6.7.sql", []liveStage{
		{usage: []liveUsage{
			{"msg_2b3ad5f59001G14Kje9SV9wbR2", session, 1798310813533, 5991, 39, 0, 384, 6414},
			{"msg_2b3ad6281001vnuA3b8wOF7sFb", session, 1798310814340, 171, 3, 0, 6272, 6446},
		}, calls: []liveCall{
			{"msg_2b3ad5f59001G14Kje9SV9wbR2", "opencode|part|msg_2b3ad5f59001G14Kje9SV9wbR2|call_rdrb51ds", readCall},
		}},
		{marker: "second prompt", usage: []liveUsage{
			{"msg_2b3ad6945001YtSlCoVFZjg2ds", session, 1798310816074, 56, 13, 0, 6400, 6469},
		}},
		{marker: "committed revert of the second prompt, then a new prompt", usage: []liveUsage{
			{"msg_2b3ad5f59001G14Kje9SV9wbR2", session, 1798310813533, 5991, 39, 0, 384, 6414},
			{"msg_2b3ad6281001vnuA3b8wOF7sFb", session, 1798310814340, 171, 3, 0, 6272, 6446},
			{"msg_2b3b2075a001rEJTGk8zx1ZbkU", session, 1798311118690, 168, 19, 0, 6400, 6587},
		}, calls: []liveCall{
			{"msg_2b3ad5f59001G14Kje9SV9wbR2", "opencode|part|msg_2b3ad5f59001G14Kje9SV9wbR2|call_rdrb51ds", readCall},
		}, knownUsage: 2, knownCalls: 1},
	})
}

// One session starts a sub-agent and is then forked and compacted. The fork
// has copies of three answers of its parent with new ids. Only its own answer
// is usage. The compaction row holds the usage of the summary request.
func TestLiveWriter267ForkSubagentCompaction(t *testing.T) {
	const (
		parent = "ses_d4c526ea8ffer0MDr0zbHZnqdS"
		child  = "ses_d4c52695effebCnvBm5HrS5jCq"
		fork   = "ses_d4c5246a2ffeKZN3g9sWyyGhfW"
	)
	replayLive(t, "testdata/live-2.6.7-sessions.sql", []liveStage{
		{usage: []liveUsage{
			{"msg_2b3ad93cc001EjH685GoF5A2Q0", parent, 1798310826960, 6097, 78, 0, 288, 6463},
			{"msg_2b3ad96f5001bLJ3QHREwGqkJh", child, 1798310827769, 2066, 15, 0, 0, 2081},
			{"msg_2b3ad96d4001UI8BlBOdTQmY01", parent, 1798310827739, 260, 38, 0, 6334, 6632},
			{"msg_2b3ad99ec001h9YJnVML6rNVzQ", parent, 1798310828529, 6394, 73, 0, 288, 6755},
			{"msg_2b3adbc3a001nYPha5od14iLm1", fork, 1798310837312, 528, 3, 0, 6464, 6995},
			{"msg_2b3adc11b001z61rUyY3KAJK9Q", parent, 1798310840675, 695, 173, 0, 6628, 7496},
			{"msg_2b3adce9e001oqIyU0iulW93Jj", parent, 1798310842019, 352, 3, 0, 6230, 6585},
		}, calls: []liveCall{
			{"msg_2b3ad93cc001EjH685GoF5A2Q0", "opencode|part|msg_2b3ad93cc001EjH685GoF5A2Q0|call_5wv3dgu3", "subagent"},
		}},
	})
}

// 2.6.7 copies the 1.19.6 messages into its own tables and leaves the 1.x
// tables in the file. Each message must count once, also the 1.x compaction
// answer that 2.6.7 does not copy.
func TestLiveUpgrade1196To267CountsOnce(t *testing.T) {
	const session = "ses_d4c4e43d9ffenn4s2DmmZepy8p"
	src, cp := replayLive(t, "testdata/live-upgrade-1.19.6-2.6.7.sql", []liveStage{
		{marker: "1.19.6: two prompts and a compaction", usage: []liveUsage{
			{"msg_2b3b1be90001k23SNVRs3dBMrn", session, 1798311100048, 5565, 117, 0, 1920, 7602},
			{"msg_2b3b1c484001f0LXKgRjZ3W2J8", session, 1798311101572, 302, 3, 0, 7424, 7729},
			{"msg_2b3b1ccc10011pzLnmALXLhyCX", session, 1798311103681, 60, 29, 0, 7680, 7769},
			{"msg_2b3b1e0b8001X2ZSVrQp36alwu", session, 1798311108793, 725, 254, 0, 0, 979},
		}, calls: []liveCall{
			{"msg_2b3b1be90001k23SNVRs3dBMrn", "opencode|part|prt_2b3b1c40f001VvH9VO3LbuLASn", readCall},
		}},
		{marker: "2.6.7: migration and one prompt", usage: []liveUsage{
			{"msg_2b3b1f51d001ymR27U0sGvHwvB", session, 1798311114018, 3984, 116, 0, 2688, 6788},
			{"msg_2b3b1f8cf001nGqy2VfYwoIhqy", session, 1798311114964, 238, 5, 0, 6656, 6899},
		}, calls: []liveCall{
			{"msg_2b3b1f51d001ymR27U0sGvHwvB", "opencode|part|msg_2b3b1f51d001ymR27U0sGvHwvB|call_7mxcd9re", readCall},
		}},
	})

	// A checkpoint from before 2.x support covers the same files and all 1.x
	// rows. Its file gate must not hide the 2.x rows.
	var state dbState
	if err := json.Unmarshal([]byte(cp.State), &state); err != nil || state.Files == nil {
		t.Fatalf("checkpoint state = %+v, %v", state, err)
	}
	state.V2 = nil
	old, _ := json.Marshal(state)
	before := *cp
	before.State = string(old)
	obs := incremental(t, src, &before)
	if len(obs.Events) != 2 || obs.Events[0].TotalTokens != 6788 || obs.Events[1].TotalTokens != 6899 || len(obs.Activity) != 1 {
		t.Fatalf("old checkpoint hides 2.x usage: %+v", obs)
	}
}

// 2.0.0 keeps the parts inside the message row and has no session_part table.
func TestLiveWriter200InlineParts(t *testing.T) {
	const session = "ses_d4c50eee8ffey3xs68pCE8jDNq"
	replayLive(t, "testdata/live-2.0.0.sql", []liveStage{
		{usage: []liveUsage{
			{"msg_2b3af13f6001NLR2PsSdcBsOhP", session, 1798310926060, 6539, 116, 0, 0, 6655},
			{"msg_2b3af177a0011wbtWmJ0iFdVcO", session, 1798310926955, 6761, 8, 0, 0, 6769},
		}, calls: []liveCall{
			{"msg_2b3af13f6001NLR2PsSdcBsOhP", "opencode|part|msg_2b3af13f6001NLR2PsSdcBsOhP|call_s8y5hb49", readCall},
		}},
	})
}
