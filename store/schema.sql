-- table schema_meta
-- Schema and maintenance cursors. Open sets WAL, FULL sync and foreign keys on each connection.
CREATE TABLE IF NOT EXISTS schema_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- table usage_events
-- Usage history. Normal collection ignores duplicate keys and rejects other constraint violations.
CREATE TABLE IF NOT EXISTS usage_events (
  id                    INTEGER PRIMARY KEY AUTOINCREMENT,
  dedup_key             TEXT    NOT NULL UNIQUE,
  tool                  TEXT    NOT NULL,                 -- categorisation: which agent CLI
  model                 TEXT    NOT NULL DEFAULT '',      -- categorisation: which model
  session_id            TEXT    NOT NULL DEFAULT '',
  project               TEXT    NOT NULL DEFAULT '',      -- workspace / cwd
  event_time_unix       INTEGER NOT NULL,                 -- UTC seconds; when usage occurred
  observed_time_unix    INTEGER NOT NULL,                 -- UTC seconds; when daemon stored it
  input_tokens          INTEGER NOT NULL DEFAULT 0,
  output_tokens         INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens      INTEGER NOT NULL DEFAULT 0,       -- informational (subset of output for some providers)
  total_tokens          INTEGER NOT NULL DEFAULT 0,       -- provider-authoritative total (summed for headlines)
  request_id            TEXT    NOT NULL DEFAULT '',
  message_id            TEXT    NOT NULL DEFAULT '',
  source_path           TEXT    NOT NULL DEFAULT '',
  kind                  TEXT    NOT NULL DEFAULT 'usage', -- 'usage' | 'adjustment'
  raw                   TEXT,                             -- optional raw provider JSON (audit)
  -- v3 columns, appended in migration order so a migrated database and a fresh
  -- one carry the same column layout.
  provider              TEXT    NOT NULL DEFAULT '',      -- billing identity ('' = unknown)
  service_tier          TEXT    NOT NULL DEFAULT '',      -- provider service tier (batch/priority change the bill)
  cost_micro_usd        INTEGER,                          -- millionths of USD; NULL = unpriced, NEVER 0
  price_source          TEXT    NOT NULL DEFAULT '',      -- which price table stamped the cost
  CHECK (input_tokens >= 0 AND output_tokens >= 0 AND cache_creation_tokens >= 0
         AND cache_read_tokens >= 0 AND reasoning_tokens >= 0 AND total_tokens >= 0)
);

CREATE INDEX IF NOT EXISTS idx_events_event_time ON usage_events(event_time_unix);
CREATE INDEX IF NOT EXISTS idx_events_tool        ON usage_events(tool);
CREATE INDEX IF NOT EXISTS idx_events_model       ON usage_events(model);
CREATE INDEX IF NOT EXISTS idx_events_session     ON usage_events(session_id);
CREATE INDEX IF NOT EXISTS idx_events_tool_time   ON usage_events(tool, event_time_unix);

CREATE TRIGGER IF NOT EXISTS trg_events_no_update
BEFORE UPDATE ON usage_events
BEGIN SELECT RAISE(ABORT, 'usage_events is append-only: UPDATE forbidden'); END;

CREATE TRIGGER IF NOT EXISTS trg_events_no_delete
BEFORE DELETE ON usage_events
BEGIN SELECT RAISE(ABORT, 'usage_events is append-only: DELETE forbidden'); END;

-- table source_checkpoints
-- A checkpoint commits with the observations it covers.
CREATE TABLE IF NOT EXISTS source_checkpoints (
  tool        TEXT    NOT NULL,
  source_path TEXT    NOT NULL,
  size_bytes  INTEGER NOT NULL DEFAULT 0,
  mtime_ns    INTEGER NOT NULL DEFAULT 0,
  read_offset INTEGER NOT NULL DEFAULT 0,
  watermark   INTEGER NOT NULL DEFAULT 0,
  state       TEXT,
  PRIMARY KEY (tool, source_path)
);

-- table usage_rollup
-- Derived UTC quarter hours. Convert to local time only when grouping a report.
CREATE TABLE IF NOT EXISTS usage_rollup (
  bucket_start_unix     INTEGER NOT NULL,             -- UTC 15-minute bucket start, unix seconds
  tool                  TEXT    NOT NULL,
  model                 TEXT    NOT NULL DEFAULT '',
  project               TEXT    NOT NULL DEFAULT '',
  session_id            TEXT    NOT NULL DEFAULT '',
  provider              TEXT    NOT NULL DEFAULT '',
  service_tier          TEXT    NOT NULL DEFAULT '',
  price_class           TEXT    NOT NULL,
  input_tokens          INTEGER NOT NULL DEFAULT 0,
  output_tokens         INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens      INTEGER NOT NULL DEFAULT 0,
  total_tokens          INTEGER NOT NULL DEFAULT 0,
  events                INTEGER NOT NULL DEFAULT 0,
  cost_micro_usd        INTEGER NOT NULL DEFAULT 0,
  unpriced_events       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (
    bucket_start_unix, tool, model, project, session_id,
    provider, service_tier, price_class
  ),
  CHECK (price_class IN ('unpriced','computed','vendor'))
) WITHOUT ROWID;

-- table activity_events
-- Record calls without inputs. Calls can have missing or unknown usage keys.
CREATE TABLE IF NOT EXISTS activity_events (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  dedup_key          TEXT    NOT NULL UNIQUE,
  tool               TEXT    NOT NULL,                 -- which agent CLI
  kind               TEXT    NOT NULL,                 -- 'tool' | 'skill' | 'hook'
  name               TEXT    NOT NULL,                 -- tool/skill/hook name, verbatim
  session_id         TEXT    NOT NULL DEFAULT '',
  project            TEXT    NOT NULL DEFAULT '',      -- workspace / cwd
  model              TEXT    NOT NULL DEFAULT '',      -- model of the turn, when named
  event_time_unix    INTEGER NOT NULL,                 -- UTC seconds; when the call happened
  observed_time_unix INTEGER NOT NULL,                 -- UTC seconds; when daemon stored it
  usage_dedup_key    TEXT    NOT NULL DEFAULT '',      -- join handle to usage_events.dedup_key; '' = no cost join
  message_id         TEXT    NOT NULL DEFAULT '',
  request_id         TEXT    NOT NULL DEFAULT '',
  turn_seq           INTEGER NOT NULL DEFAULT 0,       -- 0-based index of this call within its turn
  calls_in_turn      INTEGER NOT NULL DEFAULT 1,       -- calls sharing the turn's usage object
  source_path        TEXT    NOT NULL DEFAULT '',
  CHECK (kind IN ('tool','skill','hook')),
  CHECK (name <> ''),
  CHECK (turn_seq >= 0 AND calls_in_turn >= 1 AND turn_seq < calls_in_turn)
);

CREATE INDEX IF NOT EXISTS idx_activity_event_time ON activity_events(event_time_unix);
CREATE INDEX IF NOT EXISTS idx_activity_tool_name  ON activity_events(tool, name);
CREATE INDEX IF NOT EXISTS idx_activity_name_time  ON activity_events(name, event_time_unix);
CREATE INDEX IF NOT EXISTS idx_activity_kind_time  ON activity_events(kind, event_time_unix);
CREATE INDEX IF NOT EXISTS idx_activity_session    ON activity_events(session_id);
CREATE INDEX IF NOT EXISTS idx_activity_usage_key  ON activity_events(usage_dedup_key);

CREATE TRIGGER IF NOT EXISTS trg_activity_no_update
BEFORE UPDATE ON activity_events
BEGIN SELECT RAISE(ABORT, 'activity_events is append-only: UPDATE forbidden'); END;

CREATE TRIGGER IF NOT EXISTS trg_activity_no_delete
BEFORE DELETE ON activity_events
BEGIN SELECT RAISE(ABORT, 'activity_events is append-only: DELETE forbidden'); END;

-- table activity_usage_counts
-- Derived counts. Reports calculate shares from the full activity history.
CREATE TABLE IF NOT EXISTS activity_usage_counts (
  usage_dedup_key TEXT    NOT NULL PRIMARY KEY,
  activity_count  INTEGER NOT NULL,
  CHECK (usage_dedup_key <> ''),
  CHECK (activity_count > 0)
) WITHOUT ROWID;

-- table usage_turn_context
-- Use one dimension per query. Each dimension attributes the full turn cost.
CREATE TABLE IF NOT EXISTS usage_turn_context (
  usage_dedup_key    TEXT    NOT NULL,                   -- the usage_events row this describes
  dimension          TEXT    NOT NULL,                   -- which axis: agent|skill|mcp_tool|mcp_server|plugin
  value              TEXT    NOT NULL,                   -- the name, verbatim; never inputs
  tool               TEXT    NOT NULL,                   -- which agent CLI
  session_id         TEXT    NOT NULL DEFAULT '',
  project            TEXT    NOT NULL DEFAULT '',        -- workspace / cwd
  model              TEXT    NOT NULL DEFAULT '',
  event_time_unix    INTEGER NOT NULL,                   -- UTC seconds; the usage event's own time
  observed_time_unix INTEGER NOT NULL,                   -- UTC seconds; when daemon stored it
  source_path        TEXT    NOT NULL DEFAULT '',
  PRIMARY KEY (usage_dedup_key, dimension),              -- one turn, one value per axis
  CHECK (usage_dedup_key <> ''),
  CHECK (dimension IN ('agent','skill','mcp_tool','mcp_server','plugin')),
  CHECK (value <> '')
);

CREATE INDEX IF NOT EXISTS idx_turnctx_dim_value_time ON usage_turn_context(dimension, value, event_time_unix);
CREATE INDEX IF NOT EXISTS idx_turnctx_dim_time       ON usage_turn_context(dimension, event_time_unix);
CREATE INDEX IF NOT EXISTS idx_turnctx_session        ON usage_turn_context(session_id);

CREATE TRIGGER IF NOT EXISTS trg_turnctx_no_update
BEFORE UPDATE ON usage_turn_context
BEGIN SELECT RAISE(ABORT, 'usage_turn_context is append-only: UPDATE forbidden'); END;

CREATE TRIGGER IF NOT EXISTS trg_turnctx_no_delete
BEFORE DELETE ON usage_turn_context
BEGIN SELECT RAISE(ABORT, 'usage_turn_context is append-only: DELETE forbidden'); END;

-- table aggregate_state
-- Latest counters used to compute the next positive delta.
CREATE TABLE IF NOT EXISTS aggregate_state (
  tool                  TEXT    NOT NULL,
  acc_key               TEXT    NOT NULL,                 -- AggregateSnapshot.Key
  model                 TEXT    NOT NULL DEFAULT '',
  session_id            TEXT    NOT NULL DEFAULT '',
  project               TEXT    NOT NULL DEFAULT '',
  observed_time_unix    INTEGER NOT NULL,
  input_tokens          INTEGER NOT NULL DEFAULT 0,
  output_tokens         INTEGER NOT NULL DEFAULT 0,
  cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens      INTEGER NOT NULL DEFAULT 0,
  total_tokens          INTEGER NOT NULL DEFAULT 0,
  source_path           TEXT    NOT NULL DEFAULT '',
  raw                   TEXT,
  PRIMARY KEY (tool, acc_key)
);

-- table code_changes
-- Latest line counts per source change. Undo can decrease the counts.
CREATE TABLE IF NOT EXISTS code_changes (
  tool               TEXT    NOT NULL CHECK (tool <> ''),
  change_id          TEXT    NOT NULL CHECK (change_id <> ''),
  session_id         TEXT    NOT NULL CHECK (session_id <> ''),
  project            TEXT    NOT NULL DEFAULT '',
  known              INTEGER NOT NULL CHECK (known IN (0, 1)),
  lines_added        INTEGER NOT NULL CHECK (lines_added >= 0),
  lines_removed      INTEGER NOT NULL CHECK (lines_removed >= 0),
  updated_at_unix_ms INTEGER NOT NULL,
  observed_time_unix INTEGER NOT NULL,
  PRIMARY KEY (tool, change_id),
  CHECK (known = 1 OR (lines_added = 0 AND lines_removed = 0))
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_code_changes_session ON code_changes(tool, session_id, project);
