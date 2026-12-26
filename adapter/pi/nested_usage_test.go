package pi

import (
	"path/filepath"
	"testing"
)

// TestChildSessionUsageCountsOnce: a tool ran a sub-agent in its own session.
// Pi 1.12.0 wrote these files, and a local stub reported the counters. Pi stores
// the child request two times: as an assistant message in the child file, and in
// the parent file, either as the usage of the tool result or as a usage entry.
// Only the child file counts. It also has the model and the response id.
func TestChildSessionUsageCountsOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    string // first response of the parent
		child    string
		last     string
		reported int64 // the sum of the three requests that the stub answered
	}{
		{"result", "chatcmpl-n4", "chatcmpl-n5", "chatcmpl-n6", 1108 + 1110 + 1112},
		{"append", "chatcmpl-n7", "chatcmpl-n8", "chatcmpl-n9", 1114 + 1116 + 1118},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join("testdata", "pi-1.12.0", "writer-nested")
			parent := collectFile(t, NewPi(), filepath.Join(dir, tc.name+"-parent.jsonl"))
			child := collectFile(t, NewPi(), filepath.Join(dir, tc.name+"-child.jsonl"))
			events := append(parent.Events, child.Events...)
			var total int64
			var ids []string
			for _, e := range events {
				total += e.TotalTokens
				ids = append(ids, e.MessageID)
			}
			if len(ids) != 3 || ids[0] != tc.first || ids[1] != tc.last || ids[2] != tc.child || total != tc.reported {
				t.Fatalf("responses = %q with %d tokens, want 3 with %d", ids, total, tc.reported)
			}
			apply := openLedger(t)
			apply(parent, 2, 1)
			apply(child, 1, 0)
		})
	}
}
