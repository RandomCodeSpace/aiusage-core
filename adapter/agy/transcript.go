package agy

// Usage from <root>/brain/<conversation id>/.system_generated/logs/transcript_full.jsonl.
//
// The CLI writes this file for every conversation, interactive ones included.
// Each model call is one PLANNER_RESPONSE record. Later versions add the model
// and the token counters of the call, and 1.6.4 adds response_id.
//
// ONLY RECORDS WITH A response_id COUNT. /fork, forked subagents and swarm
// workers copy the parent's records into a new conversation, so a key from the
// conversation and the step would count a copied call again. The response id
// stays the same in every copy.
//
// The records carry no thinking counter. Thinking is already inside
// output_tokens, so the totals are complete and only the subdivision is absent.
//
// PRIVACY: the same records hold prompts, replies and thinking text. The decoder
// has no field for them.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/geminishape"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	brainDir       = "brain"
	generatedDir   = ".system_generated"
	logsDir        = "logs"
	chunksDir      = "chunks"
	transcriptFile = "transcript_full.jsonl"

	typePlannerResponse = "PLANNER_RESPONSE"
)

type transcriptRecord struct {
	Type            string `json:"type"`
	StepIndex       int64  `json:"step_index"`
	CreatedAt       string `json:"created_at"`
	Model           string `json:"model"`
	ResponseID      string `json:"response_id"`
	InputTokens     int64  `json:"input_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
}

func (r transcriptRecord) total() int64 {
	return r.InputTokens + r.CacheReadTokens + r.OutputTokens
}

// transcript is the countable content of one transcript file.
type transcript struct {
	calls   []transcriptRecord // records with a response id and usage
	skipped int                // damaged or oversized records
	// complete is false when a call can be missing from calls: its record has no
	// response id, or it is damaged.
	complete bool
}

func transcriptPath(root, conversation string) string {
	return filepath.Join(root, brainDir, conversation, generatedDir, logsDir, transcriptFile)
}

// transcriptConversation returns the conversation id of a transcript path, or ""
// when path is not a transcript.
func transcriptConversation(path string) string {
	conversation := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	if path != transcriptPath(filepath.Dir(filepath.Dir(conversation)), filepath.Base(conversation)) {
		return ""
	}
	return filepath.Base(conversation)
}

// isTranscriptChunks reports the directory that holds the transcripts again, cut
// into files of 100 KiB without regard to line ends.
func isTranscriptChunks(dir string) bool {
	logs := filepath.Dir(dir)
	return filepath.Base(dir) == chunksDir && filepath.Base(logs) == logsDir &&
		filepath.Base(filepath.Dir(logs)) == generatedDir
}

// collectTranscript reads one transcript. readByOld says that the checkpoint
// comes from an adapter that found no usage in transcripts.
func collectTranscript(ctx context.Context, src adapter.Source, conversation string, size, mtimeNS int64, state sourceState, readByOld bool) (adapter.Observation, error) {
	tr, err := readTranscript(src.Path)
	if err != nil {
		// No checkpoint and no partial events: the next cycle reads it again.
		return adapter.Observation{}, fmt.Errorf("agy: read %s: %w", src.Path, err)
	}
	if readByOld && len(tr.calls) > 0 {
		state.Silent = storedFromStream(ctx, sourceRoots(src), conversation)
	}
	obs := adapter.Observation{Checkpoint: checkpoint(src, size, mtimeNS, state)}
	if !state.Silent {
		obs.Events = transcriptEvents(tr.calls, src.Path, conversation, time.Unix(0, mtimeNS).UTC())
	}
	if tr.skipped > 0 {
		return obs, fmt.Errorf("agy: skipped %d unparseable record(s) in %s", tr.skipped, src.Path)
	}
	return obs, nil
}

func transcriptEvents(calls []transcriptRecord, path, conversation string, fallback time.Time) []model.UsageEvent {
	events := make([]model.UsageEvent, 0, len(calls))
	for _, rec := range calls {
		at, err := time.Parse(time.RFC3339Nano, rec.CreatedAt)
		if err != nil {
			at = fallback
		}
		raw, _ := json.Marshal(rec)
		events = append(events, model.UsageEvent{
			Tool:            model.ToolAgy,
			Model:           rec.Model,
			Provider:        model.ProviderGoogle,
			SessionID:       conversation,
			Project:         metaProject,
			EventTime:       at.UTC(),
			InputTokens:     rec.InputTokens,
			OutputTokens:    rec.OutputTokens,
			CacheReadTokens: rec.CacheReadTokens,
			TotalTokens:     rec.total(),
			RequestID:       rec.ResponseID,
			SourcePath:      path,
			DedupKey:        model.ToolAgy + "|" + rec.ResponseID,
			Kind:            model.KindUsage,
			Raw:             string(raw),
		})
	}
	return events
}

func readTranscript(path string) (transcript, error) {
	// The stream reader builds this path itself, so discovery has not checked it.
	// A named pipe would block the open.
	fi, err := os.Stat(path)
	if err != nil {
		return transcript{}, err
	}
	if !fi.Mode().IsRegular() {
		return transcript{}, fmt.Errorf("not a regular file: %w", os.ErrNotExist)
	}
	f, err := os.Open(path) // O_RDONLY
	if err != nil {
		return transcript{}, err
	}
	defer f.Close()

	out := transcript{complete: true}
	r := bufio.NewReaderSize(f, 64<<10)
	var line []byte
	for {
		var tooLong bool
		var readErr error
		line, tooLong, readErr = readLine(r, line)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return transcript{}, readErr
		}
		if tooLong {
			out.skipped++
			out.complete = false
		} else if body := bytes.TrimSpace(line); len(body) > 0 {
			out.add(body)
		}
		if readErr != nil {
			return out, nil
		}
	}
}

func (t *transcript) add(line []byte) {
	var rec transcriptRecord
	if json.Unmarshal(line, &rec) != nil || rec.InputTokens < 0 || rec.CacheReadTokens < 0 || rec.OutputTokens < 0 {
		t.skipped++
		t.complete = false
		return
	}
	switch {
	case strings.TrimSpace(rec.ResponseID) == "":
		if rec.Type == typePlannerResponse || rec.total() > 0 {
			t.complete = false
		}
	case rec.total() > 0:
		t.calls = append(t.calls, rec)
	}
}

// readLine returns the next line in buf. It reads a line above the record limit
// to its end and drops it, so the records behind it stay readable.
func readLine(r *bufio.Reader, buf []byte) (line []byte, tooLong bool, err error) {
	line = buf[:0]
	for {
		part, err := r.ReadSlice('\n')
		if tooLong = tooLong || len(line)+len(part) > maxStreamRecordBytes; !tooLong {
			line = append(line, part...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, tooLong, err
		}
	}
}

// subtractTranscripts removes from a cumulative stream snapshot the calls that
// the transcripts of the conversation report themselves, up to the last step of
// the stream result. What remains is the usage of calls without a response id.
// That remainder does not change while the conversation grows, so the ledger
// never sees the counter fall. ok is false when nothing remains.
func subtractTranscripts(s model.AggregateSnapshot, roots []string, lastStep int64) (rest model.AggregateSnapshot, ok bool, err error) {
	seen := make(map[string]bool)
	complete := false
	for _, root := range roots {
		if s.SessionID != filepath.Base(s.SessionID) {
			break // not a directory name, so no transcript can exist
		}
		tr, err := readTranscript(transcriptPath(root, s.SessionID))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return s, false, err
		}
		complete = complete || tr.complete
		for _, call := range tr.calls {
			if call.StepIndex > lastStep || seen[call.ResponseID] {
				continue
			}
			seen[call.ResponseID] = true
			s.InputTokens -= call.InputTokens
			s.CacheReadTokens -= call.CacheReadTokens
			s.OutputTokens -= call.OutputTokens
		}
	}
	if len(seen) == 0 {
		return s, true, nil
	}
	if complete {
		return s, false, nil
	}
	s.InputTokens = max(s.InputTokens, 0)
	s.CacheReadTokens = max(s.CacheReadTokens, 0)
	s.OutputTokens = max(s.OutputTokens, 0)
	s.ReasoningTokens = min(s.ReasoningTokens, s.OutputTokens)
	s.TotalTokens = s.InputTokens + s.CacheReadTokens + s.OutputTokens
	return s, s.TotalTokens > 0, nil
}

// storedFromStream reports whether an adapter that read streams only can have
// stored a part of this conversation. That adapter refused each result with more
// cache reads than input.
func storedFromStream(ctx context.Context, roots []string, conversation string) bool {
	found := false
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil || found {
				return filepath.SkipAll
			}
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path == filepath.Join(root, brainDir) {
					return filepath.SkipDir
				}
				return nil
			}
			if !geminishape.HasUsageExt(path) || !adapter.WalkEntryIsFile(d, path) {
				return nil
			}
			if stream, err := isStreamFile(path); err != nil || !stream {
				return nil
			}
			if res, err := readStreamFile(path, time.Time{}); err == nil {
				found = res.OldAccepted[conversation]
			}
			return nil
		})
	}
	return found
}
