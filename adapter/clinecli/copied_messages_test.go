package clinecli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The tests in this file change the live 3.0.77 fixture. The nine requests that
// the sessions made have 44064 tokens, whatever happens to clocks and sidecars.
const live3077Total = 44064

// live3077Second installs the second state of the fixture. Then it applies edits.
func live3077Second(t *testing.T) *live3077Replay {
	t.Helper()
	r := &live3077Replay{root: t.TempDir(), cps: map[string]*model.SourceCheckpoint{}, seen: map[string]bool{}}
	r.install(t, "second")
	return r
}

// file returns the path of a file of the session id: its message document with
// messagesSuffix, its sidecar with ".json".
func (r *live3077Replay) file(id, suffix string) string {
	return filepath.Join(r.root, "data", "sessions", id, id+suffix)
}

func (r *live3077Replay) tokens(t *testing.T) int64 {
	t.Helper()
	var n int64
	for _, e := range r.pass(t).Events {
		n += e.TotalTokens
	}
	return n
}

func (r *live3077Replay) wantTotal(t *testing.T, want int64) {
	t.Helper()
	if got := r.tokens(t); got != want {
		t.Errorf("tokens = %d, want %d", got, want)
	}
	if again := r.tokens(t); again != 0 {
		t.Errorf("second pass added %d tokens", again)
	}
}

func replaceIn(t *testing.T, path, old, replacement string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		t.Fatalf("%s does not contain %q", filepath.Base(path), old)
	}
	overwrite(t, path, strings.ReplaceAll(string(b), old, replacement))
}

func overwrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// TestImportWaitsForItsMarker: Cline writes importedFrom after the messages. Until
// then the import counts nothing, and no checkpoint hides the answer that Cline
// gave after the import (5591 tokens).
func TestImportWaitsForItsMarker(t *testing.T) {
	const own = 5591
	for _, tc := range []struct {
		name string
		mode string // origin.mode; before 3.0.62 an import did not set "import"
		side string // the early sidecar, "" for none
		want int64  // before the marker
	}{
		{"no sidecar", "import", "", live3077Total - own},
		{"sidecar without marker", "import", `{"metadata":{}}`, live3077Total - own},
		{"damaged sidecar", "import", `{"metadata":{`, live3077Total - own},
		// Only the ids show the import, so the own answer already counts.
		{"no sidecar, no origin mode", "user", "", live3077Total},
		{"damaged sidecar, no origin mode", "user", `{"metadata":{`, live3077Total},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := live3077Second(t)
			replaceIn(t, r.file(live3077Import, messagesSuffix), `"mode": "import"`, `"mode": "`+tc.mode+`"`)
			side := r.file(live3077Import, ".json")
			rename(t, side, side+".late")
			if tc.side != "" {
				overwrite(t, side, tc.side)
			}
			r.wantTotal(t, tc.want)
			if r.cps[r.file(live3077Import, messagesSuffix)] != nil {
				t.Error("an import without its marker has a checkpoint")
			}
			rename(t, side+".late", side)
			r.wantTotal(t, live3077Total-tc.want)
			if r.cps[r.file(live3077Import, messagesSuffix)] == nil {
				t.Error("a complete import has no checkpoint")
			}
		})
	}
}

// TestClockChangeKeepsOwnMessages: an answer can be older than the session id that
// holds it, when the clock of the machine goes back.
func TestClockChangeKeepsOwnMessages(t *testing.T) {
	t.Run("resumed session", func(t *testing.T) {
		r := live3077Second(t)
		for _, id := range []string{live3077Main, live3077Fork} {
			replaceIn(t, r.file(id, messagesSuffix), "1798310996670", "1798310933103")
		}
		r.wantTotal(t, live3077Total)
	})
	t.Run("fork", func(t *testing.T) {
		r := live3077Second(t)
		replaceIn(t, r.file(live3077Fork, messagesSuffix), "1798311024872", "1798311017000")
		r.wantTotal(t, live3077Total)
	})
	t.Run("import", func(t *testing.T) {
		r := live3077Second(t)
		replaceIn(t, r.file(live3077Import, messagesSuffix), "1798311093137", "1798311076138")
		r.wantTotal(t, live3077Total)
	})
	t.Run("subagent", func(t *testing.T) {
		r := live3077Second(t)
		child := strings.TrimPrefix(live3077Child, live3077Parent+"__")
		doc := filepath.Join(filepath.Dir(r.file(live3077Parent, "")), child+messagesSuffix)
		// All messages of the subagent are older than the id of the parent.
		replaceIn(t, doc, "17983111221", "17983111141")
		replaceIn(t, doc, "1798311122964", "1798311114201")
		r.wantTotal(t, live3077Total)
	})
}

// TestCopiesAreFoundByMessageID: the time of a copied message proves nothing when
// the source session is there.
func TestCopiesAreFoundByMessageID(t *testing.T) {
	for name, ts := range map[string]string{
		"same time as the fork": "1798311017698", "newer than the fork": "1798311020000", "undated": "0",
	} {
		t.Run(name, func(t *testing.T) {
			r := live3077Second(t)
			for _, id := range []string{live3077Main, live3077Fork} {
				replaceIn(t, r.file(id, messagesSuffix), "1798310997699", ts)
			}
			r.wantTotal(t, live3077Total)
		})
	}
	t.Run("restore with an id of its own form", func(t *testing.T) {
		r := live3077Second(t)
		restoredSession(t, r, "custom-session")
		r.wantTotal(t, live3077Total)
	})
	t.Run("imported message newer than the import", func(t *testing.T) {
		r := live3077Second(t)
		replaceIn(t, r.file(live3077Import, messagesSuffix), "1797760805000", "1798311076140")
		r.wantTotal(t, live3077Total)
	})
}

// restoredSession renames the fork to id and gives it the mark that the hub writes
// for a checkpoint restore.
func restoredSession(t *testing.T, r *live3077Replay, id string) {
	t.Helper()
	replaceIn(t, r.file(live3077Fork, messagesSuffix), live3077Fork, id)
	dir := filepath.Dir(r.file(id, ""))
	rename(t, filepath.Dir(r.file(live3077Fork, "")), dir)
	rename(t, filepath.Join(dir, live3077Fork+messagesSuffix), r.file(id, messagesSuffix))
	remove(t, filepath.Join(dir, live3077Fork+".json"))
	overwrite(t, r.file(id, ".json"), `{"started_at":"2026-12-26T18:50:17.698Z",
		"metadata":{"restoredFromSessionId":"`+live3077Main+`"}}`)
}

// TestCopiesWithoutTheirSource: the times decide only when the source document
// cannot, or when Cline recorded no source.
func TestCopiesWithoutTheirSource(t *testing.T) {
	const fromMain = 18929 // the four requests of the source session
	t.Run("deleted source", func(t *testing.T) {
		r := live3077Second(t)
		remove(t, filepath.Dir(r.file(live3077Main, "")))
		r.wantTotal(t, live3077Total-fromMain)
	})
	t.Run("deleted source of a restore with an id of its own form", func(t *testing.T) {
		r := live3077Second(t)
		restoredSession(t, r, "custom-session")
		remove(t, filepath.Dir(r.file(live3077Main, "")))
		r.wantTotal(t, live3077Total-fromMain)
	})
	t.Run("source outside the sessions directory", func(t *testing.T) {
		r := live3077Second(t)
		replaceIn(t, r.file(live3077Fork, ".json"), `"forkedFromSessionId": "`, `"forkedFromSessionId": "../sessions/`)
		r.wantTotal(t, live3077Total)
	})
	t.Run("restore without a mark", func(t *testing.T) {
		r := live3077Second(t)
		overwrite(t, r.file(live3077Fork, ".json"), `{"started_at":"2026-12-26T18:50:17.698Z","metadata":{}}`)
		r.wantTotal(t, live3077Total)
	})
	t.Run("damaged source", func(t *testing.T) {
		r := live3077Second(t)
		doc := r.file(live3077Main, messagesSuffix)
		whole, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		overwrite(t, doc, string(whole[:len(whole)/2]))
		fork := adapter.Source{Tool: model.ToolCline, Path: r.file(live3077Fork, messagesSuffix)}
		obs, err := New().Collect(context.Background(), fork)
		if err != nil {
			t.Fatal(err)
		}
		if len(obs.Events) != 1 || obs.Events[0].MessageID != "msg_oECM8ymH" || obs.Checkpoint != nil {
			t.Errorf("events = %+v, checkpoint = %+v; want the own message and no checkpoint", obs.Events, obs.Checkpoint)
		}
		overwrite(t, doc, string(whole))
		r.wantTotal(t, live3077Total)
	})
}

// TestCheckpointCoversTheSidecar: a changed sidecar leads to a new read, also from
// the checkpoint of an older version, which has no state. The keys stay the same.
func TestCheckpointCoversTheSidecar(t *testing.T) {
	r := live3077Second(t)
	r.wantTotal(t, live3077Total)
	path := r.file(live3077Main, messagesSuffix)
	src := adapter.Source{Tool: model.ToolCline, Path: path}
	read := func(cp *model.SourceCheckpoint) adapter.Observation {
		t.Helper()
		obs, err := New().(adapter.Incremental).CollectIncremental(context.Background(), src, cp)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range obs.Events {
			if !r.seen[e.DedupKey] {
				t.Errorf("new key %s", e.DedupKey)
			}
		}
		return obs
	}
	if obs := read(r.cps[path]); len(obs.Events) != 0 {
		t.Errorf("untouched files gave %d events", len(obs.Events))
	}
	old := *r.cps[path]
	old.State = ""
	if obs := read(&old); len(obs.Events) != 4 || obs.Checkpoint == nil {
		t.Errorf("old checkpoint: %d events, checkpoint %v", len(obs.Events), obs.Checkpoint)
	}
	replaceIn(t, r.file(live3077Main, ".json"), `"status": "completed"`, `"status": "idle"`)
	if obs := read(r.cps[path]); len(obs.Events) != 4 || obs.Checkpoint == nil {
		t.Errorf("changed sidecar: %d events, checkpoint %v", len(obs.Events), obs.Checkpoint)
	}
}

// TestNamedPipesDoNotBlock: an open of a named pipe waits for a writer. A pipe in
// the place of the sidecar or of the source document counts as a missing file.
func TestNamedPipesDoNotBlock(t *testing.T) {
	for name, pipeOf := range map[string]func(r *live3077Replay) string{
		"sidecar":         func(r *live3077Replay) string { return r.file(live3077Fork, ".json") },
		"source document": func(r *live3077Replay) string { return r.file(live3077Main, messagesSuffix) },
	} {
		t.Run(name, func(t *testing.T) {
			r := live3077Second(t)
			pipe := pipeOf(r)
			remove(t, pipe)
			if err := syscall.Mkfifo(pipe, 0o600); err != nil {
				t.Skipf("no named pipes here: %v", err)
			}
			src := adapter.Source{Tool: model.ToolCline, Path: r.file(live3077Fork, messagesSuffix),
				Meta: map[string]string{metaCwd: "/workspace/project"}}
			done := make(chan int, 1)
			go func() {
				obs, _ := New().Collect(context.Background(), src)
				done <- len(obs.Events)
			}()
			select {
			case n := <-done:
				if n != 1 {
					t.Errorf("events = %d, want the own message of the fork", n)
				}
			case <-time.After(5 * time.Second):
				t.Error("the read blocks")
				if f, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					f.Close()
				}
				<-done
			}
		})
	}
}
