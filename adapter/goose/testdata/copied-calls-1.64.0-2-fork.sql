-- Apply after copied-calls-1.64.0-1-start.sql: `--resume --fork` copied the
-- session (rows 7 to 12), then one prompt made a new tool call.

BEGIN;

INSERT INTO sessions (id, name, description, user_set_name, session_type, working_dir, created_at, updated_at, extension_data, total_tokens, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, accumulated_total_tokens, accumulated_input_tokens, accumulated_output_tokens, accumulated_cache_read_tokens, accumulated_cache_write_tokens, accumulated_cost, schedule_id, recipe_json, user_recipe_values_json, provider_name, model_config_json, goose_mode, archived_at, project_id, parent_session_id, system_prompt_override, system_prompt_extras_json, container_id) VALUES (
  '20261226_2',
  'redacted',
  '',
  0,
  'user',
  '/workspace/project',
  '2026-12-26 19:36:31',
  '2026-12-26 19:36:42',
  '{"enabled_extensions.v0":{"extensions":[{"type":"platform","name":"developer","description":"developer","display_name":null,"bundled":null}]}}',
  2016,
  2013,
  3,
  1792,
  NULL,
  4020,
  4004,
  16,
  3456,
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
  '{}',
  NULL);

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  3,
  '20261226_2',
  1798313800,
  'glm-5.3-flash',
  1991,
  13,
  2004,
  1664,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  4,
  '20261226_2',
  1798313802,
  'glm-5.3-flash',
  2013,
  3,
  2016,
  1792,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  7,
  'msg_bda6ceb4-8a59-4c2b-9dd8-11a18d55eb0a',
  '20261226_2',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313786,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  8,
  'msg_8aa36863-1dec-4ba4-b66f-9867364ee488',
  '20261226_2',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313788,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  9,
  'chatcmpl-GBBFQCGEIEY4BRTJ3D5R7SDMJI',
  '20261226_2',
  'assistant',
  '[{"type":"toolRequest","id":"call_pf4kjntn","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313789,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1834,"outputTokens":13,"totalTokens":1847,"cacheReadTokens":0,"elapsedMs":1604,"timeToFirstTokenMs":1537}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  10,
  'msg_4d96bf44-f680-4a90-9e7a-0303773b8053',
  '20261226_2',
  'user',
  '[]',
  1798313789,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_pf4kjntn"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  11,
  'msg_041008e2-18ef-49ee-9db9-64633065a272',
  '20261226_2',
  'user',
  '[{"type":"toolResponse","id":"call_pf4kjntn","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313789,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  12,
  'chatcmpl-HTFS7YGN3E6BVBC25KZMMUOPBA',
  '20261226_2',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798313791,
  '2026-12-26 19:36:31',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1856,"outputTokens":3,"totalTokens":1859,"cacheReadTokens":1664,"elapsedMs":1436,"timeToFirstTokenMs":1351}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  13,
  'msg_35568aad-63e5-40ff-8547-f056624483ff',
  '20261226_2',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313798,
  '2026-12-26 19:36:38',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  14,
  'msg_6f4a34a1-6594-441f-9f7b-821b172f7b45',
  '20261226_2',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313798,
  '2026-12-26 19:36:40',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  15,
  'chatcmpl-34FU6E6HZPKMER4T7WNK76WHBK',
  '20261226_2',
  'assistant',
  '[{"type":"toolRequest","id":"call_xyscdtem","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313800,
  '2026-12-26 19:36:40',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1991,"outputTokens":13,"totalTokens":2004,"cacheReadTokens":1664,"elapsedMs":1685,"timeToFirstTokenMs":1592}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  16,
  'msg_4992af98-bea4-4811-b9a1-2adc158995b0',
  '20261226_2',
  'user',
  '[]',
  1798313800,
  '2026-12-26 19:36:40',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_xyscdtem"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  17,
  'msg_f502cf65-ef94-4007-9dd8-1fd7e89a6538',
  '20261226_2',
  'user',
  '[{"type":"toolResponse","id":"call_xyscdtem","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313800,
  '2026-12-26 19:36:40',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  18,
  'chatcmpl-UT567GJDOYSNI46ZF5UM5U4YAE',
  '20261226_2',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798313802,
  '2026-12-26 19:36:42',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":2013,"outputTokens":3,"totalTokens":2016,"cacheReadTokens":1792,"elapsedMs":1466,"timeToFirstTokenMs":1427}}');

COMMIT;
