-- Schema of a live Crush v1.2.1 crush.db, from sqlite_master.
-- SQLite creates sqlite_sequence itself.

CREATE TABLE goose_db_version (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        version_id INTEGER NOT NULL,
        is_applied INTEGER NOT NULL,
        tstamp TIMESTAMP DEFAULT (datetime('now'))
    );

CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    parent_session_id TEXT,
    title TEXT NOT NULL,
    message_count INTEGER NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    prompt_tokens  INTEGER NOT NULL DEFAULT 0 CHECK (prompt_tokens >= 0),
    completion_tokens  INTEGER NOT NULL DEFAULT 0 CHECK (completion_tokens>= 0),
    cost REAL NOT NULL DEFAULT 0.0 CHECK (cost >= 0.0),
    updated_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    created_at INTEGER NOT NULL   -- Unix timestamp in seconds
, summary_message_id TEXT, todos TEXT, channel TEXT, summary_cut_message_id TEXT, prev_summary_message_id TEXT, prev_summary_cut_message_id TEXT);

CREATE TABLE files (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    path TEXT NOT NULL,
    content TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    updated_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE,
    UNIQUE(path, session_id, version)
);

CREATE TABLE messages (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    role TEXT NOT NULL,
    parts TEXT NOT NULL default '[]',
    model TEXT,
    created_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    updated_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    finished_at INTEGER, provider TEXT, is_summary_message INTEGER DEFAULT 0 NOT NULL, prism_model_id TEXT, prism_model_name TEXT, prism_hypercredit_savings REAL, prism_dollar_savings REAL, model_name TEXT, prism_model_effort_id TEXT, prism_model_effort_name TEXT,  -- Unix timestamp in seconds
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE
);

CREATE TABLE read_files (
    session_id TEXT NOT NULL CHECK (session_id != ''),
    path TEXT NOT NULL CHECK (path != ''),
    read_at INTEGER NOT NULL,  -- Unix timestamp in seconds when file was last read
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE,
    PRIMARY KEY (path, session_id)
);

CREATE TABLE mcp_disabled_servers (
    name TEXT PRIMARY KEY
);

CREATE TABLE mcp_enabled_servers (
    name TEXT PRIMARY KEY
);

CREATE TABLE disabled_skills (
    name TEXT PRIMARY KEY
);

CREATE TABLE enabled_skills (
    name TEXT PRIMARY KEY
);

CREATE TABLE compaction_ledger (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    seq INTEGER NOT NULL CHECK (seq >= 0),
    kind TEXT NOT NULL,
    text TEXT NOT NULL,
    relevance INTEGER NOT NULL DEFAULT 0 CHECK (relevance >= 0),
    sources TEXT NOT NULL DEFAULT '[]',
    retires TEXT NOT NULL DEFAULT '[]',
    created_at INTEGER NOT NULL,  -- Unix timestamp in seconds
    FOREIGN KEY (session_id) REFERENCES sessions (id) ON DELETE CASCADE
);

CREATE INDEX idx_files_session_id ON files (session_id);

CREATE INDEX idx_files_path ON files (path);

CREATE INDEX idx_messages_session_id ON messages (session_id);

CREATE INDEX idx_sessions_created_at ON sessions (created_at);

CREATE INDEX idx_messages_created_at ON messages (created_at);

CREATE INDEX idx_files_created_at ON files (created_at);

CREATE INDEX idx_read_files_session_id ON read_files (session_id);

CREATE INDEX idx_read_files_path ON read_files (path);

CREATE INDEX idx_messages_role_created_at ON messages (role, created_at);

CREATE UNIQUE INDEX idx_compaction_ledger_session_seq
    ON compaction_ledger (session_id, seq);

CREATE TRIGGER update_files_updated_at
AFTER UPDATE ON files
BEGIN
UPDATE files SET updated_at = strftime('%s', 'now')
WHERE id = new.id;
END;

CREATE TRIGGER update_messages_updated_at
AFTER UPDATE ON messages
BEGIN
UPDATE messages SET updated_at = strftime('%s', 'now')
WHERE id = new.id;
END;

CREATE TRIGGER update_session_message_count_on_insert
AFTER INSERT ON messages
BEGIN
UPDATE sessions SET
    message_count = message_count + 1
WHERE id = new.session_id;
END;

CREATE TRIGGER update_session_message_count_on_delete
AFTER DELETE ON messages
BEGIN
UPDATE sessions SET
    message_count = message_count - 1
WHERE id = old.session_id;
END;

CREATE TRIGGER update_sessions_updated_at
AFTER UPDATE OF
    parent_session_id, message_count, prompt_tokens, completion_tokens, cost,
    summary_message_id, summary_cut_message_id, prev_summary_message_id,
    prev_summary_cut_message_id, todos, channel
ON sessions
BEGIN
UPDATE sessions SET updated_at = strftime('%s', 'now')
WHERE id = new.id;
END;
