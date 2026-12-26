-- The rows that the second turn of the same Goose 1.64.0 session added.
-- Apply after live-1.64.0-first.sql.

BEGIN;

UPDATE sessions SET
  updated_at = '2026-12-26 18:46:06',
  total_tokens = 1998,
  input_tokens = 1995,
  output_tokens = 3,
  accumulated_total_tokens = 5712,
  accumulated_input_tokens = 5685,
  accumulated_output_tokens = 27,
  accumulated_cache_read_tokens = 3328
WHERE id = '20261226_1';

INSERT INTO usage_ledger (id, session_id, created_timestamp, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, cost, cost_source, is_compaction) VALUES (
  3,
  '20261226_1',
  1798310766,
  'glm-5.3-flash',
  1995,
  3,
  1998,
  1664,
  NULL,
  NULL,
  NULL,
  0);

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  7,
  'msg_a485bbb1-0037-49ed-82cc-7eb77477de3d',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798310765,
  '2026-12-26 18:46:05',
  NULL,
  '{"userVisible":true,"agentVisible":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  8,
  'msg_eff13368-8904-4623-bcbc-8be391a25ca2',
  '20261226_1',
  'user',
  '[{"type":"text","text":"redacted"}]',
  1798310766,
  '2026-12-26 18:46:06',
  NULL,
  '{"userVisible":false,"agentVisible":true,"turnContext":true}');

INSERT INTO messages (id, message_id, session_id, role, content_json, created_timestamp, timestamp, tokens, metadata_json) VALUES (
  9,
  'chatcmpl-SG26MSHWVMXKY2XZDBKLKNHATT',
  '20261226_1',
  'assistant',
  '[{"type":"text","text":"redacted"}]',
  1798310766,
  '2026-12-26 18:46:06',
  NULL,
  '{"userVisible":true,"agentVisible":true,"inference":{"provider":"ollama","requestedModel":"glm-5.3-flash:cloud"},"usage":{"inputTokens":1995,"outputTokens":3,"totalTokens":1998,"cacheReadTokens":1664,"elapsedMs":802,"timeToFirstTokenMs":780}}');

COMMIT;
