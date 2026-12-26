-- Sanitized live Goose 1.64.0 capture: a session with one tool call. Text, tool
-- arguments, tool output, session names and paths are replaced. All counters, ids,
-- tool names and timestamps are real. The empty provider_inventory tables are omitted.

BEGIN;

CREATE TABLE schema_version (
                version INTEGER PRIMARY KEY,
                applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
            );

CREATE TABLE sessions (
                id TEXT PRIMARY KEY,
                name TEXT NOT NULL DEFAULT '',
                description TEXT NOT NULL DEFAULT '',
                user_set_name BOOLEAN DEFAULT FALSE,
                session_type TEXT NOT NULL DEFAULT 'user',
                working_dir TEXT NOT NULL,
                created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
                updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
                extension_data TEXT DEFAULT '{}',
                total_tokens INTEGER,
                input_tokens INTEGER,
                output_tokens INTEGER,
                cache_read_tokens INTEGER,
                cache_write_tokens INTEGER,
                accumulated_total_tokens INTEGER,
                accumulated_input_tokens INTEGER,
                accumulated_output_tokens INTEGER,
                accumulated_cache_read_tokens INTEGER,
                accumulated_cache_write_tokens INTEGER,
                accumulated_cost REAL,
                schedule_id TEXT,
                recipe_json TEXT,
                user_recipe_values_json TEXT,
                provider_name TEXT,
                model_config_json TEXT,
                goose_mode TEXT NOT NULL DEFAULT 'auto',
                archived_at TIMESTAMP,
                project_id TEXT,
                parent_session_id TEXT,
                system_prompt_override TEXT,
                system_prompt_extras_json TEXT,
                container_id TEXT
            );

CREATE TABLE messages (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                message_id TEXT,
                session_id TEXT NOT NULL REFERENCES sessions(id),
                role TEXT NOT NULL,
                content_json TEXT NOT NULL,
                created_timestamp INTEGER NOT NULL,
                timestamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
                tokens INTEGER,
                metadata_json TEXT
            );

CREATE TABLE usage_ledger (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
                created_timestamp INTEGER NOT NULL,
                model TEXT,
                input_tokens INTEGER,
                output_tokens INTEGER,
                total_tokens INTEGER,
                cache_read_tokens INTEGER,
                cache_write_tokens INTEGER,
                cost REAL,
                cost_source TEXT,
                is_compaction INTEGER DEFAULT 0
            );

CREATE TABLE session_tags (
                session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
                key TEXT NOT NULL,
                value TEXT NOT NULL,
                PRIMARY KEY (session_id, key)
            );

CREATE INDEX idx_messages_session ON messages(session_id);

CREATE INDEX idx_messages_timestamp ON messages(timestamp);

CREATE INDEX idx_messages_message_id ON messages(message_id);

CREATE INDEX idx_messages_session_created ON messages(session_id, created_timestamp, id);

CREATE INDEX idx_sessions_updated ON sessions(updated_at DESC);

CREATE INDEX idx_sessions_type ON sessions(session_type);

CREATE INDEX idx_sessions_parent ON sessions(parent_session_id);

CREATE INDEX idx_usage_ledger_session ON usage_ledger(session_id);

CREATE INDEX idx_session_tags_key_value ON session_tags(key, value, session_id);

INSERT INTO schema_version (version, applied_at) VALUES (
  18,
  '2026-12-26 19:36:26');

INSERT INTO sessions (id, name, description, user_set_name, session_type, working_dir, created_at, updated_at, extension_data, total_tokens, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, accumulated_total_tokens, accumulated_input_tokens, accumulated_output_tokens, accumulated_cache_read_tokens, accumulated_cache_write_tokens, accumulated_cost, schedule_id, recipe_json, user_recipe_values_json, provider_name, model_config_json, goose_mode, archived_at, project_id, parent_session_id, system_prompt_override, system_prompt_extras_json, container_id) VALUES (
  '20261226_1',
  'redacted',
  '',
  1,
  'user',
  '/workspace/project',
  '2026-12-26 19:36:26',
  '2026-12-26 19:36:31',
  '{"enabled_extensions.v0":{"extensions":[{"type":"platform","name":"developer","description":"developer","display_name":null,"bundled":null}]}}',
  1859,
  1856,
  3,
  1664,
  NULL,
  3706,
  3690,
  16,
  1664,
  0,
  NULL,
  NULL,
  NULL,
  NULL,
  'ollama',
  '{"model_name":"glm-5.3-flash:cloud","temperature":null,"max_tokens":131072,"toolshim":false,"toolshim_model":null,"reasoning":true,"supports_vision":true}',
  'auto',
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL);

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  1,
  '20261226_1',
  1798313789,
  'glm-5.3-flash',
  1834,
  13,
  1847,
  0,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  2,
  '20261226_1',
  1798313791,
  'glm-5.3-flash',
  1856,
  3,
  1859,
  1664,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  1,
  'msg_bda6ceb4-8a59-4c2b-9dd8-11a18d55eb0a',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313786,
  '2026-12-26 19:36:27',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  2,
  'msg_8aa36863-1dec-4ba4-b66f-9867364ee488',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313788,
  '2026-12-26 19:36:29',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  3,
  'chatcmpl-GBBFQCGEIEY4BRTJ3D5R7SDMJI',
  '20261226_1',
  'assistant',
  '[{"type":"toolRequest","id":"call_pf4kjntn","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313789,
  '2026-12-26 19:36:29',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1834,"outputTokens":13,"totalTokens":1847,"cacheReadTokens":0,"elapsedMs":1604,"timeToFirstTokenMs":1537}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  4,
  'msg_4d96bf44-f680-4a90-9e7a-0303773b8053',
  '20261226_1',
  'user',
  '[]',
  1798313789,
  '2026-12-26 19:36:29',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_pf4kjntn"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  5,
  'msg_041008e2-18ef-49ee-9db9-64633065a272',
  '20261226_1',
  'user',
  '[{"type":"toolResponse","id":"call_pf4kjntn","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313789,
  '2026-12-26 19:36:29',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  6,
  'chatcmpl-HTFS7YGN3E6BVBC25KZMMUOPBA',
  '20261226_1',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798313791,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1856,"outputTokens":3,"totalTokens":1859,"cacheReadTokens":1664,"elapsedMs":1436,"timeToFirstTokenMs":1351}}');

COMMIT;
