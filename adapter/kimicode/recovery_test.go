package kimicode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// lineOf returns the index of the nth line that contains text, counted from 0.
func lineOf(t *testing.T, lines [][]byte, text string, nth int) int {
	t.Helper()
	for i, line := range lines {
		if bytes.Contains(line, []byte(text)) {
			if nth == 0 {
				return i
			}
			nth--
		}
	}
	t.Fatalf("fixture has no such line %q", text)
	return -1
}

func splitLines(body []byte) [][]byte {
	lines := bytes.SplitAfter(body, []byte("\n"))
	return lines[:len(lines)-1] // the fixtures end with a newline
}

// models lists the model of each event.
func models(events []model.UsageEvent) string {
	var out []string
	for _, e := range events {
		out = append(out, e.Model)
	}
	return strings.Join(out, ",")
}

// TestRewriteWhileWaitingIsReadAgain: the log is written again while a record waits
// for its model. The new log is shorter than the old one but reaches past the
// waiting record. It is no growth, so no record of it may be skipped.
func TestRewriteWhileWaitingIsReadAgain(t *testing.T) {
	ctx := context.Background()
	after := readFixture(t, "live-2.11.0/before.jsonl")
	lines := splitLines(after)
	usage := lines[lineOf(t, lines, recUsage, 0)]
	pad := func(size int) []byte {
		head, tail := `{"type":"context.append_message","agentId":"main","message":"`, "\"}\n"
		return []byte(head + strings.Repeat("x", size-len(head)-len(tail)) + tail)
	}
	// The waiting record starts inside the last line of the later log.
	body := append([]byte{}, lines[0]...)
	body = append(body, pad(len(after)-100-len(body))...)
	offset := len(body)
	body = append(append(body, usage...), pad(1000)...)
	if offset >= len(after) || len(body) <= len(after) || after[offset-1] == '\n' {
		t.Fatal("the logs do not have the sizes of this case")
	}

	src, ledger := formatSource(t, body), openLedger(t)
	first, err := (Adapter{}).CollectIncremental(ctx, src, nil)
	if err != nil || first.Checkpoint == nil || len(first.Events) != 0 {
		t.Fatalf("waiting log: events=%d, checkpoint=%t, error=%v", len(first.Events), first.Checkpoint != nil, err)
	}
	write(t, src.Path, after)
	obs, err := (Adapter{}).CollectIncremental(ctx, src, first.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	checkLive(t, obs.Events, live211Rows[:2], "s", "")
	applyLive(t, ledger, obs, 2)
	if first.Checkpoint.Size != int64(len(body)) || first.Checkpoint.Offset != int64(offset) {
		t.Fatalf("checkpoint = size %d offset %d, want %d and %d", first.Checkpoint.Size, first.Checkpoint.Offset, len(body), offset)
	}
}

// TestMovedOffsetIsReadAgain: version 2.6 and later writes an older log again and
// adds a field to its first line. The stored offset is then inside a line.
func TestMovedOffsetIsReadAgain(t *testing.T) {
	ctx := context.Background()
	body := readFixture(t, "live-2.5.3.jsonl")
	lines := splitLines(body)
	cut := len(bytes.Join(lines[:lineOf(t, lines, `"config.update"`, 0)], nil))
	src, ledger := formatSource(t, body[:cut]), openLedger(t)
	first, err := (Adapter{}).CollectIncremental(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	applyLive(t, ledger, first, 2)
	write(t, src.Path, bytes.Replace(body, []byte("}\n"), []byte(`,"min_protocol_version":"1.5"}`+"\n"), 1))
	second, err := (Adapter{}).CollectIncremental(ctx, src, first.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	applyLive(t, ledger, second, 1)
	if got := models(second.Events); got != liveFlash+","+liveFlash+","+liveGLM {
		t.Fatalf("models = %s", got)
	}
}

// TestOldCheckpointIsReadOnceMore starts from the checkpoints of the adapter before
// the 2.x support. They name neither the aliases nor the open request.
func TestOldCheckpointIsReadOnceMore(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, fixture string
		until         string // the old checkpoint ends after this line
		nth           int
		state         string
		stored        int // rows that the old adapter stored
		models        string
	}{
		{
			name: "compaction after the upgrade", fixture: "live-2.11.0/compacted.jsonl", until: "prompt.completed", nth: 1,
			state:  `{"protocol_version":"1.5"}`,
			stored: 3, models: strings.Join([]string{liveFlash, liveFlash, liveGLM, liveFlash, liveFlash}, ","),
		},
		{
			name: "usage after a request that was read", fixture: "live-2.5.3.jsonl", until: recRequest, nth: 1,
			state:  `{"model":"` + liveFlash + `","alias":"local/flash","requestKey":"1798310933613|\"0.2\"","protocol_version":"1.5"}`,
			stored: 1, models: strings.Join([]string{liveFlash, liveFlash, liveGLM}, ","),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := readFixture(t, tc.fixture)
			lines := splitLines(body)
			cut := bytes.Join(lines[:lineOf(t, lines, tc.until, tc.nth)+1], nil)
			src, ledger := formatSource(t, cut), openLedger(t)
			fi, err := os.Stat(src.Path)
			if err != nil {
				t.Fatal(err)
			}
			cp := &model.SourceCheckpoint{
				Tool: model.ToolKimiCode, SourcePath: src.Path, State: tc.state,
				Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano(), Offset: fi.Size(),
			}
			// An unchanged file has no usage that the old adapter did not store: it
			// gave no checkpoint for a log that it could not read completely.
			idle, err := (Adapter{}).CollectIncremental(ctx, src, cp)
			if err != nil || len(idle.Events) != 0 || idle.Checkpoint != nil {
				t.Fatalf("unchanged read: events=%d, checkpoint=%t, error=%v", len(idle.Events), idle.Checkpoint != nil, err)
			}
			full, err := (Adapter{}).Collect(ctx, formatSource(t, body))
			if err != nil {
				t.Fatal(err)
			}
			old := append([]model.UsageEvent{}, full.Events[:tc.stored]...)
			for i := range old {
				old[i].Model = "" // the old adapter did not know it
			}
			applyLive(t, ledger, adapter.Observation{Events: old}, tc.stored)

			write(t, src.Path, body)
			obs, err := (Adapter{}).CollectIncremental(ctx, src, cp)
			if err != nil || obs.Checkpoint == nil {
				t.Fatalf("checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
			}
			if got := models(obs.Events); got != tc.models {
				t.Fatalf("models = %s, want %s", got, tc.models)
			}
			applyLive(t, ledger, obs, len(full.Events)-tc.stored)
			again, err := (Adapter{}).CollectIncremental(ctx, src, obs.Checkpoint)
			if err != nil || len(again.Events) != 0 || again.Checkpoint != nil {
				t.Fatalf("second read: events=%d, checkpoint=%t, error=%v", len(again.Events), again.Checkpoint != nil, err)
			}
		})
	}
}

// TestStepEndNamesOnlyItsOwnStep: the model changes between two steps, and the end
// of the first step is not usable. The end of the second step must not name the
// model of the first one, and a later compaction must not get it by its alias.
func TestStepEndNamesOnlyItsOwnStep(t *testing.T) {
	ctx := context.Background()
	lines := splitLines(readFixture(t, "live-2.11.0/compacted.jsonl"))
	replace := func(line int, old, value string) {
		t.Helper()
		if !bytes.Contains(lines[line], []byte(old)) {
			t.Fatalf("line %d has no %s", line, old)
		}
		i := bytes.LastIndex(lines[line], []byte(old)) // the last model of turn.ended is step 2
		lines[line] = append(append(append([]byte{}, lines[line][:i]...), value...), lines[line][i+len(old):]...)
	}
	end1, end2 := lineOf(t, lines, `"step.end"`, 0), lineOf(t, lines, `"step.end"`, 1)
	ended := lineOf(t, lines, `"turn.ended"`, 0)
	replace(lineOf(t, lines, recUsage, 1), "local/flash", "local/glm")
	replace(end2, liveFlash, liveGLM)
	replace(ended, liveFlash, liveGLM)
	turn := lines[:ended+1]
	prompt := lines[lineOf(t, lines, `"turn.prompt"`, 2)]
	compaction := lines[lineOf(t, lines, `"usageScope":"session"`, 0)]
	damaged := func(line []byte) []byte { return append(append([]byte{}, line[:len(line)/2]...), '\n') }

	for _, tc := range []struct {
		name          string
		end           []byte   // the record in place of step.end of step 1
		rest          [][]byte // the records after step.end of step 2
		first, compat string   // model of step 1 and of the compaction
		fails         bool
	}{
		{"missing, turn.ended names it", nil, [][]byte{turn[ended], prompt, compaction}, liveFlash, liveFlash, false},
		{"damaged, turn.ended names it", damaged(turn[end1]), [][]byte{turn[ended], prompt, compaction}, liveFlash, liveFlash, true},
		{"missing, turn cut off", nil, [][]byte{prompt, compaction}, "", "", false},
		{"missing, next prompt damaged", nil, [][]byte{damaged(prompt), compaction}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			for i, line := range turn[:end2+1] {
				if i == end1 {
					line = tc.end
				}
				body = append(body, line...)
			}
			body = append(body, bytes.Join(tc.rest, nil)...)
			src := formatSource(t, body)
			old := time.Now().Add(-2 * pendingAge) // no more records can come
			if err := os.Chtimes(src.Path, old, old); err != nil {
				t.Fatal(err)
			}
			obs, err := (Adapter{}).Collect(ctx, src)
			if (err != nil) != tc.fails || errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint == nil {
				t.Fatalf("checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
			}
			if got, want := models(obs.Events), tc.first+","+liveGLM+","+tc.compat; got != want {
				t.Fatalf("models = %q, want %q", got, want)
			}
		})
	}
}

// TestLongRecordIsSkipped: a record above the memory limit costs only itself.
func TestLongRecordIsSkipped(t *testing.T) {
	defer func(limit int) { maxRecord = limit }(maxRecord)
	maxRecord = 4096
	lines := splitLines(readFixture(t, "live-2.11.0/before.jsonl"))
	at := lineOf(t, lines, recUsage, 0)
	long := []byte(`{"type":"context.append_message","message":"` + strings.Repeat("x", 3*maxRecord) + "\"}\n")
	body := append(bytes.Join(lines[:at], nil), long...)
	body = append(body, bytes.Join(lines[at:], nil)...)
	obs, err := (Adapter{}).Collect(context.Background(), formatSource(t, body))
	if err == nil || errors.Is(err, adapter.ErrSourceFormat) || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("error = %v, want a report of the long record", err)
	}
	checkLive(t, obs.Events, live211Rows[:2], "s", "")
	if obs.Checkpoint == nil || obs.Checkpoint.Offset != int64(len(body)) {
		t.Fatal("the long record held the checkpoint back")
	}
}

// TestCatalogPipeDoesNotBlock puts a named pipe at the path of the project catalog.
func TestCatalogPipeDoesNotBlock(t *testing.T) {
	clearEnv(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "sessions", "wd", "session_s", "agents", "main", "wire.jsonl"), readFixture(t, "live-2.11.0/before.jsonl"))
	for _, name := range []string{fileWorkspace, fileProjects} {
		if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan int, 1)
	go func() {
		srcs, _ := (Adapter{}).Discover(context.Background(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolKimiCode: root}})
		done <- len(srcs)
	}()
	select {
	case got := <-done:
		if got != 1 {
			t.Fatalf("sources = %d, want 1", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("discovery blocks on a named pipe")
	}
}

// TestUnchangedLogReleasesItsUsage: no record follows and the file does not change.
// Only time passes. The waiting usage is then stored once.
func TestUnchangedLogReleasesItsUsage(t *testing.T) {
	ctx := context.Background()
	lines := splitLines(readFixture(t, "live-2.11.0/before.jsonl"))
	src := formatSource(t, bytes.Join(lines[:lineOf(t, lines, recUsage, 0)+2], nil))
	first, err := (Adapter{}).Collect(ctx, src)
	if err != nil || len(first.Events) != 0 || first.Checkpoint == nil {
		t.Fatalf("fresh log: events=%d, checkpoint=%t, error=%v", len(first.Events), first.Checkpoint != nil, err)
	}
	cp := first.Checkpoint
	quiet, err := (Adapter{}).CollectIncremental(ctx, src, cp)
	if err != nil || len(quiet.Events) != 0 || quiet.Checkpoint != nil {
		t.Fatalf("early read: events=%d, checkpoint=%t, error=%v", len(quiet.Events), quiet.Checkpoint != nil, err)
	}
	old := time.Now().Add(-2 * pendingAge)
	if err := os.Chtimes(src.Path, old, old); err != nil {
		t.Fatal(err)
	}
	cp.MTimeNS = old.UnixNano()
	late, err := (Adapter{}).CollectIncremental(ctx, src, cp)
	if err != nil || late.Checkpoint == nil {
		t.Fatalf("late read: checkpoint=%t, error=%v", late.Checkpoint != nil, err)
	}
	want := live211Rows[0]
	want.model = ""
	checkLive(t, late.Events, []liveRow{want}, "s", "")
	again, err := (Adapter{}).CollectIncremental(ctx, src, late.Checkpoint)
	if err != nil || len(again.Events) != 0 || again.Checkpoint != nil {
		t.Fatalf("next read: events=%d, checkpoint=%t, error=%v", len(again.Events), again.Checkpoint != nil, err)
	}
}
