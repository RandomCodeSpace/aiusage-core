-- Apply after copied-calls-1.64.0-3-edit.sql: `--resume --fork --edit` copied the
-- session and replaced the copy at once (rows 43 to 54). There is no new prompt.

BEGIN;

INSERT INTO sessions (id, name, description, user_set_name, session_type, working_dir, created_at, updated_at, extension_data, total_tokens, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, accumulated_total_tokens, accumulated_input_tokens, accumulated_output_tokens, accumulated_cache_read_tokens, accumulated_cache_write_tokens, accumulated_cost, schedule_id, recipe_json, user_recipe_values_json, provider_name, model_config_json, goose_mode, archived_at, project_id, parent_session_id, system_prompt_override, system_prompt_extras_json, container_id) VALUES (
  '20261226_3',
  'redacted',
  '',
  0,
  'user',
  '/workspace/project',
  '2026-12-26 19:37:12',
  '2026-12-26 19:37:12',
  '{"enabled_extensions.v0":{"extensions":[{"type":"platform","name":"developer","description":"developer","display_name":null,"bundled":null}]}}',
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
  NULL,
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

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  43,
  'msg_bda6ceb4-8a59-4c2b-9dd8-11a18d55eb0a',
  '20261226_3',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313786,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  44,
  'msg_8aa36863-1dec-4ba4-b66f-9867364ee488',
  '20261226_3',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313788,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  45,
  'chatcmpl-GBBFQCGEIEY4BRTJ3D5R7SDMJI',
  '20261226_3',
  'assistant',
  '[{"type":"toolRequest","id":"call_pf4kjntn","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313789,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1834,"outputTokens":13,"totalTokens":1847,"cacheReadTokens":0,"elapsedMs":1604,"timeToFirstTokenMs":1537}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  46,
  'msg_4d96bf44-f680-4a90-9e7a-0303773b8053',
  '20261226_3',
  'user',
  '[]',
  1798313789,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_pf4kjntn"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  47,
  'msg_041008e2-18ef-49ee-9db9-64633065a272',
  '20261226_3',
  'user',
  '[{"type":"toolResponse","id":"call_pf4kjntn","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313789,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  48,
  'chatcmpl-HTFS7YGN3E6BVBC25KZMMUOPBA',
  '20261226_3',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798313791,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1856,"outputTokens":3,"totalTokens":1859,"cacheReadTokens":1664,"elapsedMs":1436,"timeToFirstTokenMs":1351}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  49,
  'msg_d0f49e3e-3697-4533-9a50-ca0aa7167193',
  '20261226_3',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313821,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  50,
  'msg_ea97a0c0-5a45-4ed4-8713-81610d50602c',
  '20261226_3',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313821,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  51,
  'chatcmpl-E5534CQXEQPOICCDWJJYCMBSNO',
  '20261226_3',
  'assistant',
  '[{"type":"thinking","thinking":"redacted","signature":""},{"type":"toolRequest","id":"call_8pmd2hqg","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313822,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1991,"outputTokens":68,"totalTokens":2059,"cacheReadTokens":1664,"elapsedMs":1119,"timeToFirstTokenMs":726}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  52,
  'msg_8e9da491-2d4b-4672-bab6-dbdb52bcd64e',
  '20261226_3',
  'user',
  '[]',
  1798313822,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_8pmd2hqg"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  53,
  'msg_33b5dc19-a0c0-42f3-916e-ff6ae9e26007',
  '20261226_3',
  'user',
  '[{"type":"toolResponse","id":"call_8pmd2hqg","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313822,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  54,
  'chatcmpl-XR2NACFSXLPBR2WCCDISZRIIUP',
  '20261226_3',
  'assistant',
  '[{"type":"thinking","thinking":"redacted","signature":""},{"type":"text","text":"redacted"}]',
  1798313824,
  '2026-12-26 19:37:12',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":2068,"outputTokens":18,"totalTokens":2086,"cacheReadTokens":1792,"elapsedMs":1559,"timeToFirstTokenMs":1423}}');

COMMIT;
