package dsh

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

// The counters come from the token log of a proxy in front of Ollama, not from
// the adapter. See testdata/live-0.3.0-rc.5.provenance.json.
type wantCall struct {
	key, session, request    string
	at                       int64
	input, output, cacheRead int64
}

const (
	session030 = "session-799f920e-9e92-49ac-a731-eef954e7bd86"
	sessionV0  = "session-9ea41d12-ed08-464a-b5bc-df0fbc823634"
	sessionV3  = "session-7668cc2f-a2bc-4f8f-a0df-7a9d4dd8a6a9"
	forkParent = "session-3e236d5b-3f26-4e1a-8ed3-28d0685feaa0"
	forkChild  = "4f31471c-528e-4305-91ac-497923726f52"
	compacted  = "session-f8d4060f-cf8e-4aad-b44d-23d16a74958a"
)

func fixture030(t *testing.T, name string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(body)), "\n")
}

// plantFile writes one transcript under the exact file name that DSH uses.
func plantFile(t *testing.T, home, session, name string, lines []string) string {
	t.Helper()
	path := filepath.Join(dshHome(home), dirSessions, "project", session, name)
	body := []byte(strings.Join(lines, "\n") + "\n")
	if strings.HasSuffix(name, ".zstd") {
		body = zstdFrames(t, [][]string{lines[:1], lines[1:]})
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type testLedger struct {
	*store.Ledger
	t    *testing.T
	home string
	// at holds the collected times. The ledger stores whole seconds.
	at map[string]int64
}

func newLedger(t *testing.T, home string) testLedger {
	t.Helper()
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	return testLedger{ledger, t, home, map[string]int64{}}
}

// pass discovers and applies every transcript, and checks the new row counts.
func (l testLedger) pass(sources, events, calls int) {
	l.t.Helper()
	srcs, err := New().Discover(context.Background(), adapter.DiscoverConfig{Home: l.home})
	if err != nil || len(srcs) != sources {
		l.t.Fatalf("sources = %d, %v; want %d", len(srcs), err, sources)
	}
	gotEvents, gotCalls := 0, 0
	for _, src := range srcs {
		obs, err := New().Collect(context.Background(), src)
		if err != nil || obs.Checkpoint == nil {
			l.t.Fatalf("collect %s: %+v, %v", src.Path, obs.Checkpoint, err)
		}
		got, err := l.ApplyBatch(context.Background(), store.ObservationBatch{
			Events: obs.Events, Activity: obs.Activity, TurnContexts: obs.TurnContexts, Checkpoint: obs.Checkpoint,
		})
		if err != nil {
			l.t.Fatal(err)
		}
		for _, ev := range obs.Events {
			l.at[ev.DedupKey] = ev.EventTime.UnixMilli()
		}
		gotEvents += got.Events
		gotCalls += got.Activity
	}
	if gotEvents != events || gotCalls != calls {
		l.t.Fatalf("new rows = %d events, %d calls; want %d, %d", gotEvents, gotCalls, events, calls)
	}
}

// check compares every stored row with the expected calls.
func (l testLedger) check(want []wantCall) {
	l.t.Helper()
	rows, err := l.ListEvents(context.Background(), store.Filter{})
	if err != nil || len(rows) != len(want) {
		l.t.Fatalf("stored = %d, %v; want %d", len(rows), err, len(want))
	}
	byKey := map[string]model.UsageEvent{}
	for _, row := range rows {
		byKey[row.DedupKey] = row
	}
	for _, w := range want {
		ev, ok := byKey[w.key]
		if !ok {
			l.t.Errorf("missing row %s", w.key)
			continue
		}
		got := wantCall{ev.DedupKey, ev.SessionID, ev.RequestID, l.at[w.key], ev.InputTokens, ev.OutputTokens, ev.CacheReadTokens}
		if got != w || ev.EventTime.Unix() != w.at/1000 || ev.TotalTokens != w.input+w.output+w.cacheRead || ev.CacheCreationTokens != 0 || ev.ReasoningTokens != 0 ||
			ev.Model != "deepseek-v4.1-flash:cloud" || ev.Provider != "ollama-local" || ev.Project != "/workspace/project" || ev.CostMicroUSD != nil {
			l.t.Errorf("row = %+v\nwant %+v", ev, w)
		}
	}
}

var live030 = []wantCall{
	{"dsh|msg|e35dd078-206a-4ed2-a49f-9268c4580790", session030, "chatcmpl-PMCMUWO7XEOGSNGSBTHLJLQG6Y", 1798310913261, 6099, 40, 0},
	{"dsh|msg|1752ff9b-6c76-4b3a-b44f-c739d54bae4d", session030, "chatcmpl-THBEYWGSGX3UZSTYQIYULPJ2D7", 1798310913982, 248, 3, 6016},
	{"dsh|msg|902468ca-68e5-4fd6-a256-c67b56bf0a37", session030, "chatcmpl-ULWNVDBL2ZELTO4R3XBZA45ZIO", 1798310922010, 133, 3, 6144},
}

// The adapter before this change did not find session.v4.jsonl.zstd, so it
// counted nothing of DSH 0.1.3-alpha.2 and later.
func TestLive030RC5Replay(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	if len(lines) != 8 {
		t.Fatalf("capture boundaries changed: %d", len(lines))
	}
	for _, name := range []string{"session.v4.jsonl", "session.v4.jsonl.zstd"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			ledger := newLedger(t, home)
			path := plantFile(t, home, session030, name, lines[:6])
			ledger.pass(1, 2, 1)
			ledger.pass(1, 0, 0)
			ledger.check(live030[:2])
			plantFile(t, home, session030, name, lines)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			ledger.pass(1, 1, 0)
			ledger.pass(1, 0, 0)
			ledger.check(live030)

			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
			if err != nil || len(obs.Activity) != 1 || len(obs.TurnContexts) != 0 {
				t.Fatalf("observation = %+v, %v", obs, err)
			}
			call := obs.Activity[0]
			if call.Name != "read" || call.Kind != model.ActivityTool || call.UsageDedupKey != live030[0].key ||
				call.DedupKey != "dsh|call|e35dd078-206a-4ed2-a49f-9268c4580790|call_j9fv20ix" ||
				call.SessionID != session030 || call.CallsInTurn != 1 || call.TurnSeq != 0 || call.EventTime != ms(1798310913263) {
				t.Fatalf("call = %+v", call)
			}
			idle, err := Adapter{}.CollectIncremental(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path}, obs.Checkpoint)
			if err != nil || len(idle.Events) != 0 || idle.Checkpoint != nil {
				t.Fatalf("idle = %+v, %v", idle, err)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
				t.Fatal("collection changed the source")
			}
		})
	}
}

// 0.3.0-rc.5 continued a session of an older version. It wrote the old history
// again to session.v4 and kept the old file. Each call counts one time.
//
// The 0.1.2 file also stores sourceEventSeqs as [first, last] pairs. The adapter
// before this change rejected its messages and counted 0 of 16327 tokens.
func TestLiveContinuedSessionsCountOnce(t *testing.T) {
	for _, tc := range []struct {
		old, oldName, session string
		want                  []wantCall
	}{
		{"live-0.1.2-rc.1", "session.jsonl.zstd", sessionV0, []wantCall{
			{"dsh|msg|a7dfa9ac-17fe-4042-80ca-2001cee8e8c3", sessionV0, "chatcmpl-TT7Q2FECD42WOGMGVAVRVXABZO", 1798311594536, 8060, 40, 0},
			{"dsh|msg|1e129720-863f-4033-8d57-8368f5a7920f", sessionV0, "chatcmpl-XO5WCWU3QSBLAYAVSIIOT5XT3Q", 1798311595226, 288, 3, 7936},
			{"dsh|msg|fb66b76b-2533-4b82-98fb-3c35d2081ab7", sessionV0, "chatcmpl-LAWOTWGAMYBXWAOGNLJRRKVLK2", 1798311598110, 744, 3, 5760},
		}},
		{"live-0.1.5-rc.3", "session.v3.jsonl.zstd", sessionV3, []wantCall{
			{"dsh|msg|9ba1e022-ac12-45e2-a48e-b0c47f6fcdcd", sessionV3, "chatcmpl-WIBWBDOYR5RJK3RS6IQHDN6CIJ", 1798311601072, 7280, 114, 0},
			{"dsh|msg|4117a9cf-e979-4ad3-ac6a-01da32763197", sessionV3, "chatcmpl-TALNPDCWO3N6SC5IZPPAJCPAGI", 1798311601825, 351, 3, 7168},
			{"dsh|msg|dfb23c38-bc53-4606-b745-623b4257d382", sessionV3, "chatcmpl-UUHII42JZW26KEN7VQEWL3OJF6", 1798311605966, 694, 3, 5888},
		}},
	} {
		t.Run(tc.old, func(t *testing.T) {
			home := t.TempDir()
			ledger := newLedger(t, home)
			plantFile(t, home, tc.session, tc.oldName, fixture030(t, tc.old+".jsonl"))
			ledger.pass(1, 2, 1)
			ledger.pass(1, 0, 0)
			ledger.check(tc.want[:2])
			plantFile(t, home, tc.session, "session.v4.jsonl.zstd", fixture030(t, tc.old+"-continued-by-0.3.0-rc.5.jsonl"))
			ledger.pass(2, 1, 0)
			ledger.pass(2, 0, 0)
			ledger.check(tc.want)
		})
	}
}

// A forked sub-agent starts with a copy of its parent's records. The child file
// sorts first, so the copies must name the parent's session.
func TestLive030RC5ForkCountsParentHistoryOnce(t *testing.T) {
	home := t.TempDir()
	ledger := newLedger(t, home)
	plantFile(t, home, forkChild, "session.v4.jsonl.zstd", fixture030(t, "live-0.3.0-rc.5-fork-child.jsonl"))
	ledger.pass(1, 6, 5)
	plantFile(t, home, forkParent, "session.v4.jsonl.zstd", fixture030(t, "live-0.3.0-rc.5-fork-parent.jsonl"))
	ledger.pass(2, 3, 2)
	ledger.pass(2, 0, 0)
	ledger.check([]wantCall{
		{"dsh|msg|00e6488e-c154-4be0-9d88-ba80ab635699", forkParent, "chatcmpl-N6GXX5ECDWRBHXPPSRBCBVZISS", 1798311620838, 386, 47, 5760},
		{"dsh|msg|c413f4f9-8ab6-431b-9bdb-69d01ccd7285", forkParent, "chatcmpl-FHXE4XHJOMMAE4EHI6RZEZXWRO", 1798311622054, 174, 139, 6144},
		{"dsh|msg|29d2ec47-c59a-439d-8d8f-989b9a4ad17a", forkParent, "chatcmpl-ZKZMDOF3ZFPTJILOAQ2S2NRJHO", 1798311622879, 218, 53, 6272},
		{"dsh|msg|ea1ed399-e1d9-4458-abdb-2a873851ac64", forkParent, "chatcmpl-ZKVZWBC2DYSWHAZFYYZMHLN4BF", 1798311623884, 184, 47, 6400},
		{"dsh|msg|ce220ef0-a5cc-4de7-909e-d8e1e86138e1", forkParent, "chatcmpl-GN2LVWWXVJK7HWH7C2SHJQPTQL", 1798311624755, 179, 3, 6528},
		{"dsh|msg|c41fbae3-9186-45bf-8224-5f57a1107359", forkParent, "chatcmpl-ZUTNT5VZRD546MHA4SLEACKETC", 1798311646674, 98, 69, 6656},
		{"dsh|msg|76b8a0db-c23e-4909-948b-c87ab6c8df5f", forkParent, "chatcmpl-2KPEF7AJLFFOBA3WZVZTKTFQDV", 1798311647519, 185, 43, 6656},
		{"dsh|msg|88fea4b2-971e-4a87-819a-9c7363a0918c", forkChild, "chatcmpl-4OUT2S5FDO4I3U35XVTF5FCU7A", 1798311648126, 653, 3, 6656},
		{"dsh|msg|71279f42-1c82-4fca-9e21-291b7990ec7a", forkParent, "chatcmpl-YI5NKLR4DPN4Q5MSKHEBQHIOZU", 1798311648813, 141, 3, 6784},
	})
}

// A fork can be read before its end marker is on disk. The adapter before this
// change stored the copies under the child, and a copied call without a message
// counted twice.
func TestForkReadBeforeSeedMarkerNamesParent(t *testing.T) {
	parent := fixture030(t, "live-0.3.0-rc.5-fork-parent.jsonl")
	child := fixture030(t, "live-0.3.0-rc.5-fork-child.jsonl")
	// Without its message, the first call has a key of session and seq.
	parent = append(parent[:2:2], parent[3:]...)
	child = append(child[:2:2], child[3:]...)
	marker := 0
	for i, line := range child {
		if strings.Contains(line, `"session/end-seed"`) {
			marker = i
		}
	}
	home := t.TempDir()
	ledger := newLedger(t, home)
	plantFile(t, home, forkChild, "session.v4.jsonl.zstd", child[:marker])
	ledger.pass(1, 4, 5)
	plantFile(t, home, forkParent, "session.v4.jsonl.zstd", parent)
	ledger.pass(2, 3, 2)
	plantFile(t, home, forkChild, "session.v4.jsonl.zstd", child)
	ledger.pass(2, 1, 0)

	rows, err := ledger.ListEvents(context.Background(), store.Filter{})
	if err != nil || len(rows) != 8 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	for _, row := range rows {
		want := forkParent
		if row.DedupKey == "dsh|msg|88fea4b2-971e-4a87-819a-9c7363a0918c" {
			want = forkChild
		}
		if row.SessionID != want {
			t.Errorf("%s has session %s", row.DedupKey, row.SessionID)
		}
	}
}

// If the marker itself is damaged, the child's own call names the parent. Its
// usage is still read, and it still counts one time after a repair.
func TestForkWithDamagedSeedMarkerCountsOnce(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5-fork-child.jsonl")
	marker := len(lines) - 2
	frame := zstdFrames(t, [][]string{lines[marker : marker+1]})
	frame[len(frame)-1] ^= 1
	head, tail := zstdFrames(t, [][]string{lines[:marker]}), zstdFrames(t, [][]string{lines[marker+1:]})
	damaged, err := collectBytes(t, bytes.Join([][]byte{head, frame, tail}, nil))
	if err == nil || damaged.Checkpoint != nil || len(damaged.Events) != 6 || len(damaged.TurnContexts) != 0 {
		t.Fatalf("damaged = %d events, %+v, %v", len(damaged.Events), damaged.Checkpoint, err)
	}
	repaired, err := collectBytes(t, zstdFrames(t, [][]string{lines}))
	if err != nil || len(repaired.Events) != 6 {
		t.Fatalf("repaired = %d events, %v", len(repaired.Events), err)
	}
	for i, ev := range damaged.Events {
		if ev.SessionID != forkParent || ev.DedupKey != repaired.Events[i].DedupKey {
			t.Errorf("event = %+v", ev)
		}
	}
}

// The agent preset is a header field, so it is true only for the child's own
// records. This capture has no preset; the test adds one.
func TestForkSeedMarkerWithholdsParentContext(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5-fork-child.jsonl")
	lines[0] = strings.Replace(lines[0], `"cwd"`, `"agentPreset":"reviewer","cwd"`, 1)
	for _, tc := range []struct {
		name  string
		lines []string
		want  int
	}{{"complete", lines, 1}, {"marker not read", lines[:3], 0}} {
		path := plantFile(t, t.TempDir(), forkChild, "session.v4.jsonl", tc.lines)
		obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
		if err != nil || len(obs.TurnContexts) != tc.want {
			t.Fatalf("%s: contexts = %+v, %v", tc.name, obs.TurnContexts, err)
		}
		if tc.want == 1 && (obs.TurnContexts[0].UsageDedupKey != "dsh|msg|88fea4b2-971e-4a87-819a-9c7363a0918c" || obs.TurnContexts[0].SessionID != forkChild) {
			t.Fatalf("context = %+v", obs.TurnContexts[0])
		}
	}
}

// Each summary is a model call of its own: 11910 and 6517 tokens of 36366.
func TestLive030RC5CompactionSummariesCount(t *testing.T) {
	home := t.TempDir()
	ledger := newLedger(t, home)
	lines := fixture030(t, "live-0.3.0-rc.5-compaction.jsonl")
	plantFile(t, home, compacted, "session.v4.jsonl.zstd", lines[:3])
	ledger.pass(1, 1, 0)
	plantFile(t, home, compacted, "session.v4.jsonl.zstd", lines)
	ledger.pass(1, 3, 0)
	ledger.pass(1, 0, 0)
	ledger.check([]wantCall{
		{"dsh|msg|c58f8dfc-3e66-4674-9ccf-d348faa645f6", compacted, "chatcmpl-BEQNRRXYBL6Q3FTG74DETL7XN7", 1798311691495, 5834, 3, 5760},
		{"dsh|compaction|a334afcf-36b7-4641-be52-6aa38f9f1154", compacted, "", 1798311695292, 231, 415, 11264},
		{"dsh|compaction|1c9aae06-8226-40b1-a0c6-0d97038d1437", compacted, "", 1798311697108, 498, 259, 5760},
		{"dsh|msg|4ee87ea2-4ea0-4147-977b-5383c381ad82", compacted, "chatcmpl-VY52N4JRGKBSXME6NFVMOFYOOC", 1798311697851, 451, 3, 5888},
	})
	// Format 0 keeps the result of earlier adapter releases.
	lines[0] = strings.Replace(lines[0], `"version":4`, `"version":0`, 1)
	path := plantFile(t, t.TempDir(), compacted, transcriptPlain, lines)
	if obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path}); err != nil || len(obs.Events) != 2 {
		t.Fatalf("format 0 = %d events, %v; want 2", len(obs.Events), err)
	}
}

// DSH always writes compactionId, and both counters when it writes usage. The
// adapter before this change stored zero for a renamed counter, and it used the
// child session as the key of a copied summary without an id.
func TestCompactionSummaryRequiredAnchorsHoldCheckpoint(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5-compaction.jsonl")
	summary := lines[4]
	for name, damaged := range map[string]string{
		"input":        strings.Replace(summary, `"inputTokens"`, `"input"`, 1),
		"output":       strings.Replace(summary, `"outputTokens"`, `"output"`, 1),
		"all counters": strings.NewReplacer(`"inputTokens"`, `"input"`, `"outputTokens"`, `"output"`, `"cacheReadTokens"`, `"cached"`).Replace(summary),
		"counter type": strings.Replace(summary, `"inputTokens":231`, `"inputTokens":"231"`, 1),
		"id":           strings.Replace(summary, `"compactionId"`, `"id"`, 1),
		"empty id":     strings.Replace(summary, `a334afcf-36b7-4641-be52-6aa38f9f1154`, ``, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if damaged == summary {
				t.Fatal("nothing was damaged")
			}
			bad := append([]string(nil), lines...)
			bad[4] = damaged
			path := plantFile(t, t.TempDir(), compacted, "session.v4.jsonl", bad)
			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
			if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Events) != 3 {
				t.Fatalf("damaged %s = %d events, %+v, %v", name, len(obs.Events), obs.Checkpoint, err)
			}
		})
	}
	// DSH omits usage when the provider reports none.
	lines[4] = `{"type":"compaction/summary","seq":23,"time":1798311695292,"data":{"compactionId":"c"}}`
	path := plantFile(t, t.TempDir(), compacted, "session.v4.jsonl", lines)
	obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
	if err != nil || obs.Checkpoint == nil || len(obs.Events) != 3 {
		t.Fatalf("summary without usage = %d events, %v", len(obs.Events), err)
	}
}

// DSH wrote this file, but a local stub sent the counters: usage of 1000 prompt
// (600 cached) and 11 output tokens, and then an error finish.
func TestWriter030RC5FailedAttemptCounts(t *testing.T) {
	lines := fixture030(t, "writer-0.3.0-rc.5-attempt.jsonl")
	collect := func(lines []string) model.UsageEvent {
		t.Helper()
		path := plantFile(t, t.TempDir(), "s", "session.v4.jsonl.zstd", lines)
		obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
		if err != nil || len(obs.Events) != 1 || len(obs.Activity) != 0 {
			t.Fatalf("attempt = %+v, %v", obs, err)
		}
		return obs.Events[0]
	}
	ev := collect(lines)
	if ev.DedupKey != "dsh|attempt|1798311651261|1|1|400|11|600|0" || ev.InputTokens != 400 || ev.OutputTokens != 11 || ev.CacheReadTokens != 600 ||
		ev.TotalTokens != 1011 || ev.Model != "mock-model" || ev.Provider != "ollama-local" || ev.EventTime != ms(1798311651265) ||
		ev.SessionID != "session-5f2df21f-9507-4375-8113-7bf09963ffed" || ev.MessageID != "" {
		t.Fatalf("attempt = %+v", ev)
	}
	// A fork or a later format can give the same attempt a new session and seq.
	lines[0] = strings.Replace(lines[0], "session-5f2df21f", "session-00000000", 1)
	lines[2] = strings.Replace(lines[2], `"seq":16`, `"seq":17`, 1)
	if copied := collect(lines); copied.DedupKey != ev.DedupKey {
		t.Fatalf("copied attempt key = %s", copied.DedupKey)
	}
}

// DSH gives each stream chunk a time, and each usage chunk both counters. The time
// is part of the key: without it, attempts of two sessions could be one row.
func TestFailedAttemptRequiredAnchorsHoldCheckpoint(t *testing.T) {
	lines := fixture030(t, "writer-0.3.0-rc.5-attempt.jsonl")
	attempt := lines[2]
	for name, damaged := range map[string]string{
		"input":        strings.Replace(attempt, `"inputTokens"`, `"input"`, 1),
		"output":       strings.Replace(attempt, `"outputTokens"`, `"output"`, 1),
		"usage":        strings.Replace(attempt, `"usage":{`, `"tokens":{`, 1),
		"counter type": strings.Replace(attempt, `"inputTokens":400`, `"inputTokens":"400"`, 1),
		"stream time":  strings.Replace(attempt, `"time":1798311651261`, `"at":1798311651261`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if damaged == attempt {
				t.Fatal("nothing was damaged")
			}
			path := plantFile(t, t.TempDir(), "s", "session.v4.jsonl", []string{lines[0], lines[1], damaged})
			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
			if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Events) != 0 {
				t.Fatalf("damaged %s = %+v, %+v, %v", name, obs.Events, obs.Checkpoint, err)
			}
		})
	}
}

// Since format 2 a message has no sourceEventSeqs, but its embedded stream still
// shows that the provider reported usage.
func TestLive030RC5RequiredAnchorsHoldCheckpoint(t *testing.T) {
	lines := fixture030(t, "live-0.3.0-rc.5.jsonl")
	message := lines[2]
	usage := `"usage":{"inputTokens":6099,"outputTokens":40,"totalTokens":6139}},"seq"`
	for name, damaged := range map[string]string{
		"usage": strings.Replace(message, usage, `"tokens":{}},"seq"`, 1),
		"input": strings.Replace(message, usage, `"usage":{"input":6099,"outputTokens":40}},"seq"`, 1),
		"id":    strings.Replace(message, `"id"`, `"messageId"`, 1),
		"seq":   strings.Replace(message, `"seq"`, `"index"`, 1),
		"time":  strings.Replace(message, `"time":1798310913261`, `"at":1798310913261`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if damaged == message {
				t.Fatal("nothing was damaged")
			}
			bad := append([]string(nil), lines...)
			bad[2] = damaged
			path := plantFile(t, t.TempDir(), session030, "session.v4.jsonl", bad)
			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
			if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Events) != 2 {
				t.Fatalf("damaged %s = %d events, %+v, %v", name, len(obs.Events), obs.Checkpoint, err)
			}
			if len(obs.Activity) != 1 || obs.Activity[0].UsageDedupKey != "" {
				t.Fatalf("call joined a rejected message: %+v", obs.Activity)
			}
		})
	}
}

func TestSourceEventSeqsRanges(t *testing.T) {
	usage := map[int64]bool{16: true, 40: true}
	for raw, want := range map[string]bool{
		`[13,14,15]`: false, `[13,16]`: true, `[[13,17]]`: true, `[2,[5,9]]`: false, `[2,[17,39]]`: false,
		`[[0,9223372036854775807]]`: true, `[]`: false, `null`: false,
	} {
		var r seqRanges
		if err := r.UnmarshalJSON([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		if got := r.containsAny(usage); got != want {
			t.Errorf("%s contains usage = %t, want %t", raw, got, want)
		}
		if back, err := r.MarshalJSON(); raw != "null" && (err != nil || string(back) != raw) {
			t.Errorf("%s stored as %s, %v", raw, back, err)
		}
	}
	for _, raw := range []string{`["13"]`, `[[13]]`, `[[17,13]]`, `[[-9223372036854775808,9223372036854775807]]`, `{}`,
		`[null]`, `[[null,17]]`, `[[13,null]]`, `[-1]`, `[[-1,-1]]`} {
		var r seqRanges
		if err := r.UnmarshalJSON([]byte(raw)); err == nil || r == nil {
			t.Errorf("%s was accepted: %v", raw, r)
		}
	}
}

func TestDiscoverReadsVersionedNamesOnly(t *testing.T) {
	home := t.TempDir()
	header := []string{`{"type":"session","version":4,"id":"s"}`}
	for _, name := range []string{"session.v1.jsonl", "session.v4.jsonl.zstd", "session.v12.jsonl.zstd",
		"session.v04.jsonl", "session.v0.jsonl", "session.v.jsonl", "session.V4.jsonl", "session.v4.jsonl.tmp", "session.lock", "xsession.v4.jsonl"} {
		plantFile(t, home, "s", name, header)
	}
	srcs, err := New().Discover(context.Background(), adapter.DiscoverConfig{Home: home})
	var got []string
	for _, src := range srcs {
		got = append(got, filepath.Base(src.Path))
	}
	if err != nil || strings.Join(got, " ") != "session.v1.jsonl session.v12.jsonl.zstd session.v4.jsonl.zstd" {
		t.Fatalf("sources = %v, %v", got, err)
	}
}

// DSH wrote these files, but a local stub sent the counters: 1000 prompt tokens
// (640 cached) and 70 output tokens, 50 of them reasoning. All three totals are
// 1070, so reasoning is inside output.
//
// 0.1.5-rc.3 stores the reasoning count. Both provider routes of 0.3.0-rc.5 drop
// it, so there the count is unknown and only output has these tokens.
func TestWriterReasoningIsInsideOutput(t *testing.T) {
	for _, tc := range []struct {
		fixture, name, key, session, model, provider string
		at, reasoning                                int64
	}{
		{"writer-0.3.0-rc.5-reasoning.jsonl", "session.v4.jsonl.zstd", "dsh|msg|580597a6-25f2-48f4-a045-b3bb89cf2298", "session-f97ffdde-9413-4ebc-84b4-ce577ca6ed5d", "deepseek-flash", "deepseek-official", 1798312862364, 0},
		{"writer-0.3.0-rc.5-reasoning-pi-ai.jsonl", "session.v4.jsonl.zstd", "dsh|msg|7be630cd-3871-4e21-b338-edc4e814c2a7", "session-a5e33c85-c573-4410-a4a2-37d11c7c8e1f", "stub-model", "ollama-local", 1798312860026, 0},
		{"writer-0.1.5-rc.3-reasoning.jsonl", "session.v3.jsonl.zstd", "dsh|msg|981980af-aaf3-42ef-afa3-a5cb21b2ec0e", "session-542e7761-ecbb-4fa0-a489-677b3ac44d04", "deepseek-flash", "deepseek-official", 1798312865275, 50},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			lines := fixture030(t, tc.fixture)
			if stored := strings.Contains(strings.Join(lines, ""), "reasoningTokens"); stored != (tc.reasoning > 0) {
				t.Fatalf("writer stored a reasoning counter = %t", stored)
			}
			path := plantFile(t, t.TempDir(), tc.session, tc.name, lines)
			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolDSH, Path: path})
			if err != nil || len(obs.Events) != 1 {
				t.Fatalf("observation = %+v, %v", obs, err)
			}
			ev := obs.Events[0]
			if ev.ReasoningTokens != tc.reasoning || ev.OutputTokens != 70 || ev.InputTokens != 360 || ev.CacheReadTokens != 640 ||
				ev.CacheCreationTokens != 0 || ev.TotalTokens != 1070 || ev.DedupKey != tc.key || ev.SessionID != tc.session ||
				ev.Model != tc.model || ev.Provider != tc.provider || ev.EventTime != ms(tc.at) {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
	if got := model.ReasoningReportFor(model.ToolDSH); got != model.ReasoningReportSubset {
		t.Fatalf("declared reasoning = %v", got)
	}
}
