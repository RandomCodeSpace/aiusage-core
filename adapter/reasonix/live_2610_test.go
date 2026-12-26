package reasonix

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

type wantRow struct {
	key, ts, model, provider                               string
	input, output, cacheRead, cacheWrite, reasoning, total int64
}

const liveModel = "ollama/deepseek-v4.1-flash:cloud"

// The counters come from the token log of a proxy in front of Ollama, not from
// the adapter. See testdata/live-2.61.0.provenance.md.
var live2610 = []wantRow{
	{"reasonix|ce174a78f190f6d70742470b79a9f431", "2026-12-26T18:45:49.858389736Z", liveModel, "ollama", 6540, 40, 0, 0, 0, 6580},
	{"reasonix|17ab31ab4e28b42509f5392d9fd102ef", "2026-12-26T18:45:50.586442256Z", liveModel, "ollama", 75, 14, 6528, 0, 0, 6617},
	{"reasonix|0bf46eb5d85fdebfed7896cd14f8aa6f", "2026-12-26T18:45:51.647339559Z", liveModel, "ollama", 220, 3, 6528, 0, 0, 6751},
}

// 1.39.11 wrote the first three records, then 2.61.0 used a copy of the same home.
var live1to2 = []wantRow{
	{"reasonix|d677619696a4a16f438c64d36a8ab315", "2026-12-26T18:46:03.455753869Z", liveModel, "ollama", 4787, 46, 0, 0, 0, 4833},
	{"reasonix|d8230b29b9566435f1543a8c6df6d643", "2026-12-26T18:46:04.139736116Z", liveModel, "ollama", 114, 3, 4736, 0, 0, 4853},
	{"reasonix|eb81c50eda2fbd0a9f799bf9422da9cf", "2026-12-26T18:46:05.17484523Z", liveModel, "ollama", 661, 3, 4736, 0, 0, 5400},
	{"reasonix|839e1eca8d80b9278b36cd1acae4509d", "2026-12-26T18:46:06.248134741Z", liveModel, "ollama", 769, 3, 5760, 0, 0, 6532},
}

// Reasonix 2.61.0 wrote these bytes, but a local stub sent the counters:
// 100 input, 300 cache read, 2000 cache write and 7 output tokens, then
// 1000 prompt (640 cached) and 70 completion (50 reasoning) tokens.
var writer2610 = []wantRow{
	{"reasonix|c143778af281fdd0e96911d63456b811", "2026-12-26T18:46:23.945170753Z", "mock-anthropic/mock-model", "mock-anthropic", 100, 7, 300, 2000, 0, 2407},
	{"reasonix|699f1bc71c528b1d95cbee70fbab0a0d", "2026-12-26T18:46:24.138250625Z", "mock-openai/mock-model", "mock-openai", 360, 70, 640, 0, 50, 1070},
}

// replayGrowth applies the ledger as it was after the first run, the same again,
// the grown ledger, and the same again.
func replayGrowth(t *testing.T, fixture string, split, size int, want []wantRow, firstRows int) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != size || body[split-1] != '\n' {
		t.Fatalf("capture boundaries changed: %d/%d", split, len(body))
	}
	path := filepath.Join(t.TempDir(), "2026-12-26.jsonl")
	ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	ctx := context.Background()
	src := adapter.Source{Tool: model.ToolReasonix, Path: path}
	step := func(content []byte, cp *model.SourceCheckpoint, rows int) adapter.Observation {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		obs, err := (Adapter{}).CollectIncremental(ctx, src, cp)
		if err != nil {
			t.Fatal(err)
		}
		if len(obs.Activity) != 0 || len(obs.TurnContexts) != 0 {
			t.Fatalf("invented activity or context: %+v", obs)
		}
		got, err := ledger.ApplyObservation(ctx, obs.Events, obs.Activity, obs.Checkpoint)
		if err != nil || got.Events != rows {
			t.Fatalf("apply = %+v, %v; want %d", got, err, rows)
		}
		return obs
	}
	first := step(body[:split], nil, firstRows)
	step(body[:split], nil, 0)
	if grown := step(body, first.Checkpoint, len(want)-firstRows); grown.Checkpoint == nil || grown.Checkpoint.Offset != int64(size) {
		t.Fatalf("checkpoint = %+v", grown.Checkpoint)
	}
	full := step(body, nil, 0)
	if len(full.Events) != len(want) {
		t.Fatalf("events = %d, want %d", len(full.Events), len(want))
	}
	for i, w := range want {
		ev := full.Events[i]
		when, err := time.Parse(time.RFC3339Nano, w.ts)
		if err != nil {
			t.Fatal(err)
		}
		got := wantRow{ev.DedupKey, w.ts, ev.Model, ev.Provider, ev.InputTokens, ev.OutputTokens, ev.CacheReadTokens, ev.CacheCreationTokens, ev.ReasoningTokens, ev.TotalTokens}
		if got != w || !ev.EventTime.Equal(when) || ev.SessionID != "" || ev.Project != "" || ev.CostMicroUSD != nil || ev.Kind != model.KindUsage {
			t.Errorf("event %d = %+v\nwant %+v", i, ev, w)
		}
		if sum := ev.InputTokens + ev.OutputTokens + ev.CacheReadTokens + ev.CacheCreationTokens; sum != ev.TotalTokens {
			t.Errorf("event %d buckets add up to %d, total is %d", i, sum, ev.TotalTokens)
		}
	}
}

func TestLive2610LedgerReplayAndGrowth(t *testing.T) {
	replayGrowth(t, "live-2.61.0.jsonl", 776, 1205, live2610, 2)
}

// 2.x appends to the ledger that 1.x wrote. It does not copy or migrate it, so
// each request of the 1.x line counts one time.
func TestLive13911LedgerContinuedBy2610(t *testing.T) {
	replayGrowth(t, "live-1.39.11-to-2.61.0.jsonl", 1282, 1711, live1to2, 3)
}

// The adapter before this fix put the 2000 cache write tokens in the input
// bucket (2100 instead of 100). The total was correct.
func TestWriter2610CacheWriteIsNotPlainInput(t *testing.T) {
	replayGrowth(t, "writer-2.61.0-cache-write.jsonl", 441, 875, writer2610, 1)
}

// A wrong cache_write must not make the input negative.
func TestCacheWriteIsClampedToUncachedPrompt(t *testing.T) {
	ev, ok, err := parseRecord([]byte(`{"prompt":10,"cache_hit":4,"cache_write":99,"completion":1,"total":11}`), time.Now(), "stats.jsonl")
	if err != nil || !ok || ev.InputTokens != 0 || ev.CacheReadTokens != 4 || ev.CacheCreationTokens != 6 || ev.TotalTokens != 11 {
		t.Fatalf("clamp = %+v, %t, %v", ev, ok, err)
	}
}

// 2.x moves its ledger with [storage] state in config.toml. The 1.x line does
// not know that key and continues in the home, so both directories count.
func TestDiscoverFollowsConfiguredStateDir(t *testing.T) {
	body, err := os.ReadFile("testdata/live-2.61.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	plant := func(dir string) string {
		t.Helper()
		path := filepath.Join(dir, statsDirName, "2026-12-26.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name, config string
		env, found   bool
	}{
		// This is the exact form that Reasonix 2.61.0 renders.
		{name: "rendered", config: "[storage]   # where data lives; user/global only, ./reasonix.toml cannot override\nstate = \"MOVED\"\n", found: true},
		{name: "literal", config: "config_version = 1\n[storage]\ncache = \"/x\"\nstate='MOVED' # comment\n[ui]\n", found: true},
		{name: "tilde", config: "[storage]\nstate = \"~/moved\"\n", found: true},
		{name: "relative", config: "[storage]\nstate = \"moved\"\n"},
		{name: "other table", config: "[storage]\n[ui]\nstate = \"MOVED\"\n"},
		{name: "array table", config: "[[storage]]\nstate = \"MOVED\"\n"},
		{name: "pinned by environment", config: "[storage]\nstate = \"MOVED\"\n", env: true},
		{name: "no config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(HomeEnv, "")
			t.Setenv(StateHomeEnv, "")
			user := t.TempDir()
			home := filepath.Join(user, defaultHomeDir)
			want := []string{plant(home)}
			moved := plant(filepath.Join(user, "moved"))
			if tc.found {
				want = append(want, moved)
			}
			if tc.env {
				t.Setenv(StateHomeEnv, home)
			}
			if tc.config != "" {
				config := strings.ReplaceAll(tc.config, "MOVED", filepath.Join(user, "moved"))
				if err := os.WriteFile(filepath.Join(home, configFileName), []byte(config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			srcs, err := New().Discover(context.Background(), adapter.DiscoverConfig{Home: user})
			if err != nil || len(srcs) != len(want) {
				t.Fatalf("sources = %+v, %v; want %v", srcs, err, want)
			}
			stored := 0
			for i, src := range srcs {
				if src.Path != want[i] {
					t.Errorf("source %d = %s, want %s", i, src.Path, want[i])
				}
				obs, err := New().Collect(context.Background(), src)
				if err != nil {
					t.Fatal(err)
				}
				got, err := ledger.ApplyObservation(context.Background(), obs.Events, nil, obs.Checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				stored += got.Events
			}
			// A half-finished move leaves a copy in both directories.
			if stored != len(live2610) {
				t.Errorf("stored = %d, want %d", stored, len(live2610))
			}
		})
	}
}

// Reasonix 2.61.0 wrote these bytes, but a local stub sent the counters: 1000
// prompt tokens (640 cached) and 70 completion tokens, 50 of them reasoning. The
// writer keeps 70 and a total of 1070, so reasoning is inside output.
func TestWriter2610ReasoningIsInsideOutput(t *testing.T) {
	replayGrowth(t, "writer-2.61.0-reasoning.jsonl", 360, 427, []wantRow{
		{"reasonix|06a453475de1f834448ef384be4891e0", "2026-12-26T19:21:08.099205931Z", "stub/stub-model", "stub", 360, 70, 640, 0, 50, 1070},
	}, 1)
	if got := model.ReasoningReportFor(model.ToolReasonix); got != model.ReasoningReportSubset {
		t.Fatalf("declared reasoning = %v", got)
	}
}

// 1.x can start a new daily file at the old path after 2.x moved the ledger. The
// saved offset of the moved file is then a record boundary of the new file, so
// only the consumed bytes show the difference. The adapter before this change
// lost the first new request (4833 tokens) without an error.
func TestNewLedgerAtMovedPathIsReadFromZero(t *testing.T) {
	body, err := os.ReadFile("testdata/live-1.39.11-to-2.61.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	fresh := string(body[:1282]) // three requests of 1.39.11
	firstLine, _, _ := strings.Cut(fresh, "\n")
	// The old file has one request with the same counters and the same length.
	old := strings.Replace(firstLine, "18:46", "18:45", 1) + "\n"
	shorter := strings.Replace(old, "ollama/", "o/", 1)

	for _, tc := range []struct {
		name, old string
		legacy    bool // the checkpoint of an adapter that stored no State
	}{
		{name: "offset is a record boundary", old: old},
		{name: "offset is inside a record", old: shorter},
		{name: "checkpoint without state", old: old, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(StateHomeEnv, "")
			home := filepath.Join(t.TempDir(), "home")
			t.Setenv(HomeEnv, home)
			path := filepath.Join(home, statsDirName, "2026-12-26.jsonl")
			write := func(path, content string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ledger, err := store.Open(filepath.Join(t.TempDir(), "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			ctx := context.Background()
			pass := func(sources, rows int) {
				t.Helper()
				srcs, err := New().Discover(ctx, adapter.DiscoverConfig{})
				if err != nil || len(srcs) != sources {
					t.Fatalf("sources = %d, %v; want %d", len(srcs), err, sources)
				}
				got := 0
				for _, src := range srcs {
					cp, err := ledger.Checkpoint(ctx, src.Tool, src.Path)
					if err != nil {
						t.Fatal(err)
					}
					if cp != nil && tc.legacy {
						cp.State = ""
					}
					obs, err := Adapter{}.CollectIncremental(ctx, src, cp)
					if err != nil {
						t.Fatal(err)
					}
					n, err := ledger.ApplyEvents(ctx, obs.Events, obs.Checkpoint)
					if err != nil {
						t.Fatal(err)
					}
					got += n
				}
				if got != rows {
					t.Fatalf("new rows = %d, want %d", got, rows)
				}
			}
			write(path, tc.old)
			pass(1, 1)
			moved := filepath.Join(t.TempDir(), "moved")
			write(filepath.Join(moved, statsDirName, "2026-12-26.jsonl"), tc.old)
			write(filepath.Join(home, configFileName), "[storage]\nstate = \""+moved+"\"\n")
			write(path, fresh)
			pass(2, 3)
			pass(2, 0)
			// The request with equal counters keeps its own row.
			if rows, err := ledger.ListEvents(ctx, store.Filter{}); err != nil || len(rows) != 4 {
				t.Fatalf("stored = %d, %v; want 4", len(rows), err)
			}
		})
	}
}

// A checkpoint of an older adapter could already stand behind lost records, so
// it gives one full read, also when the file did not change since.
func TestCheckpointWithoutStateGivesOneFullRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-12-26.jsonl")
	body, err := os.ReadFile("testdata/live-2.61.0.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	src := adapter.Source{Tool: model.ToolReasonix, Path: path}
	first, err := New().Collect(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	old := *first.Checkpoint
	old.State = ""
	again, err := Adapter{}.CollectIncremental(context.Background(), src, &old)
	if err != nil || len(again.Events) != 3 || again.Checkpoint == nil || *again.Checkpoint != *first.Checkpoint {
		t.Fatalf("old checkpoint = %d events, %+v, %v", len(again.Events), again.Checkpoint, err)
	}
	idle, err := Adapter{}.CollectIncremental(context.Background(), src, again.Checkpoint)
	if err != nil || len(idle.Events) != 0 || idle.Checkpoint != nil {
		t.Fatalf("idle = %+v, %v", idle, err)
	}
}

// Only the parts near the start and the offset are hashed. A change in either
// part must be visible when the consumed part is longer than both.
func TestConsumedStateCoversStartAndEnd(t *testing.T) {
	body := strings.Repeat("0123456789abcde\n", 1024) // 16 KiB
	state := func(b string, offset int64) string {
		t.Helper()
		got, err := consumedState(strings.NewReader(b), offset)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := state(body, int64(len(body)))
	if state(body+"more", int64(len(body))) != want {
		t.Error("growth changed the state")
	}
	for name, changed := range map[string]string{"start": "x" + body[1:], "end": body[:len(body)-2] + "x\n"} {
		if state(changed, int64(len(body))) == want {
			t.Errorf("a change at the %s is not visible", name)
		}
	}
	if _, err := consumedState(strings.NewReader("short"), 6); err == nil {
		t.Error("a truncated file gave a state")
	}
}

// These are the forms that Reasonix can read. Its decoder is BurntSushi/toml.
func TestStorageStateReadsTOMLForms(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"dotted key", "storage.state = '/d'\n", "/d"},
		{"quoted dotted key", "storage . \"state\" = '/d'", "/d"},
		{"quoted table", "[ \"storage\" ]\nstate='/d'\n", "/d"},
		{"table name in another case", "[Storage]\nstate='/d'\n", "/d"},
		{"inline table", "storage = { cache = '/c', state = \"/d\" } # note\n", "/d"},
		{"line longer than a scanner buffer", "#" + strings.Repeat("x", 65536) + "\n[storage]\nstate='/d'\n", "/d"},
		{"line ends and byte order mark", "\ufeff[storage]\r\nstate = \"/d\"\r\n", "/d"},
		{"escapes", `storage.state = "/a\u0062\\c\"d"`, `/ab\c"d`},
		{"multi-line value", "storage.state = \"\"\"\n/a\\\n   b\"\"\"\n", "/ab"},
		{"after other values", "a = [1, [2, ']'], {b = 1}, # ]\n \"[storage]\"]\nt = 07:32:00\nq = \"\"\"x\"\"\"\"\"\n[storage]\nstate='/d'\n", "/d"},
		{"text in a basic string", "note = \"\"\"\n[storage]\nstate='/d'\n\"\"\"\n", ""},
		{"text in a literal string", "note = '''\n[storage]\nstate='/d'\n'''\n", ""},
		{"text in a comment", "# [storage]\nstate='/d'\n", ""},
		{"other table", "[storage.x]\nstate='/d'\n[a.storage]\nstate='/d'\n", ""},
		{"not a string", "[storage]\nstate = 3\n", ""},
		{"damaged later", "[storage]\nstate='/d'\nother = \"open\n", ""},
		{"endless nesting", "a = " + strings.Repeat("[", 1<<16), ""},
	} {
		if got := storageState(tc.text); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Reasonix expands only ${NAME} and ${NAME:-default} in config.toml.
func TestConfiguredStateDirExpandsLikeTheWriter(t *testing.T) {
	user := t.TempDir()
	t.Setenv(StateHomeEnv, "")
	t.Setenv(HomeEnv, "")
	t.Setenv("STUDIO", "other")
	t.Setenv("EMPTY", "")
	config := filepath.Join(user, defaultHomeDir, configFileName)
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	for state, want := range map[string]string{
		"/d/$STUDIO":             "/d/$STUDIO",
		"/d/${STUDIO}":           "/d/other",
		"/d/${EMPTY:-x}":         "/d/x",
		"/d/${EMPTY:-$STUDIO}":   "/d/$STUDIO",
		"/d/${EMPTY}y":           "/d/y",
		"/d/${not-a-name}":       "/d/${not-a-name}",
		"~/${STUDIO}":            filepath.Join(user, "other"),
		"${EMPTY}relative/to/it": "",
	} {
		if err := os.WriteFile(config, []byte("[storage]\nstate = '"+state+"'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if want != "" {
			want = filepath.Join(want, statsDirName)
		}
		if got := configuredStatsDir(adapter.DiscoverConfig{Home: user}); got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
	}
}
