package all_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/agy"
	"github.com/RandomCodeSpace/aiusage-core/adapter/claudecode"
	"github.com/RandomCodeSpace/aiusage-core/adapter/clinecli"
	"github.com/RandomCodeSpace/aiusage-core/adapter/codex"
	"github.com/RandomCodeSpace/aiusage-core/adapter/copilot"
	"github.com/RandomCodeSpace/aiusage-core/adapter/crush"
	"github.com/RandomCodeSpace/aiusage-core/adapter/dsh"
	"github.com/RandomCodeSpace/aiusage-core/adapter/goose"
	"github.com/RandomCodeSpace/aiusage-core/adapter/hermes"
	"github.com/RandomCodeSpace/aiusage-core/adapter/kimicode"
	"github.com/RandomCodeSpace/aiusage-core/adapter/opencode"
	"github.com/RandomCodeSpace/aiusage-core/adapter/pi"
	"github.com/RandomCodeSpace/aiusage-core/adapter/qwencode"
	"github.com/RandomCodeSpace/aiusage-core/adapter/reasonix"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

const benchAdapterRows = 2000

func mustWrite(tb testing.TB, path, body string) {
	tb.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		tb.Fatal(err)
	}
}

func mustSeedSQLite(tb testing.TB, path string, fn func(*sql.Tx) error) {
	tb.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		tb.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=OFF;`); err != nil {
		tb.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		tb.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}

func benchAdapter(b *testing.B, name string, ad adapter.Adapter, cfg adapter.DiscoverConfig, wantMin int) {
	ctx := context.Background()
	srcs, err := ad.Discover(ctx, cfg)
	if err != nil || len(srcs) == 0 {
		b.Fatalf("%s discover: srcs=%d err=%v", name, len(srcs), err)
	}
	inc := ad.(adapter.Incremental)
	cps := make([]*model.SourceCheckpoint, len(srcs))
	totalGot := 0
	for i, s := range srcs {
		obs, err := inc.CollectIncremental(ctx, s, nil)
		if err != nil {
			b.Fatalf("%s warmup collect: %v", name, err)
		}
		totalGot += len(obs.Events) + len(obs.Snapshots)
		cps[i] = obs.Checkpoint
	}
	if totalGot < wantMin {
		b.Fatalf("%s fixture emitted %d records, want >= %d", name, totalGot, wantMin)
	}

	b.Run(name+"/cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			n := 0
			for _, s := range srcs {
				obs, err := ad.Collect(ctx, s)
				if err != nil {
					b.Fatal(err)
				}
				n += len(obs.Events) + len(obs.Snapshots)
			}
			if n < wantMin {
				b.Fatalf("cold got %d", n)
			}
		}
	})

	b.Run(name+"/unchanged", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for i, s := range srcs {
				obs, err := inc.CollectIncremental(ctx, s, cps[i])
				if err != nil {
					b.Fatal(err)
				}
				if len(obs.Events) != 0 || len(obs.Snapshots) != 0 {
					b.Fatalf("unchanged emitted events=%d snaps=%d", len(obs.Events), len(obs.Snapshots))
				}
			}
		}
	})
}

func BenchmarkAdapters(b *testing.B) {
	root := b.TempDir()

	// 1. claudecode
	ccDir := filepath.Join(root, "claudecode")
	for f := 0; f < 10; f++ {
		var sb strings.Builder
		for i := 0; i < benchAdapterRows/10; i++ {
			id := f*(benchAdapterRows/10) + i
			fmt.Fprintf(&sb, `{"type":"user","timestamp":"2026-08-16T10:%02d:%02dZ","message":{"role":"user","content":"prompt %d"}}`+"\n", (id/60)%60, id%60, id)
			fmt.Fprintf(&sb, `{"type":"assistant","timestamp":"2026-08-16T10:%02d:%02dZ","cwd":"/work/repo","sessionId":"s%d","requestId":"r%d","message":{"id":"m%d","model":"claude-sonnet-4-6","usage":{"input_tokens":800,"output_tokens":200,"cache_creation_input_tokens":100,"cache_read_input_tokens":4000},"content":[{"type":"tool_use","id":"t%d","name":"Read","input":{}}]}}`+"\n",
				(id/60)%60, id%60, f, id, id, id)
		}
		mustWrite(b, filepath.Join(ccDir, "projects", "work-repo", fmt.Sprintf("sess-%02d.jsonl", f)), sb.String())
	}
	benchAdapter(b, "claudecode", claudecode.New(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolClaudeCode: ccDir}}, benchAdapterRows)

	// 2. codex
	codexDir := filepath.Join(root, "codex")
	{
		var sb strings.Builder
		sb.WriteString(`{"type":"turn_context","payload":{"model":"gpt-5-codex","cwd":"/work/repo"}}` + "\n")
		for i := 1; i <= benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"type":"event_msg","timestamp":"2026-08-16T10:%02d:%02dZ","payload":{"type":"agent_reasoning","text":"noise"}}`+"\n", (i/60)%60, i%60)
			fmt.Fprintf(&sb, `{"type":"event_msg","timestamp":"2026-08-16T10:%02d:%02dZ","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}}}}`+"\n",
				(i/60)%60, i%60, i*1000, i*400, i*200, i*50, i*1200)
		}
		mustWrite(b, filepath.Join(codexDir, "sessions", "2026", "rollout-bench.jsonl"), sb.String())
	}
	b.Setenv(codex.HomeEnv, codexDir)
	benchAdapter(b, "codex", codex.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 3. copilot
	copDir := filepath.Join(root, "copilot")
	{
		var sb strings.Builder
		for i := 0; i < benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"type":"metric","name":"gen_ai.client.token.usage","dataPoints":[{"value":%d}]}`+"\n", i)
			fmt.Fprintf(&sb, `{"type":"span","traceId":"tr%d","spanId":"sp%d","name":"chat claude-sonnet-4-6","endTime":[%d,0],"attributes":{"gen_ai.operation.name":"chat","gen_ai.response.model":"claude-sonnet-4-6","gen_ai.conversation.id":"c1","gen_ai.usage.input_tokens":500,"gen_ai.usage.output_tokens":150,"gen_ai.usage.cache_read.input_tokens":2000}}`+"\n",
				i, i, 1786855000+i)
		}
		mustWrite(b, filepath.Join(copDir, ".copilot", "otel", "export.jsonl"), sb.String())
	}
	b.Setenv(copilot.ExporterEnv, "")
	benchAdapter(b, "copilot", copilot.New(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolCopilot: copDir}}, benchAdapterRows)

	// 4. dsh
	dshDir := filepath.Join(root, "dsh")
	{
		var sb strings.Builder
		sb.WriteString(`{"type":"session","version":0,"id":"sess-bench","createdAt":1786855856286,"cwd":"/work/repo","delegationDepth":0}` + "\n")
		for i := 1; i <= benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"type":"assistant/message","seq":%d,"time":%d,"data":{"turn":%d,"step":1,"message":{"role":"assistant","content":[],"source":{"kind":"model","provider":"openai","model":"gpt-5"},"id":"msg-%d"},"usage":{"inputTokens":900,"outputTokens":100,"cacheReadTokens":300}}}`+"\n",
				i*2, 1786855857000+int64(i*1000), i, i)
		}
		mustWrite(b, filepath.Join(dshDir, "sessions", "proj-a", "sess-bench", "session.jsonl"), sb.String())
	}
	b.Setenv(dsh.HomeEnv, dshDir)
	benchAdapter(b, "dsh", dsh.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 5. pi
	piDir := filepath.Join(root, "pi")
	{
		var sb strings.Builder
		sb.WriteString(`{"type":"session","version":3,"timestamp":"2026-09-12T16:07:21.917Z","id":"pi-sess-1","cwd":"/work/repo"}` + "\n")
		for i := 0; i < benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"type":"message","timestamp":"2026-09-12T16:%02d:%02dZ","id":"m%d","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-4-6","timestamp":%d,"usage":{"input":500,"output":100,"cacheRead":200,"cacheWrite":50,"totalTokens":850,"cost":{"total":0.004}}}}`+"\n",
				(i/60)%60, i%60, i, 1789229243000+int64(i*1000))
		}
		mustWrite(b, filepath.Join(piDir, "sessions", "proj", "pi-sess-1.jsonl"), sb.String())
	}
	b.Setenv(pi.AgentDirEnv, piDir)
	b.Setenv(pi.SessionDirEnv, "")
	benchAdapter(b, "pi_jsonl", pi.NewPi(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 6. kimicode
	kimiDir := filepath.Join(root, "kimicode")
	{
		var sb strings.Builder
		sb.WriteString(`{"type":"metadata","protocol_version":"1.5","created_at":1786853352690}` + "\n")
		for i := 0; i < benchAdapterRows; i++ {
			ts := 1786853353000 + int64(i*1000)
			fmt.Fprintf(&sb, `{"type":"llm.request","kind":"loop","provider":"openai","model":"gpt-5","modelAlias":"default","turnStep":"%d.1","time":%d}`+"\n", i, ts)
			fmt.Fprintf(&sb, `{"type":"usage.record","model":"default","usage":{"inputOther":1000,"output":120,"inputCacheRead":500,"inputCacheCreation":0},"usageScope":"turn","time":%d}`+"\n", ts+500)
		}
		mustWrite(b, filepath.Join(kimiDir, "sessions", "wd_1", "sess_1", "agents", "main", "wire.jsonl"), sb.String())
	}
	b.Setenv(kimicode.HomeEnv, kimiDir)
	benchAdapter(b, "kimicode", kimicode.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 7. clinecli
	clineDir := filepath.Join(root, "clinecli")
	for f := 0; f < 10; f++ {
		sessID := fmt.Sprintf("1786853448%03d_bench", f)
		var sb strings.Builder
		fmt.Fprintf(&sb, `{"version":1,"updated_at":"2026-08-16T04:10:48Z","agent":"lead","sessionId":"%s","messages":[`, sessID)
		for i := 0; i < benchAdapterRows/10; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":"msg_%08d","role":"assistant","ts":%d,"modelInfo":{"id":"claude-sonnet-4-6","provider":"anthropic"},"metrics":{"inputTokens":900,"outputTokens":100,"cacheReadTokens":300,"cacheWriteTokens":50}}`,
				i, 1786853449000+int64(i*1000))
		}
		sb.WriteString(`]}`)
		mustWrite(b, filepath.Join(clineDir, "data", "sessions", sessID, sessID+".messages.json"), sb.String())
	}
	b.Setenv(clinecli.DirEnv, clineDir)
	b.Setenv(clinecli.DataDirEnv, "")
	b.Setenv(clinecli.SessionDataDirEnv, "")
	b.Setenv(clinecli.DBDataDirEnv, "")
	benchAdapter(b, "clinecli", clinecli.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 8. qwencode
	qwenDir := filepath.Join(root, "qwencode")
	{
		var sb strings.Builder
		for i := 0; i < benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"schemaVersion":1,"id":"q-%06d","timestamp":"2026-08-16T04:%02d:%02d.100Z","sessionId":"qs1","model":"qwen3-coder","authType":"openai","source":"main","inputTokens":2000,"outputTokens":150,"cachedTokens":500,"thoughtsTokens":30,"totalTokens":2150}`+"\n",
				i, (i/60)%60, i%60)
		}
		mustWrite(b, filepath.Join(qwenDir, "usage", "token-usage-2026-08.jsonl"), sb.String())
	}
	b.Setenv(qwencode.RuntimeDirEnv, "")
	b.Setenv(qwencode.HomeEnv, "")
	benchAdapter(b, "qwencode", qwencode.New(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolQwenCode: qwenDir}}, benchAdapterRows)

	// 9. reasonix
	rxDir := filepath.Join(root, "reasonix")
	{
		var sb strings.Builder
		for i := 0; i < benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"ts":"2026-08-16T04:%02d:%02d.%09dZ","model":"openai/gpt-5","source":"cli","prompt":1500,"completion":200,"cache_hit":400,"cache_miss":1100,"total":1700,"requests":1,"usage_source":"executor","cost_complete":false}`+"\n",
				(i/60)%60, i%60, i+1)
		}
		mustWrite(b, filepath.Join(rxDir, "stats", "2026-08-16.jsonl"), sb.String())
	}
	b.Setenv(reasonix.StateHomeEnv, "")
	b.Setenv(reasonix.HomeEnv, "")
	benchAdapter(b, "reasonix", reasonix.New(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolReasonix: rxDir}}, benchAdapterRows)

	// 10. agy
	agyDir := filepath.Join(root, "agy")
	{
		var sb strings.Builder
		for i := 0; i < benchAdapterRows; i++ {
			fmt.Fprintf(&sb, `{"id":"t-%d","model":"gemini-2.5-pro","sessionId":"gs1","timestamp":"2026-12-26T18:%02d:%02dZ","tokens":{"input":2000,"cached":500,"output":150,"thoughts":30,"total":2180}}`+"\n",
				i, (i/60)%60, i%60)
		}
		mustWrite(b, filepath.Join(agyDir, "turns.jsonl"), sb.String())
	}
	benchAdapter(b, "agy", agy.New(), adapter.DiscoverConfig{Overrides: map[string]string{model.ToolAgy: agyDir}}, benchAdapterRows)

	// 11. opencode
	ocDir := filepath.Join(root, "opencode")
	mustSeedSQLite(b, filepath.Join(ocDir, "opencode.db"), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE message (id TEXT, session_id TEXT, data TEXT)`); err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO message VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < benchAdapterRows; i++ {
			data := fmt.Sprintf(`{"id":"m%d","sessionID":"s1","providerID":"anthropic","modelID":"claude-sonnet-4-6","time":{"created":%d},"tokens":{"input":400,"output":100,"reasoning":20,"cache":{"read":200,"write":50},"total":770},"path":{"cwd":"/work/repo"}}`,
				i, 1786855000000+int64(i*1000))
			if _, err := stmt.Exec(fmt.Sprintf("m%d", i), "s1", data); err != nil {
				return err
			}
		}
		return nil
	})
	b.Setenv(opencode.DataDirEnv, ocDir)
	benchAdapter(b, "opencode_sqlite", opencode.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 12. goose
	gooseRoot := filepath.Join(root, "goose")
	mustSeedSQLite(b, filepath.Join(gooseRoot, "data", "sessions", "sessions.db"), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE sessions (id TEXT PRIMARY KEY, working_dir TEXT, created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, provider_name TEXT);
			CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT, session_id TEXT, role TEXT, content_json TEXT, created_timestamp INTEGER);
			CREATE TABLE usage_ledger (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, created_timestamp INTEGER, model TEXT, input_tokens INTEGER, output_tokens INTEGER, total_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER, cost REAL, cost_source TEXT, is_compaction INTEGER DEFAULT 0);
			INSERT INTO sessions (id, working_dir, provider_name) VALUES ('gs1', '/work/repo', 'anthropic');
		`)
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO usage_ledger (session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source) VALUES ('gs1', ?, 'claude-sonnet-4-6', 1000, 200, 1200, 400, 100, 0.005, 'provider_reported')`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < benchAdapterRows; i++ {
			if _, err := stmt.Exec(1786855000 + i); err != nil {
				return err
			}
		}
		return nil
	})
	b.Setenv(goose.PathRootEnv, gooseRoot)
	benchAdapter(b, "goose_sqlite", goose.New(), adapter.DiscoverConfig{}, benchAdapterRows)

	// 13. hermes
	hermesDir := filepath.Join(root, "hermes")
	mustSeedSQLite(b, filepath.Join(hermesDir, "state.db"), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY, model TEXT, billing_provider TEXT, started_at TEXT, ended_at TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER)`); err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT INTO sessions VALUES (?, 'claude-sonnet-4-6', 'anthropic', '2026-08-16T10:00:00Z', '', 5000, 1200, 2000, 300, 100)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < 500; i++ {
			if _, err := stmt.Exec(fmt.Sprintf("hs-%04d", i)); err != nil {
				return err
			}
		}
		return nil
	})
	b.Setenv(hermes.HomeEnv, hermesDir)
	benchAdapter(b, "hermes_sqlite", hermes.New(), adapter.DiscoverConfig{}, 500)

	// 14. crush
	crushGlobal := filepath.Join(root, "crush-global")
	crushProj := filepath.Join(root, "crush-proj")
	mustSeedSQLite(b, filepath.Join(crushProj, ".crush", "crush.db"), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			CREATE TABLE sessions (id TEXT PRIMARY KEY, parent_session_id TEXT, title TEXT, prompt_tokens INTEGER, completion_tokens INTEGER, cost REAL, created_at INTEGER, updated_at INTEGER);
			CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT, role TEXT, parts TEXT, model TEXT, provider TEXT, created_at INTEGER, updated_at INTEGER);
		`)
		if err != nil {
			return err
		}
		sStmt, err := tx.Prepare(`INSERT INTO sessions VALUES (?, NULL, 't', 1000, 200, 0.042, ?, ?)`)
		if err != nil {
			return err
		}
		defer sStmt.Close()
		mStmt, err := tx.Prepare(`INSERT INTO messages VALUES (?, ?, 'assistant', '[]', 'claude-sonnet-4-6', 'anthropic', ?, ?)`)
		if err != nil {
			return err
		}
		defer mStmt.Close()
		for i := 0; i < 500; i++ {
			sid := fmt.Sprintf("cs-%04d", i)
			ts := 1786855000 + i
			if _, err := sStmt.Exec(sid, ts, ts); err != nil {
				return err
			}
			if _, err := mStmt.Exec("m-"+sid, sid, ts, ts); err != nil {
				return err
			}
		}
		return nil
	})
	mustWrite(b, filepath.Join(crushGlobal, "projects.json"),
		fmt.Sprintf(`{"projects":[{"path":%q,"data_dir":%q}]}`, crushProj, filepath.Join(crushProj, ".crush")))
	b.Setenv(crush.GlobalDataEnv, crushGlobal)
	benchAdapter(b, "crush_sqlite", crush.New(), adapter.DiscoverConfig{}, 500)
}
