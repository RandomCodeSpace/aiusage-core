package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// OpenCode 2.x keeps the file opencode.db but writes to new tables:
//
//   - session_v2(id, directory, fork_session_id, time_created, ...)
//   - session_message(id, session_id, type, time_created, data)
//   - session_part(message_id, ordinal, type, call_id, data), the default since
//     2.4.0. Before that, the parts are inline in data.content of the message.
//     Migrated and older messages keep the inline form.
//
// The first start of 2.x copies the 1.x messages into session_message with the
// same ids, but without tokens.total. The 1.x tables stay in the file and 2.x
// does not write to them. The 1.x row of a completed message therefore wins,
// and session_message supplies only the messages that 1.x did not complete.
//
// Token fields are additive: visible output, reasoning, uncached input, cache
// read and cache write. There is no total.

// noMessages stands in for the message table in a database that 2.x created.
const noMessages = `(SELECT 0 AS rowid, '' AS id, '' AS session_id, '' AS data WHERE 0)`

// v2ForkCopy is true for a message m that a fork copied into its session s. The
// copies are not new usage. The writer (projectFork) makes the id of a copy from
// the fork event and the sequence number: msg_<event>_<number>. An own message
// has no second underscore. Test versions before 2.0.0 gave the copies normal
// ids. Only a fork without any marked id is therefore compared by time (see
// forkCopy), because the clock can change between an answer and the fork.
const v2ForkCopy = `CASE WHEN s.fork_session_id IS NULL THEN 0
	WHEN EXISTS (SELECT 1 FROM session_message c WHERE c.session_id = s.id
		AND rtrim(c.id, '0123456789') GLOB 'msg_?*_')
	THEN rtrim(m.id, '0123456789') GLOB 'msg_?*_'
	ELSE ` + forkCopy + ` END`

// v2Schema says which of the tables that the 2.x query needs are present.
type v2Schema struct {
	present    bool // session_message and session_v2
	hasMessage bool // 1.x message table
	hasParts   bool // session_part
}

func readV2Schema(ctx context.Context, tx *sql.Tx) (v2Schema, error) {
	var s v2Schema
	// 1.x also has a session_message table, but no session_v2.
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('session_message', 'session_v2')) = 2,
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'message'),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'session_part')`).Scan(&s.present, &s.hasMessage, &s.hasParts)
	return s, err
}

// v2Cursor is the position in session_message. ID names the row at RowID. A
// committed revert deletes the newest rows and SQLite then gives their rowids to
// new messages, so the position is valid only while that row is still there.
type v2Cursor struct {
	RowID   int64   `json:"rowid"`
	ID      string  `json:"id,omitempty"`
	Pending []int64 `json:"pending,omitempty"`
}

// collectV2 reads the new and the pending 2.x messages and moves state.V2. A
// damaged row gives an error next to the usage of the other rows. The position
// then stays, so that a later pass reads the row again.
func collectV2(ctx context.Context, tx *sql.Tx, src adapter.Source, schema v2Schema, state *dbState) ([]model.UsageEvent, []model.ActivityEvent, error) {
	var cursor v2Cursor
	if state.V2 != nil && state.V2.RowID > 0 {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM session_message WHERE rowid = ?`, state.V2.RowID).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil && id == state.V2.ID {
			cursor = *state.V2
		}
	}
	var next v2Cursor
	err := tx.QueryRowContext(ctx, `SELECT rowid, id FROM session_message ORDER BY rowid DESC LIMIT 1`).Scan(&next.RowID, &next.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}

	migrated := ""
	if schema.hasMessage {
		// 2.x also copies the forks of 1.x, without a value in fork_session_id.
		// The time shows such a copy only if its message came from 1.x.
		migrated = `AND NOT EXISTS (SELECT 1 FROM message o WHERE o.id = m.id
			AND (CASE WHEN json_valid(o.data) THEN json_extract(o.data, '$.time.completed') END > 0
				OR ` + forkCopy + `))`
	}
	pending, _ := json.Marshal(cursor.Pending)
	// The payload is the 1.x shape that buildEvent reads. A compaction row holds
	// the usage of the summary request; a failed one has no model. A row that is
	// not JSON has no payload.
	rows, err := tx.QueryContext(ctx, `SELECT m.rowid, m.id, m.session_id,
		CASE WHEN json_valid(m.data) IS NOT 1 THEN 1
			WHEN m.type = 'assistant' THEN COALESCE(json_extract(m.data, '$.time.completed'), 0) > 0
			ELSE COALESCE(json_extract(m.data, '$.status'), '') IN ('completed', 'failed') END,
		CASE WHEN json_valid(m.data) THEN json_object(
			'providerID', json_extract(m.data, '$.model.providerID'),
			'modelID', json_extract(m.data, '$.model.id'),
			'time', json_object('created', json_extract(m.data, '$.time.created')),
			'tokens', json_extract(m.data, '$.tokens'),
			'path', json_object('cwd', s.directory)) END
		FROM session_message m JOIN session_v2 s ON s.id = m.session_id
		WHERE (m.rowid > ? OR m.rowid IN (SELECT value FROM json_each(?)))
		AND m.type IN ('assistant', 'compaction')
		AND NOT `+v2ForkCopy+`
		`+migrated+` ORDER BY m.rowid`, cursor.RowID, string(pending))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var events []model.UsageEvent
	var completed []int64
	var damaged int
	var damage error // the first damaged row
	for rows.Next() {
		var rowid int64
		var id, session string
		var payload sql.NullString
		var done bool
		if err := rows.Scan(&rowid, &id, &session, &done, &payload); err != nil {
			return events, nil, err
		}
		if !done {
			next.Pending = append(next.Pending, rowid)
			continue
		}
		ev, ok, err := buildUsage([]byte(payload.String), id, session, src.Path, false)
		if err != nil {
			if damaged++; damage == nil {
				damage = fmt.Errorf("row %d: %v", rowid, err)
			}
			continue
		}
		if ok {
			events = append(events, ev)
		}
		completed = append(completed, rowid)
	}
	if err := rows.Err(); err != nil {
		return events, nil, err
	}
	rows.Close()
	calls, err := collectV2Activity(ctx, tx, src, schema, events, completed)
	if damaged > 0 {
		err = errors.Join(fmt.Errorf("%w: %d damaged rows, first %v", adapter.ErrSourceFormat, damaged, damage), err)
	}
	if err != nil {
		return events, calls, err
	}
	state.V2 = &next
	return events, calls, nil
}

// collectV2Activity reads the tool calls of the completed messages. A part has
// no id of its own, so the message id and the call id identify it. This key
// stays the same when 2.x moves inline parts to session_part. A damaged part
// gives an error next to the other calls.
func collectV2Activity(ctx context.Context, tx *sql.Tx, src adapter.Source, schema v2Schema, events []model.UsageEvent, completed []int64) ([]model.ActivityEvent, error) {
	if len(completed) == 0 {
		return nil, nil
	}
	query := `SELECT message_id, 1 AS inline, ordinal, part IS NULL AS damaged,
		json_extract(part, '$.id'), json_extract(part, '$.time.created'), json_extract(part, '$.name')
		FROM (SELECT m.id AS message_id, c.key AS ordinal, CASE c.type WHEN 'object' THEN c.value END AS part
			FROM session_message m, json_each(m.data, '$.content') c
			WHERE m.rowid IN (SELECT value FROM json_each(?1)) AND c.type <> 'null')
		WHERE part IS NULL OR json_extract(part, '$.type') = 'tool'`
	if schema.hasParts {
		query += ` UNION ALL SELECT m.id, 0, p.ordinal, json_valid(p.data) IS NOT 1, p.call_id, p.time_created,
			CASE WHEN json_valid(p.data) THEN json_extract(p.data, '$.name') END
		FROM session_message m JOIN session_part p ON p.message_id = m.id
		WHERE m.rowid IN (SELECT value FROM json_each(?1)) AND p.type = 'tool'`
	}
	ids, _ := json.Marshal(completed)
	rows, err := tx.QueryContext(ctx, query+` ORDER BY 1, 2, 3`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []toolPart
	var damaged int
	for rows.Next() {
		var message string
		var inline, ordinal, created any
		var bad bool
		var call, name sql.NullString
		if err := rows.Scan(&message, &inline, &ordinal, &bad, &call, &created, &name); err != nil {
			return nil, err
		}
		if bad {
			damaged++
			continue
		}
		n := strings.TrimSpace(name.String)
		if call.String == "" || n == "" {
			continue // no stable identity or no name, as for 1.x parts
		}
		createdMS, _ := created.(int64) // only a call without usage needs it
		parts = append(parts, toolPart{
			messageID: message, partID: message + "|" + call.String,
			createdMS: createdMS, name: n,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	calls := joinActivity(src, events, parts)
	if damaged > 0 {
		return calls, fmt.Errorf("%w: %d damaged tool parts", adapter.ErrSourceFormat, damaged)
	}
	return calls, nil
}
