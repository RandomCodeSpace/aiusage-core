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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const (
	brainDir       = "brain"
	generatedDir   = ".system_generated"
	logsDir        = "logs"
	chunksDir      = "chunks"
	transcriptFile = "transcript_full.jsonl"
)

type transcriptRecord struct {
	StepIndex       int64  `json:"step_index"`
	CreatedAt       string `json:"created_at"`
	Model           string `json:"model"`
	ResponseID      string `json:"response_id"`
	InputTokens     int64  `json:"input_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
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

func collectTranscript(src adapter.Source, conversation string, size, mtimeNS int64) (adapter.Observation, error) {
	events, skipped, err := readTranscript(src.Path, conversation, time.Unix(0, mtimeNS).UTC())
	obs := adapter.Observation{Events: events}
	if err != nil {
		return obs, fmt.Errorf("agy: partial read of %s: %w", src.Path, err)
	}
	obs.Checkpoint = &model.SourceCheckpoint{
		Tool: model.ToolAgy, SourcePath: src.Path, Size: size, MTimeNS: mtimeNS,
	}
	if skipped > 0 {
		return obs, fmt.Errorf("agy: skipped %d unparseable record(s) in %s", skipped, src.Path)
	}
	return obs, nil
}

func readTranscript(path, conversation string, fallback time.Time) (events []model.UsageEvent, skipped int, err error) {
	f, err := os.Open(path) // O_RDONLY
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), maxStreamRecordBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec transcriptRecord
		if json.Unmarshal(line, &rec) != nil || rec.InputTokens < 0 || rec.CacheReadTokens < 0 || rec.OutputTokens < 0 {
			skipped++
			continue
		}
		total := rec.InputTokens + rec.CacheReadTokens + rec.OutputTokens
		if strings.TrimSpace(rec.ResponseID) == "" || total == 0 {
			continue
		}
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
			TotalTokens:     total,
			RequestID:       rec.ResponseID,
			SourcePath:      path,
			DedupKey:        model.ToolAgy + "|" + rec.ResponseID,
			Kind:            model.KindUsage,
			Raw:             string(raw),
		})
	}
	return events, skipped, scanner.Err()
}

// transcriptReports reports whether the transcript of a conversation in root
// already yields usage. A captured stream of the same conversation repeats those
// calls, so it must then stay silent.
func transcriptReports(root, conversation string) (bool, error) {
	if root == "" || conversation != filepath.Base(conversation) {
		return false, nil
	}
	events, _, err := readTranscript(transcriptPath(root, conversation), conversation, time.Time{})
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return len(events) > 0, err
}
