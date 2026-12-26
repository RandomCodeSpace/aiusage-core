package goose

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// The four states of the live capture. Each file after the first one holds only
// the changes. The program made three real tool calls: in rows 3, 15 and 27.
var copiedCallsSteps = []string{"1-start", "2-fork", "3-edit", "4-fork-edit"}

func copiedCallsFile(step string) string {
	return filepath.Join("testdata", "copied-calls-1.64.0-"+step+".sql")
}

func applyStep(t *testing.T, path, step string) {
	t.Helper()
	b, err := os.ReadFile(copiedCallsFile(step))
	if err != nil {
		t.Fatal(err)
	}
	writeRows(t, path, string(b))
}

// poll reads the source once and checks the keys of the tool calls.
func poll(t *testing.T, path string, cp *model.SourceCheckpoint, want ...string) adapter.Observation {
	t.Helper()
	src := adapter.Source{Tool: model.ToolGoose, Class: model.EventLevel, Path: path}
	obs, err := New().(adapter.Incremental).CollectIncremental(context.Background(), src, cp)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range obs.Activity {
		got = append(got, a.DedupKey)
	}
	if !slices.Equal(got, want) {
		t.Errorf("calls:\n got %v\nwant %v", got, want)
	}
	if obs.Checkpoint == nil {
		obs.Checkpoint = cp // an untouched database keeps the stored checkpoint
	}
	return obs
}

// liveLedger is input, output and cached tokens per request, from the log of the
// proxy in front of Ollama. The input includes the cached tokens.
var liveLedger = [][3]int64{
	{1834, 13, 0}, {1856, 3, 1664}, // first session
	{1991, 13, 1664}, {2013, 3, 1792}, // fork
	{1991, 68, 1664}, {2068, 18, 1792}, // first session after the edit
}

func checkLedger(t *testing.T, events []model.UsageEvent, want [][3]int64) {
	t.Helper()
	var got [][3]int64
	for _, e := range events {
		got = append(got, [3]int64{e.InputTokens + e.CacheReadTokens, e.OutputTokens, e.CacheReadTokens})
	}
	if !slices.Equal(got, want) {
		t.Errorf("usage:\n got %v\nwant %v", got, want)
	}
}

// TestLiveCopiedCallsReplay polls after each step of the live capture. A fork and
// an edit write old calls again; only the new call of each step counts.
func TestLiveCopiedCallsReplay(t *testing.T) {
	path := buildDBFrom(t, t.TempDir(), copiedCallsFile(copiedCallsSteps[0]))
	obs := poll(t, path, nil, "goose|call|20261226_1|3|0")
	checkLedger(t, obs.Events, liveLedger[:2])
	poll(t, path, obs.Checkpoint)

	applyStep(t, path, "2-fork")
	obs = poll(t, path, obs.Checkpoint, "goose|call|20261226_2|15|0")
	checkLedger(t, obs.Events, liveLedger[2:4])

	applyStep(t, path, "3-edit")
	obs = poll(t, path, obs.Checkpoint, "goose|call|20261226_1|27|0")
	checkLedger(t, obs.Events, liveLedger[4:])

	applyStep(t, path, "4-fork-edit")
	obs = poll(t, path, obs.Checkpoint)
	checkLedger(t, obs.Events, nil)
	poll(t, path, obs.Checkpoint)
}

// TestLiveCopiedCallsLatePoll reads the last state in one pass: with no
// checkpoint, and with a checkpoint from the first state.
func TestLiveCopiedCallsLatePoll(t *testing.T) {
	path := buildDBFrom(t, t.TempDir(), copiedCallsFile(copiedCallsSteps[0]))
	first := poll(t, path, nil, "goose|call|20261226_1|3|0")
	for _, step := range copiedCallsSteps[1:] {
		applyStep(t, path, step)
	}
	late := poll(t, path, first.Checkpoint, "goose|call|20261226_2|15|0", "goose|call|20261226_1|27|0")
	checkLedger(t, late.Events, liveLedger[2:])

	fresh := poll(t, path, nil,
		"goose|call|20261226_2|15|0", "goose|call|20261226_1|21|0", "goose|call|20261226_1|27|0")
	checkLedger(t, fresh.Events, liveLedger)
}

// TestLiveCopiedCallsAfterUpgrade continues with one late poll after each step. The
// checkpoint has the format of the older version. No old call may come back under
// a new key.
func TestLiveCopiedCallsAfterUpgrade(t *testing.T) {
	want := [][]string{
		{"goose|call|20261226_1|3|0"},
		{"goose|call|20261226_2|15|0"},
		{"goose|call|20261226_1|27|0"},
		nil,
	}
	for at := range copiedCallsSteps {
		t.Run(copiedCallsSteps[at], func(t *testing.T) {
			path := buildDBFrom(t, t.TempDir(), copiedCallsFile(copiedCallsSteps[0]))
			cp := poll(t, path, nil, want[0]...).Checkpoint
			for i := 1; i <= at; i++ {
				applyStep(t, path, copiedCallsSteps[i])
				cp = poll(t, path, cp, want[i]...).Checkpoint
			}
			poll(t, path, cp)
			var rest []string
			for i := at + 1; i < len(copiedCallsSteps); i++ {
				applyStep(t, path, copiedCallsSteps[i])
				rest = append(rest, want[i]...)
			}
			poll(t, path, cp, rest...)
		})
	}
}

// session and call write the rows that goose writes; times are Unix seconds.
func session(id string, created int64) string {
	return fmt.Sprintf(`INSERT INTO sessions (id, working_dir, created_at)
		VALUES ('%s', '/workspace/project', datetime(%d, 'unixepoch'));`, id, created)
}

func call(row int, message, session string, at int64) string {
	return fmt.Sprintf(`INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp)
		VALUES (%d, '%s', '%s', 'assistant',
		'[{"type":"toolRequest","id":"call_0","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}}}]', %d);`,
		row, message, session, at)
}

// newCall adds the ledger row that goose writes after a message. The copies of a
// fork or an edit have none.
func newCall(row int, message, session string, at int64) string {
	return call(row, message, session, at) + fmt.Sprintf(`INSERT INTO usage_ledger
		(session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens)
		VALUES ('%s', %d, 'm', 10, 1, 11);`, session, at)
}

// emptyDB has the live schema and no sessions.
func emptyDB(t *testing.T) string {
	t.Helper()
	path := buildDBFrom(t, t.TempDir(), copiedCallsFile(copiedCallsSteps[0]))
	writeRows(t, path, "DELETE FROM messages; DELETE FROM usage_ledger; DELETE FROM sessions;")
	return path
}

// TestEqualCallsAllCount has real calls that look the same. Tool name, request id
// and even the message id are not proof of a copy.
func TestEqualCallsAllCount(t *testing.T) {
	path := emptyDB(t)
	writeRows(t, path, session("s1", 1000)+session("s2", 1500)+
		call(101, "chatcmpl-1", "s1", 1010)+call(102, "chatcmpl-2", "s1", 1010)+
		call(103, "chatcmpl-1", "s1", 1010)+
		call(104, "chatcmpl-1", "s2", 1510)) // the same short message id
	cp := poll(t, path, nil, "goose|call|s1|101|0", "goose|call|s1|102|0",
		"goose|call|s1|103|0", "goose|call|s2|104|0").Checkpoint

	// The same second as the last call that was read, in a session with old rows.
	// Sessions s1 and s2 also run at the same time.
	writeRows(t, path, call(105, "chatcmpl-3", "s1", 1510)+call(106, "chatcmpl-1", "s1", 1510)+
		call(107, "chatcmpl-4", "s2", 1510))
	poll(t, path, cp, "goose|call|s1|105|0", "goose|call|s1|106|0", "goose|call|s2|107|0")
}

// TestCallsAroundEdits checks the calls that a poll has not seen before an edit,
// a second edit, an edit that removes all calls, and a fork of a fork.
func TestCallsAroundEdits(t *testing.T) {
	path := emptyDB(t)
	writeRows(t, path, session("s1", 1000)+newCall(101, "m1", "s1", 1010))
	cp := poll(t, path, nil, "goose|call|s1|101|0").Checkpoint

	// Call m2 came after the poll. Then the edit wrote both calls again.
	writeRows(t, path, "DELETE FROM messages;"+call(103, "m1", "s1", 1010)+newCall(104, "m2", "s1", 1020))
	cp = poll(t, path, cp, "goose|call|s1|104|0").Checkpoint

	writeRows(t, path, "DELETE FROM messages;"+call(105, "m1", "s1", 1010)+call(106, "m2", "s1", 1020)+
		newCall(107, "m3", "s1", 1030))
	cp = poll(t, path, cp, "goose|call|s1|107|0").Checkpoint

	writeRows(t, path, session("s2", 1040)+call(108, "m1", "s2", 1010)+call(109, "m2", "s2", 1020)+
		session("s3", 1050)+call(110, "m1", "s3", 1010)+newCall(111, "m4", "s3", 1060))
	cp = poll(t, path, cp, "goose|call|s3|111|0").Checkpoint

	// An edit of the fork. Then its first session goes away.
	writeRows(t, path, "DELETE FROM messages WHERE session_id = 's2';"+
		call(112, "m1", "s2", 1010)+call(113, "m2", "s2", 1020)+newCall(114, "m5", "s2", 1070))
	cp = poll(t, path, cp, "goose|call|s2|114|0").Checkpoint

	// Goose can use the id of a deleted session again.
	writeRows(t, path, "DELETE FROM messages WHERE session_id = 's1'; DELETE FROM sessions WHERE id = 's1';"+
		session("s1", 1080)+newCall(115, "m6", "s1", 1090))
	poll(t, path, cp, "goose|call|s1|115|0")
}

// TestEditOfImportedMessages: an imported message has its time in milliseconds, but
// the ledger always has seconds.
func TestEditOfImportedMessages(t *testing.T) {
	const at = 1798313789
	path := emptyDB(t)
	inMillis := func(row int) string {
		return fmt.Sprintf(`UPDATE messages SET created_timestamp = %d WHERE id = %d;`, int64(at)*1000, row)
	}
	writeRows(t, path, session("s1", at-10)+newCall(101, "m1", "s1", at)+inMillis(101))
	cp := poll(t, path, nil, "goose|call|s1|101|0").Checkpoint
	writeRows(t, path, "DELETE FROM messages;"+call(102, "m1", "s1", at)+inMillis(102)+newCall(103, "m2", "s1", at+5))
	poll(t, path, cp, "goose|call|s1|103|0")
}

// TestReusedMessageIDIsNotACopy: a provider can give two answers the same id in the
// second in which the later session starts. Different tool requests are proof of
// two calls. A copy whose original got a generated title after the fork is still a
// copy, because the requests are the same.
func TestReusedMessageIDIsNotACopy(t *testing.T) {
	path := emptyDB(t)
	other := strings.Replace(call(102, "x", "s2", 1010), `"name":"shell"`, `"name":"read"`, 1)
	otherID := strings.Replace(call(103, "x", "s3", 1010), "call_0", "call_1", 1)
	writeRows(t, path, session("s1", 1000)+session("s2", 1010)+session("s3", 1010)+session("s4", 1010)+
		call(101, "x", "s1", 1010)+other+otherID+call(104, "x", "s4", 1010)+
		`UPDATE messages SET content_json = json_set(content_json, '$[0]._meta',
			json('{"goose.toolSummary.title":"redacted"}')) WHERE id = 101;`)
	poll(t, path, nil, "goose|call|s1|101|0", "goose|call|s2|102|0", "goose|call|s3|103|0")
}

// TestManyMessagesWithOneID: the search for copies must not grow with the square of
// the number of messages that share an id.
func TestManyMessagesWithOneID(t *testing.T) {
	const n = 5000
	path := emptyDB(t)
	writeRows(t, path, session("s1", 1000)+session("s2", 1000)+manyCalls("s1", n)+manyCalls("s2", n))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	obs, err := New().Collect(ctx, adapter.Source{Tool: model.ToolGoose, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Activity) != n {
		t.Errorf("calls = %d, want the %d of the first session", len(obs.Activity), n)
	}
}

// manyCalls adds n messages with the id x to a session.
func manyCalls(session string, n int) string {
	return fmt.Sprintf(`WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM i WHERE n < %d)
		INSERT INTO messages (message_id, session_id, role, content_json, created_timestamp)
		SELECT 'x', '%s', 'assistant',
		'[{"type":"toolRequest","id":"call_' || n || '","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}}}]', 900
		FROM i;`, n, session)
}
