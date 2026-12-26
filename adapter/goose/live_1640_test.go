package goose

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// TestLive1640Replay replays one Goose 1.64.0 session with schema version 18:
// the state after a turn with one tool call, then the rows of a second turn. The
// counters come from the log of the proxy in front of Ollama. Ollama and Goose
// both report an input that includes the cached tokens.
//
// This version also writes the usage of each request into messages.metadata_json.
// That is a copy of the ledger row, so the exact totals here show that it is not
// counted a second time.
func TestLive1640Replay(t *testing.T) {
	const session = "20261226_1"
	path := buildDBFrom(t, t.TempDir(), filepath.Join("testdata", "live-1.64.0-first.sql"))
	src := adapter.Source{Tool: model.ToolGoose, Class: model.EventLevel, Path: path}

	event := func(sec, input, output, cached int64, key string) model.UsageEvent {
		return model.UsageEvent{
			Tool: model.ToolGoose, Model: "glm-5.3-flash", Provider: "ollama",
			SessionID: session, Project: "/workspace/project", EventTime: time.Unix(sec, 0).UTC(),
			InputTokens: input - cached, OutputTokens: output, CacheReadTokens: cached,
			TotalTokens: input + output, DedupKey: key, Kind: model.KindUsage,
		}
	}
	read := func(name string, cp *model.SourceCheckpoint, events []model.UsageEvent, calls []model.ActivityEvent) *model.SourceCheckpoint {
		t.Helper()
		obs, err := New().(adapter.Incremental).CollectIncremental(context.Background(), src, cp)
		if err != nil {
			t.Fatal(err)
		}
		for i := range obs.Events {
			if _, known := obs.Events[i].Cost(); known || obs.Events[i].PriceSource != "" {
				t.Errorf("%s: event %d has a cost, but goose wrote none", name, i)
			}
			obs.Events[i].SourcePath, obs.Events[i].Raw = "", ""
		}
		for i := range obs.Activity {
			obs.Activity[i].SourcePath = ""
		}
		if len(obs.Events) != len(events) || (len(events) > 0 && !reflect.DeepEqual(obs.Events, events)) {
			t.Errorf("%s events:\n got %+v\nwant %+v", name, obs.Events, events)
		}
		if len(obs.Activity) != len(calls) || (len(calls) > 0 && !reflect.DeepEqual(obs.Activity, calls)) {
			t.Errorf("%s activity:\n got %+v\nwant %+v", name, obs.Activity, calls)
		}
		return obs.Checkpoint
	}

	firstTurn := []model.UsageEvent{
		event(1798310758, 1834, 13, 0, "goose|20261226_1|1|1798310758"),
		event(1798310759, 1856, 11, 1664, "goose|20261226_1|2|1798310759"),
	}
	secondTurn := []model.UsageEvent{
		event(1798310766, 1995, 3, 1664, "goose|20261226_1|3|1798310766"),
	}
	calls := []model.ActivityEvent{{
		Tool: model.ToolGoose, Kind: model.ActivityTool, Name: "developer__shell",
		SessionID: session, Project: "/workspace/project", EventTime: time.Unix(1798310758, 0).UTC(),
		MessageID: "chatcmpl-RNCBAEHQNVST6UQXAEZFVJIKWU", CallsInTurn: 1,
		DedupKey: "goose|call|20261226_1|3|0",
	}}

	cp := read("first", nil, firstTurn, calls)
	if cp == nil {
		t.Fatal("first read has no checkpoint")
	}
	read("first again", cp, nil, nil)

	growth, err := os.ReadFile(filepath.Join("testdata", "live-1.64.0-growth.sql"))
	if err != nil {
		t.Fatal(err)
	}
	writeRows(t, path, string(growth))
	cp = read("second", cp, secondTurn, nil)
	if cp == nil {
		t.Fatal("second read has no checkpoint")
	}
	read("second again", cp, nil, nil)
	read("fresh import", nil, append(firstTurn, secondTurn...), calls)
}
