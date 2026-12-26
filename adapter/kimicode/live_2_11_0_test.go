package kimicode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
	"github.com/RandomCodeSpace/aiusage-core/store"
)

const (
	liveSession = "session_bd64e3ba-94db-4d85-8376-621e14325932"
	liveFlash   = "deepseek-v4.1-flash:cloud"
	liveGLM     = "glm-5.3-flash:cloud"
)

// liveRow is one expected event. The values come from the wire log and from the
// counters that the model server reported, not from this adapter.
type liveRow struct {
	model                   string
	input, output, read, ms int64
	key                     string
}

// live211Rows are the five requests of the main capture: two steps of the first
// turn, one step after a model switch, a compaction, and the step after it.
var live211Rows = []liveRow{
	{liveFlash, 10781, 39, 2944, 1798310819953, "dcc04fadee1faf9b1fab38ee848e5eb61288d6cf61f540c08337543ee29ee9d9"},
	{liveFlash, 86, 4, 13696, 1798310820770, "2fba9d1298dfd6009fb17fd7b5007d34c976a8047ec6d77dfb57897f18f0aac2"},
	{liveGLM, 13497, 3, 0, 1798310823563, "1d3de72f689648821e917d7066b2bcd9c8dc5aaa04afae0636596f52a94f465e"},
	{liveFlash, 1061, 350, 13824, 1798311046299, "073f1c7ac846598738a11217ac914fc343333662bad1b2cfb1f1ba0898acb9a5"},
	{liveFlash, 1353, 3, 13440, 1798311047053, "12e52253e90db35bcc60589bfb6472a2579ecf9d394c3a9f314850fa978137f9"},
}

func checkLive(t *testing.T, got []model.UsageEvent, want []liveRow, session, project string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		e := got[i]
		if e.Model != w.model || e.InputTokens != w.input || e.OutputTokens != w.output || e.CacheReadTokens != w.read ||
			e.CacheCreationTokens != 0 || e.ReasoningTokens != 0 || e.TotalTokens != w.input+w.output+w.read {
			t.Errorf("event %d = %s %d/%d/%d/%d/%d total %d, want %+v", i, e.Model, e.InputTokens, e.OutputTokens,
				e.CacheReadTokens, e.CacheCreationTokens, e.ReasoningTokens, e.TotalTokens, w)
		}
		if !e.EventTime.Equal(time.UnixMilli(w.ms)) || e.DedupKey != "kimi-code|"+w.key {
			t.Errorf("event %d identity = %v %s, want %+v", i, e.EventTime, e.DedupKey, w)
		}
		if e.Tool != model.ToolKimiCode || e.Kind != model.KindUsage || e.SessionID != session || e.Project != project ||
			e.Provider != "" || e.ServiceTier != "" || e.MessageID != "" || e.CostMicroUSD != nil || e.Raw != "" {
			t.Errorf("event %d has wrong or invented attribution: %+v", i, e)
		}
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func write(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func openLedger(t *testing.T) *store.Ledger {
	t.Helper()
	ledger, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ledger.Close(); err != nil {
			t.Error(err)
		}
	})
	return ledger
}

func applyLive(t *testing.T, ledger *store.Ledger, obs adapter.Observation, want int) {
	t.Helper()
	got, err := ledger.ApplyBatch(context.Background(), store.ObservationBatch{
		Events: obs.Events, Activity: obs.Activity, TurnContexts: obs.TurnContexts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != (store.Applied{Events: want}) {
		t.Fatalf("inserted %+v, want %d usage and no activity or context", got, want)
	}
}

// TestLive2110ReplayAndGrowth reads the three states of one session: the first
// turn, a resume with another model, and a resume that compacts the context.
func TestLive2110ReplayAndGrowth(t *testing.T) {
	clearEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "wd_project_000000000001", liveSession, "agents", "main", "wire.jsonl")
	before := readFixture(t, "live-2.11.0/before.jsonl")
	write(t, path, before)
	write(t, filepath.Join(root, "projects.json"), readFixture(t, "live-2.11.0/projects.json"))

	srcs, err := (Adapter{}).Discover(ctx, adapter.DiscoverConfig{Overrides: map[string]string{model.ToolKimiCode: root}})
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %d, error = %v", len(srcs), err)
	}
	src, ledger := srcs[0], openLedger(t)
	var cp *model.SourceCheckpoint
	step := func(want []liveRow) {
		t.Helper()
		obs, err := (Adapter{}).CollectIncremental(ctx, src, cp)
		if err != nil || obs.Checkpoint == nil {
			t.Fatalf("read: checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
		}
		checkLive(t, obs.Events, want, liveSession, "/workspace/project")
		applyLive(t, ledger, obs, len(want))
		cp = obs.Checkpoint
		again, err := (Adapter{}).CollectIncremental(ctx, src, cp)
		if err != nil || len(again.Events) != 0 || again.Checkpoint != nil {
			t.Fatalf("unchanged read: events=%d, checkpoint=%t, error=%v", len(again.Events), again.Checkpoint != nil, err)
		}
		full, err := (Adapter{}).Collect(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		applyLive(t, ledger, full, 0)
	}
	step(live211Rows[:2])
	after := readFixture(t, "live-2.11.0/after.jsonl")
	compacted := readFixture(t, "live-2.11.0/compacted.jsonl")
	if !bytes.HasPrefix(after, before) || !bytes.HasPrefix(compacted, after) {
		t.Fatal("the capture states are not appended growth")
	}
	write(t, path, after)
	step(live211Rows[2:3])
	write(t, path, compacted)
	step(live211Rows[3:])

	full, err := (Adapter{}).Collect(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	checkLive(t, full.Events, live211Rows, liveSession, "/workspace/project")
}

// TestLive2110SubagentCountsOnce: the parent log repeats the subagent's tokens as
// a sum in subagent.completed. Only the subagent's own log counts. The sum of both
// logs is the sum of the four requests that the model server answered.
func TestLive2110SubagentCountsOnce(t *testing.T) {
	collectAgent := func(fixture, agent string) []model.UsageEvent {
		src := formatSource(t, readFixture(t, "live-2.11.0/"+fixture))
		src.Meta["agent"] = agent
		obs, err := (Adapter{}).Collect(context.Background(), src)
		if err != nil || obs.Checkpoint == nil {
			t.Fatalf("%s: checkpoint=%t, error=%v", fixture, obs.Checkpoint != nil, err)
		}
		return obs.Events
	}
	main, sub := collectAgent("subagent-main.jsonl", "main"), collectAgent("subagent-agent-0.jsonl", "agent-0")
	checkLive(t, main, []liveRow{
		{liveFlash, 302, 170, 13440, 1798310833249, "8cd97da873af00c4e7542705d8961f779b8b8941275754de504d03f0d6243c4e"},
		{liveFlash, 316, 4, 13696, 1798310836215, "b4d175c135d9aebd9a960f4830610867071ea03fef2ce734956392f33f821ff2"},
	}, "s", "")
	checkLive(t, sub, []liveRow{
		{liveFlash, 5835, 112, 0, 1798310834680, "bd74773f60e31bc70709e081f0cd5fd108ea622a6ca810a7203f97ed2c865a1d"},
		{liveFlash, 205, 4, 5760, 1798310835389, "648356c4d3dceb7054ee6ecee35eb047c5326cc3cebf242b86f272ac89231701"},
	}, "s", "")
	var total int64
	for _, e := range append(main, sub...) {
		total += e.TotalTokens
	}
	if total != 13912+5947+5969+14016 {
		t.Fatalf("total = %d, want the server's 39844", total)
	}
}

// TestLiveModelByWriterVersion reads the same two prompts from three older 2.x
// writers. Each names the model in another place; 2.6.0 does not name it at all.
func TestLiveModelByWriterVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    []liveRow
	}{
		{"2.5.3", []liveRow{ // llm.request before the usage
			{liveFlash, 11820, 39, 1792, 1798310933553, "8719b14169fea11bdc39da9bb7d01a42da6ed525603eb7f363bbd3a9b52cf2ff"},
			{liveFlash, 101, 4, 13568, 1798310934558, "e877879a8fc87d27e5069717285754f268b24b0c99514dd3318cf8af22070010"},
			{liveGLM, 13366, 3, 0, 1798310936878, "89a3fb2fe4624b2a8a3a07d8fa38b56cdd0d8bd47925a53f5e231cdb4bec79a6"},
		}},
		{"2.6.0", []liveRow{ // nowhere
			{"", 10271, 39, 3328, 1798310940775, "e724fcf1771e9d898c1ec27adef5cc28615bcacc93acb1ab418799a357754a9c"},
			{"", 88, 11, 13568, 1798310941672, "6af7fb15220a9303d61b98f319c1caf35b025bd9c920777626bf737ba3a5a4d3"},
			{"", 13365, 3, 0, 1798310944417, "3664d5103bd90a8a8bfb575bc855473824672430031c69cf734aa6eaea2778d1"},
		}},
		{"2.8.0", []liveRow{ // turn.ended.modelSteps
			{liveFlash, 13744, 39, 0, 1798310910334, "b0698a37e2c24e52d3a0952acbdd3022feafe6a153e3129d04d2babc03d224ab"},
			{liveFlash, 105, 4, 13696, 1798310911077, "25b55c4c0104166dccc116d6b7c298cb8ca85008df2fc94127c8957599d05c45"},
			{liveGLM, 13506, 17, 0, 1798310913430, "a96e4c1b04b952e50638aaa37bb9d7290c5a99b22ad6f83854b8ce2cf46ffa2f"},
		}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			obs, err := (Adapter{}).Collect(context.Background(), formatSource(t, readFixture(t, "live-"+tc.version+".jsonl")))
			if err != nil || obs.Checkpoint == nil {
				t.Fatalf("checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
			}
			checkLive(t, obs.Events, tc.want, "s", "")
		})
	}
}

// TestUsageWaitsForItsModel polls after every record of the session. No event may
// reach the ledger without its model, and the polls together must give exactly the
// events of one full read.
func TestUsageWaitsForItsModel(t *testing.T) {
	ctx := context.Background()
	for _, fixture := range []string{"live-2.11.0/compacted.jsonl", "live-2.8.0.jsonl"} {
		t.Run(fixture, func(t *testing.T) {
			body := readFixture(t, fixture)
			src, ledger := formatSource(t, body), openLedger(t)
			full, err := (Adapter{}).Collect(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			var (
				cp   *model.SourceCheckpoint
				got  []model.UsageEvent
				size int
			)
			for _, line := range bytes.SplitAfter(body, []byte("\n")) {
				if len(line) == 0 {
					continue // after the last newline: a rewrite, not growth
				}
				size += len(line)
				write(t, src.Path, body[:size])
				for range 2 { // a second poll without growth must be quiet
					obs, err := (Adapter{}).CollectIncremental(ctx, src, cp)
					if err != nil {
						t.Fatal(err)
					}
					applyLive(t, ledger, obs, len(obs.Events))
					got = append(got, obs.Events...)
					if obs.Checkpoint != nil {
						cp = obs.Checkpoint
					}
				}
			}
			if len(got) != len(full.Events) {
				t.Fatalf("polls gave %d events, a full read %d", len(got), len(full.Events))
			}
			for i, e := range full.Events {
				if got[i].DedupKey != e.DedupKey || got[i].Model != e.Model || e.Model == "" {
					t.Fatalf("event %d: polls %q %s, full read %q %s", i, got[i].Model, got[i].DedupKey, e.Model, e.DedupKey)
				}
			}
		})
	}
}

// TestKilledStepIsNotLost: a process that dies in a tool call never writes
// step.end. Its usage waits, and is stored without a model when the log is old.
func TestKilledStepIsNotLost(t *testing.T) {
	ctx := context.Background()
	body := readFixture(t, "live-2.11.0/before.jsonl")
	cut := bytes.Index(body, []byte(`"type":"usage.record"`))
	cut += bytes.IndexByte(body[cut:], '\n') + 1
	src := formatSource(t, body[:cut])
	fresh, err := (Adapter{}).Collect(ctx, src)
	if err != nil || len(fresh.Events) != 0 || fresh.Checkpoint == nil {
		t.Fatalf("fresh log: events=%d, checkpoint=%t, error=%v", len(fresh.Events), fresh.Checkpoint != nil, err)
	}
	old := time.Now().Add(-2 * pendingAge)
	if err := os.Chtimes(src.Path, old, old); err != nil {
		t.Fatal(err)
	}
	obs, err := (Adapter{}).CollectIncremental(ctx, src, fresh.Checkpoint)
	if err != nil || obs.Checkpoint == nil {
		t.Fatalf("old log: checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
	}
	want := live211Rows[0]
	want.model = ""
	checkLive(t, obs.Events, []liveRow{want}, "s", "")
}

// TestUnreportedCounters covers a provider that leaves out counters. Without cache
// counts the usage is complete and the cache count is zero. Without any count kimi
// writes its own estimate (22141 input for a request of 13717), which is no usage.
func TestUnreportedCounters(t *testing.T) {
	ctx := context.Background()
	body := readFixture(t, "live-2.11.0/cache-unreported.jsonl")
	obs, err := (Adapter{}).Collect(ctx, formatSource(t, body))
	if err != nil || obs.Checkpoint == nil {
		t.Fatalf("no cache count: checkpoint=%t, error=%v", obs.Checkpoint != nil, err)
	}
	checkLive(t, obs.Events, []liveRow{
		{liveFlash, 13717, 3, 0, 1798310858275, "250f568568e28bfed0b501b9678504a44ea9e4538936b4b750242a4dd1be278d"},
	}, "s", "")

	// A renamed or null counter is still format drift, not an omitted one.
	for _, field := range []string{`"cacheRead":5,`, `"inputCacheRead":null,`} {
		bad := bytes.ReplaceAll(body, []byte(`"inputCacheCreation"`), []byte(field+`"inputCacheCreation"`))
		obs, err := (Adapter{}).Collect(ctx, formatSource(t, bad))
		if !errors.Is(err, adapter.ErrSourceFormat) || obs.Checkpoint != nil || len(obs.Events) != 0 {
			t.Fatalf("%s events=%d, checkpoint=%t, error=%v", field, len(obs.Events), obs.Checkpoint != nil, err)
		}
	}

	estimated := readFixture(t, "live-2.11.0/usage-unreported.jsonl")
	if !bytes.Contains(estimated, []byte(`"source":"estimated"`)) {
		t.Fatal("fixture no longer carries an estimate")
	}
	obs, err = (Adapter{}).Collect(ctx, formatSource(t, estimated))
	if err != nil || obs.Checkpoint == nil || len(obs.Events) != 0 {
		t.Fatalf("estimate: events=%d, checkpoint=%t, error=%v", len(obs.Events), obs.Checkpoint != nil, err)
	}
}

// TestLive2110KeepsContentOut plants a marker beside every value of the capture.
func TestLive2110KeepsContentOut(t *testing.T) {
	const marker = "KIMI-2.11-SECRET-MUST-NOT-ESCAPE"
	var planted bytes.Buffer
	for _, line := range bytes.Split(bytes.TrimSpace(readFixture(t, "live-2.11.0/compacted.jsonl")), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		record["content"], record["systemPrompt"] = marker, marker
		if event, ok := record["event"].(map[string]any); ok {
			event["args"], event["part"] = marker, marker
		}
		b, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		planted.Write(append(b, '\n'))
	}
	obs, err := (Adapter{}).Collect(context.Background(), formatSource(t, planted.Bytes()))
	if err != nil || len(obs.Events) != len(live211Rows) {
		t.Fatalf("events=%d, error=%v", len(obs.Events), err)
	}
	if b, err := json.Marshal(obs); err != nil || bytes.Contains(b, []byte(marker)) {
		t.Fatalf("content reached the observation (error=%v)", err)
	}
}
