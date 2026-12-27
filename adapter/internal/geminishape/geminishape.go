// Package geminishape parses the Gemini CLI telemetry shape. Records of one turn are
// CUMULATIVE: each repeats the id with grown totals, and the largest one is final.
package geminishape

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// maxLineBytes bounds one JSONL line. A longer one aborts the scan.
const maxLineBytes = 8 << 20

// Shape is the identity that one adapter stamps on every snapshot.
type Shape struct{ Tool, Provider, Project string }

// FileResult is the outcome of parsing one telemetry file.
type FileResult struct {
	Snapshots []model.AggregateSnapshot
	Skipped   int   // values that are not JSON, which a second read cannot repair
	ScanErr   error // the scan stopped inside the file: the caller MUST NOT advance its checkpoint
}

// ReadFile opens path and parses it with Read.
func (s Shape) ReadFile(path string, now time.Time) (FileResult, error) {
	f, err := os.Open(path) // read-only
	if err != nil {
		return FileResult{}, err
	}
	defer f.Close()
	return s.Read(f, path, now)
}

// Read returns one snapshot per record id, in first-seen order. A .jsonl path holds one
// value per line, any other path one value. now is the time of a record without a
// usable timestamp. The error is fatal only.
func (s Shape) Read(r io.Reader, path string, now time.Time) (res FileResult, err error) {
	var d decoder
	var order []string
	best := make(map[string]rawRecord)
	fold := func(data []byte) {
		d.recs = d.recs[:0]
		if !d.value(data) {
			res.Skipped++
		}
		for _, r := range d.recs {
			cur, seen := best[r.ID]
			if !seen {
				order = append(order, r.ID)
			}
			if !seen || r.total() >= cur.total() {
				best[r.ID] = r
			}
		}
	}
	if strings.EqualFold(filepath.Ext(path), ".jsonl") {
		lines := tail.New(r, 0, maxLineBytes)
		defer lines.Close()
		for lines.Next(context.Background()) && !lines.Long {
			if len(lines.Raw) > 0 {
				fold(lines.Raw)
			}
		}
		if res.ScanErr = lines.Err(); lines.Long {
			res.ScanErr = bufio.ErrTooLong
		}
	} else {
		data, err := io.ReadAll(r)
		if err != nil {
			return res, err
		}
		fold(data)
	}
	for _, id := range order {
		if snap, ok := s.toSnapshot(best[id], path, now); ok {
			res.Snapshots = append(res.Snapshots, snap)
		}
	}
	return res, nil
}

// HasUsageExt reports whether a path ends in .json or .jsonl.
func HasUsageExt(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".json") || strings.EqualFold(filepath.Ext(path), ".jsonl")
}

type tokenBlock struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

// rawRecord is one telemetry record. It is also the ALLOW-LIST that is stored in
// AggregateSnapshot.Raw, so no prompt or response text can reach the ledger.
type rawRecord struct {
	ID        string     `json:"id"`
	Model     string     `json:"model"`
	Type      string     `json:"type"`
	SessionID string     `json:"sessionId"`
	Timestamp string     `json:"timestamp"`
	Tokens    tokenBlock `json:"tokens"`
}

// total is the total of the provider, raised to the components that the snapshot stores.
func (r rawRecord) total() int64 {
	t := r.Tokens
	return max(t.Total, adapter.NonNeg(t.Input)+adapter.NonNeg(t.Tool)+adapter.NonNeg(t.Output)+adapter.NonNeg(t.Thoughts))
}

// decoder collects the records of one JSON value. Its memory is used again.
type decoder struct {
	recs             []rawRecord
	top, sub, tokens jscan.Object
}

func decodeValue(b []byte) ([]rawRecord, bool) { d := decoder{}; ok := d.value(b); return d.recs, ok }

// value reads an object or an array and reports false for anything else. A damaged object is
// not reported: it holds no record.
func (d *decoder) value(data []byte) bool {
	data = bytes.TrimLeft(data, " \t\r\n")
	switch {
	case len(data) > 0 && data[0] == '{':
		d.object(data)
		return true
	case len(data) > 0 && data[0] == '[' && jscan.Valid(data):
		for item := range jscan.Value(data).Items() {
			d.value(item)
		}
		return true
	}
	return false
}

// object reads the content of a $set envelope, the messages of a conversation with
// its own summary, or the object as one record.
func (d *decoder) object(data []byte) {
	if !d.top.Parse(data) || d.value(d.top.Get("$set")) {
		return
	}
	start := len(d.recs)
	for item := range d.top.Get("messages").Items() {
		isObject := d.sub.Parse(item)
		r, ok := d.record(&d.sub)
		if !ok || !isObject && !item.Null() {
			d.recs = d.recs[:start] // one unusable message leaves only the object itself
			break
		}
		d.recs = append(d.recs, r)
	}
	if r, ok := d.record(&d.top); ok && (len(d.recs) == start || r.Tokens != tokenBlock{}) {
		d.recs = append(d.recs, r)
	}
}

// record reports false when a field has a wrong type.
func (d *decoder) record(o *jscan.Object) (rawRecord, bool) {
	t := &d.tokens
	o.Obj("tokens", t)
	r := rawRecord{o.Str("id"), o.Str("model"), o.Str("type"), o.Str("sessionId"), o.Str("timestamp"),
		tokenBlock{t.Int("input"), t.Int("output"), t.Int("cached"), t.Int("thoughts"), t.Int("tool"), t.Int("total")}}
	return r, o.Bad+t.Bad == ""
}

// toSnapshot reports false for a record without usage. cached is a part of input.
func (s Shape) toSnapshot(r rawRecord, path string, now time.Time) (model.AggregateSnapshot, bool) {
	raw, _ := json.Marshal(r)
	t, cached := r.Tokens, adapter.NonNeg(r.Tokens.Cached)
	return model.AggregateSnapshot{
		Tool: s.Tool, Key: path + "|" + cmp.Or(strings.TrimSpace(r.ID), "turn"), Model: strings.TrimSpace(r.Model),
		Provider: s.Provider, SessionID: cmp.Or(strings.TrimSpace(r.SessionID), adapter.FileStem(path)), Project: s.Project,
		ObservedTime: cmp.Or(parseTime(r.Timestamp), now), SourcePath: path, Raw: string(raw),
		InputTokens: max(adapter.NonNeg(t.Input)+adapter.NonNeg(t.Tool)-cached, 0), OutputTokens: adapter.NonNeg(t.Output),
		CacheReadTokens: cached, ReasoningTokens: adapter.NonNeg(t.Thoughts), TotalTokens: r.total(),
	}, cached+r.total() > 0
}

var parseTime = jscan.ParseTime
