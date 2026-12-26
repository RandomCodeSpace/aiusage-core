package copilot

// Rolled-over exports. With COPILOT_OTEL_FILE_EXPORTER_MAX_BYTES (CLI 1.0.122 and
// later) the CLI renames a full export to <stem>.<n>.<ext>, or <stem>.<n> without
// an extension. Archive 1 is the oldest, and the CLI never deletes an archive.
//
// The CLI writes a summary after the chat spans that it repeats, so those are in
// the same file or an earlier one. A name alone proves nothing, because
// otel-1.0.129.jsonl also looks like an archive. An earlier file is read only
// when this file has a summary without its chat spans.
//
// Limits:
//   - A rollover can cut the span tree of a subagent call. Its parents are then in
//     another file, so the call has no vendor cost and no agent name. The tokens
//     are correct.
//   - When someone deletes an archive, the summary that follows its calls counts
//     if the file with the summary changes later. The CLI deletes no archive.

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
)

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
