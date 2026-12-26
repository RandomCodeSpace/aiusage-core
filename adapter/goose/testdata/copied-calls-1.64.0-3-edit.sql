-- Apply after copied-calls-1.64.0-2-fork.sql: `--resume --edit` replaced rows 1 to 6
-- of the first session by rows 19 to 24, then one prompt made a new tool call.

BEGIN;

UPDATE sessions SET
  updated_at = '2026-12-26 19:37:04',
  total_tokens = 2086,
  input_tokens = 2068,
  output_tokens = 18,
  cache_read_tokens = 1792,
  accumulated_total_tokens = 7851,
  accumulated_input_tokens = 7749,
  accumulated_output_tokens = 102,
  accumulated_cache_read_tokens = 5120
WHERE id = '20261226_1';

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  5,
  '20261226_1',
  1798313822,
  'glm-5.3-flash',
  1991,
  68,
  2059,
  1664,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  6,
  '20261226_1',
  1798313824,
  'glm-5.3-flash',
  2068,
  18,
  2086,
  1792,
  NULL,
  NULL,
  NULL,
  0);

DELETE FROM messages WHERE id IN (1, 2, 3, 4, 5, 6);

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  19,
  'msg_bda6ceb4-8a59-4c2b-9dd8-11a18d55eb0a',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313786,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  20,
  'msg_8aa36863-1dec-4ba4-b66f-9867364ee488',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313788,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  21,
  'chatcmpl-GBBFQCGEIEY4BRTJ3D5R7SDMJI',
  '20261226_1',
  'assistant',
  '[{"type":"toolRequest","id":"call_pf4kjntn","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313789,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1834,"outputTokens":13,"totalTokens":1847,"cacheReadTokens":0,"elapsedMs":1604,"timeToFirstTokenMs":1537}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  22,
  'msg_4d96bf44-f680-4a90-9e7a-0303773b8053',
  '20261226_1',
  'user',
  '[]',
  1798313789,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_pf4kjntn"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  23,
  'msg_041008e2-18ef-49ee-9db9-64633065a272',
  '20261226_1',
  'user',
  '[{"type":"toolResponse","id":"call_pf4kjntn","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313789,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  24,
  'chatcmpl-HTFS7YGN3E6BVBC25KZMMUOPBA',
  '20261226_1',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798313791,
  '2026-12-26 19:36:54',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1856,"outputTokens":3,"totalTokens":1859,"cacheReadTokens":1664,"elapsedMs":1436,"timeToFirstTokenMs":1351}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  25,
  'msg_d0f49e3e-3697-4533-9a50-ca0aa7167193',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313821,
  '2026-12-26 19:37:01',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  26,
  'msg_ea97a0c0-5a45-4ed4-8713-81610d50602c',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798313821,
  '2026-12-26 19:37:02',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  27,
  'chatcmpl-E5534CQXEQPOICCDWJJYCMBSNO',
  '20261226_1',
  'assistant',
  '[{"type":"thinking","thinking":"redacted","signature":""},{"type":"toolRequest","id":"call_8pmd2hqg","toolCall":{"status":"success","value":{"name":"shell","arguments":{}}},"_meta":{"goose.toolCall.providerIndex":0,"goose_extension":"developer"}}]',
  1798313822,
  '2026-12-26 19:37:02',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1991,"outputTokens":68,"totalTokens":2059,"cacheReadTokens":1664,"elapsedMs":1119,"timeToFirstTokenMs":726}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  28,
  'msg_8e9da491-2d4b-4672-bab6-dbdb52bcd64e',
  '20261226_1',
  'user',
  '[]',
  1798313822,
  '2026-12-26 19:37:02',
  NULL,
  '{"userVisible":false,"agentVisible":false,"operations":{"tool_approval":{"seen":["call_8pmd2hqg"]}}}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  29,
  'msg_33b5dc19-a0c0-42f3-916e-ff6ae9e26007',
  '20261226_1',
  'user',
  '[{"type":"toolResponse","id":"call_8pmd2hqg","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"redacted"}],"isError":false}}}]',
  1798313822,
  '2026-12-26 19:37:02',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  30,
  'chatcmpl-XR2NACFSXLPBR2WCCDISZRIIUP',
  '20261226_1',
  'assistant',
  '[{"type":"thinking","thinking":"redacted","signature":""},{"type":"text","text":"redacted"}]',
  1798313824,
  '2026-12-26 19:37:04',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":2068,"outputTokens":18,"totalTokens":2086,"cacheReadTokens":1792,"elapsedMs":1559,"timeToFirstTokenMs":1423}}');

COMMIT;
