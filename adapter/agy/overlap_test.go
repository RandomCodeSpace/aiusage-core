package agy

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/collect"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// One conversation of two calls, 10 and 25 tokens. The stream repeats both.
const (
	overlapCallA = `{"type":"PLANNER_RESPONSE","step_index":1,"model":"m","input_tokens":10,"response_id":"a"}` + "\n"
	overlapCallB = `{"type":"PLANNER_RESPONSE","step_index":4,"model":"m","input_tokens":20,"cache_read_tokens":5,"response_id":"b"}` + "\n"

	overlapFirstTurn = `{"event":"init","conversation_id":"c","init":{"model":"m"}}` + "\n" +
		`{"event":"step_update","step_update":{"conversation_id":"c","step_index":1}}` + "\n" +
		`{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","num_turns":1,"usage":{"input_tokens":10,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":10}}}` + "\n"
	overlapStream = overlapFirstTurn +
		`{"event":"step_update","step_update":{"conversation_id":"c","step_index":4}}` + "\n" +
		`{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","num_turns":2,"usage":{"input_tokens":30,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":5,"total_tokens":30}}}` + "\n"
)

// overlapHome is a home directory with the default roots and a real ledger.
type overlapHome struct {
	t          *testing.T
	home, root string
}

func newOverlapHome(t *testing.T) overlapHome {
	// Every release stores resolved paths. The temporary folder of a Mac is behind
	// a symbolic link.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return overlapHome{t: t, home: home, root: filepath.Join(home, ".gemini", "antigravity-cli")}
}

func (h overlapHome) open() *store.Ledger {
	h.t.Helper()
	db, err := store.Open(filepath.Join(h.home, "ledger.db"))
	if err != nil {
		h.t.Fatal(err)
	}
	return db
}

// want runs one collection pass on the reopened ledger and checks its total.
func (h overlapHome) want(total int64, wantErrors int) {
	h.t.Helper()
	db := h.open()
	defer db.Close()
	stats, err := collect.RunOnce(h.t.Context(), adapter.NewRegistry(New()), db, adapter.DiscoverConfig{Home: h.home})
	if err != nil || len(stats.Errors) != wantErrors {
		h.t.Fatalf("pass = %v, errors %v, want %d errors", err, stats.Errors, wantErrors)
	}
	sum, err := db.Summarize(h.t.Context(), store.Filter{})
	if err != nil {
		h.t.Fatal(err)
	}
	if sum.Totals.Total != total {
		h.t.Fatalf("ledger total = %d, want %d", sum.Totals.Total, total)
	}
}

// storedByOldRelease puts the state into the ledger that a release without
// transcript support leaves: a checkpoint without State for each file, and the
// snapshot of a stream with the cache reads taken out of the input.
func (h overlapHome) storedByOldRelease(path string, snapshot *model.AggregateSnapshot) {
	h.t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		h.t.Fatal(err)
	}
	db := h.open()
	defer db.Close()
	cp := &model.SourceCheckpoint{Tool: model.ToolAgy, SourcePath: path, Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano()}
	if snapshot == nil {
		_, err = db.ApplyEvents(h.t.Context(), nil, cp)
	} else {
		s := *snapshot
		s.Tool, s.Key, s.SessionID, s.Model, s.Project, s.SourcePath = model.ToolAgy, "c", "c", "m", metaProject, path
		_, err = db.ApplySnapshot(h.t.Context(), []model.UsageEvent{{
			Tool: s.Tool, Model: s.Model, SessionID: s.SessionID, EventTime: time.Now(), Kind: model.KindUsage,
			InputTokens: s.InputTokens, CacheReadTokens: s.CacheReadTokens, TotalTokens: s.TotalTokens, DedupKey: "agg|agy|c|1",
		}}, s, cp)
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

func TestStreamAndTranscriptInDifferentRootsCountOnce(t *testing.T) {
	h := newOverlapHome(t)
	writeTranscript(t, h.root, "c", overlapCallA+overlapCallB)
	writeFile(t, filepath.Join(h.home, ".antigravitycli"), "capture.jsonl", overlapStream)
	h.want(35, 0)
	h.want(35, 0)
}

// TestCaptureAddedAfterTheTranscriptCountsOnce is the normal order. The CLI
// writes the transcript record before it prints the result.
func TestCaptureAddedAfterTheTranscriptCountsOnce(t *testing.T) {
	h := newOverlapHome(t)
	writeTranscript(t, h.root, "c", overlapCallA)
	h.want(10, 0)
	writeFile(t, h.root, "capture.jsonl", overlapFirstTurn)
	h.want(10, 0)
	writeTranscript(t, h.root, "c", overlapCallA+overlapCallB)
	h.want(35, 0)
	writeFile(t, h.root, "capture.jsonl", overlapStream)
	h.want(35, 0)
}

// TestStreamSuppliesCallsWithoutResponseID: a conversation from before 1.6.4 goes
// on with 1.6.4. The stream adds only the calls that the transcript cannot count,
// in every order of the two files.
func TestStreamSuppliesCallsWithoutResponseID(t *testing.T) {
	oldCall := strings.Replace(overlapCallA, `,"response_id":"a"`, "", 1)
	t.Run("together", func(t *testing.T) {
		h := newOverlapHome(t)
		writeTranscript(t, h.root, "c", oldCall+overlapCallB)
		writeFile(t, h.root, "capture.jsonl", overlapStream)
		h.want(35, 0)
		h.want(35, 0)
	})
	t.Run("turn by turn", func(t *testing.T) {
		h := newOverlapHome(t)
		writeTranscript(t, h.root, "c", oldCall)
		writeFile(t, h.root, "capture.jsonl", overlapFirstTurn)
		h.want(10, 0)
		// The transcript is one call ahead of the stream result.
		writeTranscript(t, h.root, "c", oldCall+overlapCallB)
		writeFile(t, h.root, "capture.jsonl", overlapFirstTurn+"\n")
		h.want(35, 0)
		writeFile(t, h.root, "capture.jsonl", overlapStream)
		h.want(35, 0)
	})
	t.Run("capture last", func(t *testing.T) {
		h := newOverlapHome(t)
		writeTranscript(t, h.root, "c", oldCall+overlapCallB)
		h.want(25, 0)
		writeFile(t, h.root, "capture.jsonl", overlapStream)
		h.want(35, 0)
	})
}

// TestOversizedTranscriptRecordHidesNothingElse: the record behind a line above
// the limit still counts, and the stream stays readable.
func TestOversizedTranscriptRecordHidesNothingElse(t *testing.T) {
	h := newOverlapHome(t)
	huge := strings.Repeat("x", maxStreamRecordBytes+1) + "\n"
	writeTranscript(t, h.root, "c", overlapCallA+huge+overlapCallB)
	writeFile(t, h.root, "capture.jsonl", overlapStream)
	h.want(35, 1)
	h.want(35, 0) // the damaged record is reported once

	// The oversized record is itself a call: the stream supplies its usage.
	h = newOverlapHome(t)
	huge = strings.Replace(overlapCallA, `"model":"m"`, `"model":"m","content":"`+strings.Repeat("x", maxStreamRecordBytes)+`"`, 1)
	writeTranscript(t, h.root, "c", huge+overlapCallB)
	writeFile(t, h.root, "capture.jsonl", overlapStream)
	h.want(35, 1)
}

// TestTranscriptPipeDoesNotBlockTheStream: the stream reader builds the
// transcript path itself, so it must refuse a named pipe itself.
func TestTranscriptPipeDoesNotBlockTheStream(t *testing.T) {
	h := newOverlapHome(t)
	writeFile(t, h.root, "capture.jsonl", overlapStream)
	pipe := transcriptPath(h.root, "c")
	if err := os.MkdirAll(filepath.Dir(pipe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("named pipes unsupported: %v", err)
	}
	watchdog := time.AfterFunc(10*time.Second, func() { panic("the stream reader waits on a named pipe") })
	defer watchdog.Stop()
	h.want(35, 0)
}

// TestUpgradeReadsFinishedTranscripts: an older release left a checkpoint on a
// transcript that it could not read. The file never changes again.
func TestUpgradeReadsFinishedTranscripts(t *testing.T) {
	h := newOverlapHome(t)
	h.storedByOldRelease(writeTranscript(t, h.root, "c", overlapCallA+overlapCallB), nil)
	h.want(35, 0)
	h.want(35, 0)
}

// TestUpgradeKeepsAStoredStream: an older release stored the stream and passed
// over the transcript. The stream keeps the conversation, and it gets the 5 cache
// reads back that the older release left out of the total.
func TestUpgradeKeepsAStoredStream(t *testing.T) {
	h := newOverlapHome(t)
	h.storedByOldRelease(writeTranscript(t, h.root, "c", overlapCallA+overlapCallB), nil)
	h.storedByOldRelease(writeFile(t, h.root, "capture.jsonl", overlapStream),
		&model.AggregateSnapshot{InputTokens: 25, CacheReadTokens: 5, TotalTokens: 30})
	h.want(35, 0)
	writeTranscript(t, h.root, "c", overlapCallA+overlapCallB+"\n")
	writeFile(t, h.root, "capture.jsonl", overlapStream+"\n")
	h.want(35, 0)
}

// TestUpgradeCountsAStreamThatWasRefused: the older release refused a result with
// more cache reads than input and stored nothing, so the transcript counts.
func TestUpgradeCountsAStreamThatWasRefused(t *testing.T) {
	h := newOverlapHome(t)
	call := strings.Replace(overlapCallB, `"cache_read_tokens":5`, `"cache_read_tokens":50`, 1)
	h.storedByOldRelease(writeTranscript(t, h.root, "c", call), nil)
	writeFile(t, h.root, "capture.jsonl", `{"event":"init","conversation_id":"c","init":{"model":"m"}}
{"event":"result","result":{"conversation_id":"c","status":"SUCCESS","num_turns":1,"usage":{"input_tokens":20,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":50,"total_tokens":20}}}
`)
	h.want(70, 0)
}
