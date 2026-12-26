-- GitHub Copilot CLI 1.0.129 session-store.db: the usage table and both rows of
-- the live session in otel-1.0.129.jsonl. Counters, prices and times are verbatim;
-- the session id and the event ids are replaced.

CREATE TABLE sessions (id TEXT PRIMARY KEY);
INSERT INTO sessions (id) VALUES ('99999999-1290-4000-8000-000000000001');

CREATE TABLE assistant_usage_events (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id TEXT NOT NULL REFERENCES sessions(id),
                turn_index INTEGER,
                agent_id TEXT,
                parent_tool_call_id TEXT,
                model TEXT NOT NULL,
                copilot_usage_model TEXT,
                input_tokens INTEGER,
                output_tokens INTEGER,
                cache_read_tokens INTEGER,
                cache_write_tokens INTEGER,
                reasoning_tokens INTEGER,
                total_nano_aiu INTEGER,
                request_multiplier REAL,
                duration_ms INTEGER,
                time_to_first_token_ms INTEGER,
                output_ttft_ms REAL,
                inter_token_latency_ms INTEGER,
                initiator TEXT,
                api_endpoint TEXT,
                reasoning_effort TEXT,
                finish_reason TEXT,
                content_filter_triggered INTEGER,
                token_details_json TEXT,
                created_at TEXT DEFAULT (datetime('now')),
                event_id TEXT
            );

INSERT INTO assistant_usage_events (id, session_id, turn_index, agent_id, parent_tool_call_id, model, copilot_usage_model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_nano_aiu, request_multiplier, duration_ms, time_to_first_token_ms, output_ttft_ms, inter_token_latency_ms, initiator, api_endpoint, reasoning_effort, finish_reason, content_filter_triggered, token_details_json, created_at, event_id) VALUES (1, '99999999-1290-4000-8000-000000000001', 0, NULL, NULL, 'claude-sonnet-5.5', NULL, 5122, 3, 1739, 3379, 0, 865940000, 1.0, 705, 656.895145, 656.904519, 0.009244, 'user', '/v1/messages', 'medium', 'stop', 0, '[{"batchSize":1000000,"costPerBatch":200000000000,"tokenCount":4,"tokenType":"input","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":10000000000,"tokenCount":1739,"tokenType":"cache_read","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":250000000000,"tokenCount":3379,"tokenType":"cache_write","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":1000000000000,"tokenCount":3,"tokenType":"output","model":"claude-sonnet-5.5"}]', '2026-12-26T18:54:17.790Z', '00000000-0000-4000-8000-000000000001');
INSERT INTO assistant_usage_events (id, session_id, turn_index, agent_id, parent_tool_call_id, model, copilot_usage_model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, total_nano_aiu, request_multiplier, duration_ms, time_to_first_token_ms, output_ttft_ms, inter_token_latency_ms, initiator, api_endpoint, reasoning_effort, finish_reason, content_filter_triggered, token_details_json, created_at, event_id) VALUES (2, '99999999-1290-4000-8000-000000000001', 1, NULL, NULL, 'claude-sonnet-5.5', NULL, 5288, 196, 1683, 3601, 192, 1113880000, 1.0, 2208, 1810.7674900000002, 1810.768201, 24.747789312499997, 'user', '/v1/messages', 'high', 'stop', 0, '[{"batchSize":1000000,"costPerBatch":200000000000,"tokenCount":4,"tokenType":"input","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":10000000000,"tokenCount":1683,"tokenType":"cache_read","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":250000000000,"tokenCount":3601,"tokenType":"cache_write","model":"claude-sonnet-5.5"},{"batchSize":1000000,"costPerBatch":1000000000000,"tokenCount":196,"tokenType":"output","model":"claude-sonnet-5.5"}]', '2026-12-26T18:55:20.916Z', '00000000-0000-4000-8000-000000000002');
