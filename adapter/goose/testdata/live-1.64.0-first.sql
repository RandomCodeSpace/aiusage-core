-- Sanitized live Goose 1.64.0 capture, first turn. Text, tool arguments, tool
-- output, the session name and the paths are replaced. All counters, ids, names and
-- timestamps are real. The empty provider_inventory tables are omitted.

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
  '2026-12-26 18:45:56');

INSERT INTO sessions (id, name, description, user_set_name, session_type, working_dir, created_at, updated_at, extension_data, total_tokens, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, accumulated_total_tokens, accumulated_input_tokens, accumulated_output_tokens, accumulated_cache_read_tokens, accumulated_cache_write_tokens, accumulated_cost, schedule_id, recipe_json, user_recipe_values_json, provider_name, model_config_json, goose_mode, archived_at, project_id, parent_session_id, system_prompt_override, system_prompt_extras_json, container_id) VALUES (
  '20261226_1',
  'redacted',
  '',
  1,
  'user',
  '/workspace/project',
  '2026-12-26 18:45:56',
  '2026-12-26 18:45:59',
  '{"enabled_extensions.v0":{"extensions":[{"type":"platform","name":"developer","description":"developer","display_name":null,"bundled":null}]}}',
  1867,
  1856,
  11,
  1664,
  NULL,
  3714,
  3690,
  24,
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
  1798310758,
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
  1798310759,
  'glm-5.3-flash',
  1856,
  11,
  1867,
  1664,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  1,
  'msg_8261f0fc-ffad-4e98-a300-2dd22ce0f24d',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798310756,
  '2026-12-26 18:45:56',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  2,
  'msg_14f7b5f2-a35c-4425-a357-bd1fb34f7d0c',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798310756,
  '2026-12-26 18:45:58',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  3,
  'chatcmpl-RNCBAEHQNVST6UQXAEZFVJIKWU',
  '20261226_1',
  'assistant',
  '[{"type":"toolRequest","id":"call_t4ljsz33","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798310758,
  '2026-12-26 18:45:58',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1834,"outputTokens":13,"totalTokens":1847,"cacheReadTokens":0,"elapsedMs":1590,"timeToFirstTokenMs":1525}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  4,
  'msg_1faafd9f-dfab-4c45-bdb9-91535588078b',
  '20261226_1',
  'user',
  '[]',
  1798310758,
  '2026-12-26 18:45:58',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_t4ljsz33"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  5,
  'msg_d1c57a5c-f354-436d-9900-974825e95f8f',
  '20261226_1',
  'user',
  '[{"type":"toolResponse","id":"call_t4ljsz33","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798310758,
  '2026-12-26 18:45:58',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  6,
  'chatcmpl-JBQ4FZAZFO2OCV7VDDAVSPVZKA',
  '20261226_1',
  'assistant',
  '[{"type":"thinking","thinking":"redacted","signature":""},{"type":"text","text":"redacted"}]',
  1798310759,
  '2026-12-26 18:45:59',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1856,"outputTokens":11,"totalTokens":1867,"cacheReadTokens":1664,"elapsedMs":761,"timeToFirstTokenMs":639}}');

COMMIT;
