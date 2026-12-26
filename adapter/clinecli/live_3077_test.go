package clinecli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The live-3.0.77 fixture is one data directory of Cline CLI 3.0.77, copied at
// two times. "first" holds one session after one prompt. "second" holds the same
// session after a resume, a fork of it with one more prompt, an imported Claude
// Code session with one more prompt, and a session that started one subagent. See
// live-3.0.77.provenance.md. The counters below come from the log of the proxy
// in front of Ollama, not from the adapter.
const (
	live3077Main   = "1798310933104_mo84x"
	live3077Fork   = "1798311017698_qmha3"
	live3077Import = "1797760800000_4RnEx"
	live3077Parent = "1798311114202_mhwln"
	live3077Child  = "1798311114202_mhwln__agent_9583112f-f6d2-488e-95c4-87213a31297e"
)

// live3077Replay collects one installation again and again, as a daemon does.
// It keeps the checkpoints and returns only rows with a new dedup key.
type live3077Replay struct {
	root string
	cps  map[string]*model.SourceCheckpoint
	seen map[string]bool
}

func (r *live3077Replay) install(t *testing.T, state string) {
	t.Helper()
	copyTree(t, filepath.Join("testdata", "live-3.0.77", state, "data"), filepath.Join(r.root, "data"))
	db := filepath.Join(r.root, "data", "db")
	if err := os.RemoveAll(db); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{live3077Main: live3077Main + "/" + live3077Main}
	if state == "second" {
		for _, id := range []string{live3077Fork, live3077Import, live3077Parent} {
			ids[id] = id + "/" + id
		}
		ids[live3077Child] = live3077Parent + "/" + strings.TrimPrefix(live3077Child, live3077Parent+"__")
	}
	var rows [][6]string
	for id, path := range ids {
		rows = append(rows, [6]string{id, filepath.Join(r.root, "data", "sessions", path+messagesSuffix),
			"/workspace/project", "/workspace/project", "openai-compatible", "glm-5.3-flash:cloud"})
	}
	writeIndex(t, db, rows)
}

func (r *live3077Replay) pass(t *testing.T) adapter.Observation {
	t.Helper()
	var fresh adapter.Observation
	for _, src := range discover(t, r.root) {
		obs, err := New().(adapter.Incremental).CollectIncremental(context.Background(), src, r.cps[src.Path])
		if err != nil {
			t.Fatal(err)
		}
		if obs.Checkpoint != nil {
			r.cps[src.Path] = obs.Checkpoint
		}
		for _, e := range obs.Events {
			if !r.seen[e.DedupKey] {
				r.seen[e.DedupKey] = true
				fresh.Events = append(fresh.Events, e)
			}
		}
		for _, a := range obs.Activity {
			if !r.seen[a.DedupKey] {
				r.seen[a.DedupKey] = true
				fresh.Activity = append(fresh.Activity, a)
			}
		}
	}
	return fresh
}

func TestLive3077Replay(t *testing.T) {
	// input includes the cached tokens, as Ollama and Cline report it.
	event := func(session, agent, id string, ms, input, output, cached int64) model.UsageEvent {
		return model.UsageEvent{
			Tool: model.ToolCline, Model: "glm-5.3-flash:cloud", Provider: "openai-compatible",
			SessionID: session, Project: "/workspace/project", EventTime: time.UnixMilli(ms).UTC(),
			InputTokens: input - cached, OutputTokens: output, CacheReadTokens: cached,
			TotalTokens: input + output, MessageID: id,
			DedupKey: "cline|" + session + "|" + agent + "|" + id, Kind: model.KindUsage,
		}
	}
	call := func(e model.UsageEvent, name, id string) model.ActivityEvent {
		return model.ActivityEvent{
			Tool: model.ToolCline, Kind: model.ActivityTool, Name: name, SessionID: e.SessionID,
			Project: e.Project, Model: e.Model, EventTime: e.EventTime, UsageDedupKey: e.DedupKey,
			MessageID: e.MessageID, CallsInTurn: 1, DedupKey: e.DedupKey + "|call|" + id,
		}
	}
	read := event(live3077Main, "lead", "msg_TZsGINhG", 1798310934424, 2967, 207, 0)
	answer := event(live3077Main, "lead", "msg_EyB9-xdN", 1798310935586, 3273, 95, 2816)
	resumed := event(live3077Main, "lead", "msg_7-Ersqwh", 1798310996670, 5924, 195, 0)
	spawn := event(live3077Parent, "lead", "msg_s5tdpYKs", 1798311121902, 5442, 86, 0)

	check := func(name string, got adapter.Observation, events []model.UsageEvent, calls []model.ActivityEvent) {
		t.Helper()
		gotEvents, gotCalls := map[string]model.UsageEvent{}, map[string]model.ActivityEvent{}
		for _, e := range got.Events {
			e.SourcePath, e.Raw = "", ""
			gotEvents[e.DedupKey] = e
		}
		for _, a := range got.Activity {
			a.SourcePath = ""
			gotCalls[a.DedupKey] = a
		}
		wantEvents, wantCalls := map[string]model.UsageEvent{}, map[string]model.ActivityEvent{}
		for _, e := range events {
			wantEvents[e.DedupKey] = e
		}
		for _, a := range calls {
			wantCalls[a.DedupKey] = a
		}
		if !reflect.DeepEqual(gotEvents, wantEvents) {
			t.Errorf("%s events:\n got %+v\nwant %+v", name, gotEvents, wantEvents)
		}
		if !reflect.DeepEqual(gotCalls, wantCalls) {
			t.Errorf("%s activity:\n got %+v\nwant %+v", name, gotCalls, wantCalls)
		}
	}

	r := &live3077Replay{root: t.TempDir(), cps: map[string]*model.SourceCheckpoint{}, seen: map[string]bool{}}
	r.install(t, "first")
	check("first", r.pass(t), []model.UsageEvent{read, answer}, []model.ActivityEvent{
		call(read, "read_files", "call_6xgmb9wf"), call(answer, "submit_and_exit", "call_hxg0t5qu"),
	})
	check("first again", r.pass(t), nil, nil)

	r.install(t, "second")
	second := r.pass(t)
	check("second", second, []model.UsageEvent{
		resumed,
		event(live3077Main, "lead", "msg_Ec2DZ4_O", 1798310997699, 6265, 3, 5760),
		event(live3077Fork, "lead", "msg_oECM8ymH", 1798311024872, 6282, 36, 6016),
		event(live3077Import, "lead", "msg_U6SiOx3v", 1798311093137, 5535, 56, 0),
		spawn,
		event(live3077Child, "subagent", "msg_wrR9952t", 1798311122964, 2133, 3, 0),
		event(live3077Parent, "lead", "msg_6f_yBzoa", 1798311124106, 5559, 3, 5248),
	}, []model.ActivityEvent{
		call(resumed, "submit_and_exit", "call_tmaq4vy9"), call(spawn, "spawn_agent", "call_u2onowb8"),
	})
	check("second again", r.pass(t), nil, nil)

	// The sum of the nine requests in the proxy log. The copied messages in the
	// fork hold 18929 more tokens, and the imported messages hold 2116 more.
	total := read.TotalTokens + answer.TotalTokens
	for _, e := range second.Events {
		total += e.TotalTokens
	}
	if total != 44064 {
		t.Errorf("total = %d, want 44064", total)
	}
}

// TestCopiedMessagesAreNotCounted covers the ways in which a message can be in a
// session that did not pay for it.
func TestCopiedMessagesAreNotCounted(t *testing.T) {
	const doc = `{"sessionId":"%ID%","agent":"lead","updated_at":"2026-12-26T19:00:00.000Z",
		"origin":{"mode":"%MODE%"},"messages":[
		{"id":"old","role":"assistant","ts":1797760802000,"metrics":{"inputTokens":10,"outputTokens":1},
		 "content":[{"type":"tool_use","id":"c1","name":"Read"}]},
		{"id":"undated","role":"assistant","metrics":{"inputTokens":10,"outputTokens":1}},
		{"id":"new","role":"assistant","ts":1798311093137,"metrics":{"inputTokens":10,"outputTokens":1}}]}`
	const marker = `{"metadata":{"importedFrom":{"importedAt":"2026-12-26T18:51:16.139Z"}}}`
	for _, tc := range []struct{ name, id, mode, sidecar, want string }{
		{"fork or restore", "1798311017698_abcde", "user", `{}`, "undated new"},
		{"import", "1797760800000_abcde", "import", marker, "new"},
		// Before 3.0.62 an import did not set the origin mode.
		{"import without origin", "1797760800000_abcde", "user", marker, "new"},
		{"import that is not complete", "1797760800000_abcde", "import", `{}`, ""},
		{"fork of an import", "1798311017698_abcde", "import", marker, "new"},
		{"own session", "1797760800000_abcde", "user", `{}`, "old undated new"},
		{"id without a time", "custom-session", "user", `{}`, "old undated new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "sessions", tc.id)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.id+messagesSuffix)
			body := strings.NewReplacer("%ID%", tc.id, "%MODE%", tc.mode).Replace(doc)
			for name, text := range map[string]string{path: body, filepath.Join(dir, tc.id+".json"): tc.sidecar} {
				if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			obs, err := New().Collect(context.Background(), adapter.Source{Tool: model.ToolCline, Path: path})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range obs.Events {
				got = append(got, e.MessageID)
			}
			if s := strings.Join(got, " "); s != tc.want {
				t.Errorf("counted %q, want %q", s, tc.want)
			}
			if wantCall := strings.Contains(tc.want, "old"); (len(obs.Activity) == 1) != wantCall {
				t.Errorf("activity = %d rows, want the copied call: %v", len(obs.Activity), wantCall)
			}
		})
	}
}
