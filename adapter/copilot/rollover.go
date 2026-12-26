package copilot

// Rolled-over exports. With COPILOT_OTEL_FILE_EXPORTER_MAX_BYTES (CLI 1.0.122 and
// later) the CLI renames a full export to <stem>.<n>.<ext>, or <stem>.<n> without
// an extension. Archive 1 is the oldest, and the CLI never deletes an archive.
//
// A rollover can cut one span tree. The CLI writes a summary after the chat spans
// that it repeats, so those are in the same file or an earlier one. A name alone
// proves nothing, because otel-1.0.129.jsonl also looks like an archive. Another
// file is read only when a record of this file needs it.
//
// Limits:
//   - A row in the ledger never changes. When a pass stores a subagent call before
//     the CLI writes its parent spans, the call stays without its vendor cost. In
//     one file the next pass still adds the agent name. A rollover between the two
//     passes loses that too when the archive is read before the parents exist.
//   - When someone deletes an archive before any pass reads the file with the
//     summary of its calls, the summary counts, also if the ledger has the calls.

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
)

// stateRolledOver marks the checkpoint of an export whose summaries repeat calls
// in an archive. It keeps them out when the archive is deleted later.
const stateRolledOver = "rolled-over"

// rolloverActive returns the export file that path can be an archive of, and the
// archive number. The number is 0 when the name is not one of an archive.
func rolloverActive(path string) (string, uint64) {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	if n := rolloverNumber(ext); n > 0 {
		return stem, n
	}
	num := filepath.Ext(stem)
	return strings.TrimSuffix(stem, num) + ext, rolloverNumber(num)
}

func rolloverNumber(ext string) uint64 {
	n, err := strconv.ParseUint(strings.TrimPrefix(ext, "."), 10, 63)
	if err != nil {
		return 0
	}
	return n
}

// rolloverArchives lists the archives beside one export file, oldest first.
func rolloverArchives(active string) []string {
	entries, err := os.ReadDir(filepath.Dir(active))
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		p := filepath.Join(filepath.Dir(active), de.Name())
		if a, n := rolloverActive(p); n > 0 && a == filepath.Clean(active) && adapter.WalkEntryIsFile(de, p) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		_, x := rolloverActive(a)
		_, y := rolloverActive(b)
		return cmp.Compare(x, y)
	})
	return out
}

// earlierFiles lists the files of the same export that were full before path, the
// newest first.
func earlierFiles(path string) []string {
	out := rolloverArchives(path)
	if active, n := rolloverActive(path); n > 0 {
		for _, p := range rolloverArchives(active) {
			if _, m := rolloverActive(p); m < n {
				out = append(out, p)
			}
		}
	}
	slices.Reverse(out)
	return out
}

// laterFiles lists the files of the same export that the CLI wrote after path,
// the oldest first.
func laterFiles(path string) []string {
	active, n := rolloverActive(path)
	if n == 0 {
		return nil
	}
	var out []string
	for _, p := range rolloverArchives(active) {
		if _, m := rolloverActive(p); m > n {
			out = append(out, p)
		}
	}
	if p, ok := absFile(active); ok {
		out = append(out, p)
	}
	return out
}

// dropArchivedRepeats applies the suppression of filterEmitted across the earlier
// files of a rolled-over export. The directory is read after the export file, so
// a rollover between discovery and this read is seen.
func dropArchivedRepeats(cands []*candidate, path string) ([]*candidate, error) {
	if !slices.ContainsFunc(cands, isRepeat) {
		return cands, nil
	}
	for _, file := range earlierFiles(path) {
		records, err := readSibling(file)
		if err != nil {
			return nil, err
		}
		var earlier []*candidate
		for i, rec := range records {
			if c := toCandidate(rec, i, rec.ts, nil, nil); c != nil {
				earlier = append(earlier, c)
			}
		}
		filterEmitted(slices.Concat(earlier, cands))
		cands = slices.DeleteFunc(cands, func(c *candidate) bool { return !c.emit })
		if !slices.ContainsFunc(cands, isRepeat) {
			break
		}
	}
	return cands, nil
}

// isRepeat reports a record that gives way to a chat span of the same call.
func isRepeat(c *candidate) bool { return c.source != srcChatSpan }

// addSiblingSpans completes the parent chains of the chat spans in path from the
// other files of a rolled-over export. It returns the records of later files.
//
// The invoke_agent span always follows its chat spans. The execute_tool span
// above it can come after it, or before the chat spans when the subagent ran in
// the background. That span only gives the cost, so the search for it ends at the
// first file with spans but none of the same trace.
func addSiblingSpans(cands []*candidate, spans map[string]*otelRecord, path string) (later []*otelRecord, err error) {
	openTraces := func(link missingLink) map[string]bool {
		traces := make(map[string]bool)
		for _, c := range cands {
			if missingParent(c, spans) == link {
				traces[c.traceID] = true
			}
		}
		return traces
	}
	// search returns the files that it did not read.
	search := func(files []string, link missingLink) ([]string, []*otelRecord, error) {
		var read []*otelRecord
		for i, file := range files {
			traces := openTraces(link)
			if len(traces) == 0 {
				return files[i:], read, nil
			}
			records, err := readSibling(file)
			if err != nil {
				return nil, nil, err
			}
			read = append(read, records...)
			idx := spanIndex(records)
			sameTrace := false
			for id, rec := range idx {
				if spans[id] == nil {
					spans[id] = rec
				}
				trace, _ := traceIDFromRecord(rec)
				sameTrace = sameTrace || traces[trace]
			}
			if link == missingTool && len(idx) > 0 && !sameTrace {
				return nil, read, nil
			}
		}
		return nil, read, nil
	}

	files := laterFiles(path)
	files, later, err = search(files, missingAgent)
	if err != nil {
		return nil, err
	}
	if _, _, err = search(files, missingTool); err != nil {
		return nil, err
	}
	if len(openTraces(missingTool)) > 0 {
		_, _, err = search(earlierFiles(path), missingTool)
	}
	return later, err
}

// missingLink names the span that a parent chain lacks.
type missingLink int

const (
	missingNone  missingLink = iota
	missingAgent             // the invoke_agent span of a chat span
	missingTool              // the execute_tool span that started a subagent without its own cost
)

func missingParent(c *candidate, spans map[string]*otelRecord) missingLink {
	if c.source != srcChatSpan {
		return missingNone
	}
	unknown := func(rec *otelRecord) bool {
		parent, ok := rawString(rec.ParentSpanID)
		return ok && spans[parent] == nil
	}
	last := c.rec
	walk := func(want func(*otelRecord, map[string]json.RawMessage) bool) *otelRecord {
		return ancestorSpan(last, spans, func(r *otelRecord, attrs map[string]json.RawMessage) bool {
			last = r
			return want(r, attrs)
		})
	}
	agent := walk(isAgentSummarySpan)
	switch {
	case agent == nil && unknown(last):
		return missingAgent
	case agent == nil || c.nanoAiu > 0 || attrString(agent.Attributes, agentNameAttr) == "":
		return missingNone // the session's own agent has no name and no tool call
	case walk(isToolCallSpan) == nil && unknown(last):
		return missingTool
	}
	return missingNone
}

// readSibling reads another file of the same export. A file that is gone has no
// records.
func readSibling(path string) ([]*otelRecord, error) {
	f, err := os.Open(path) // O_RDONLY
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	records, _, err := readRecords(f)
	return records, err
}
