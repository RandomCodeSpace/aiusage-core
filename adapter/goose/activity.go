package goose

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/RandomCodeSpace/aiusage-core/model"
)

// activityQuery reads the tool calls goose recorded above the message
// watermark. Two restrictions carry the whole design:
//
// role = 'assistant' — a tool REQUEST is the model's own output and is stored on
// the assistant message (verified on a live call: the `toolRequest` block sits
// on the assistant row, the matching `toolResponse` on the following user row).
// The response rows are the ones holding the tool's OUTPUT — command output,
// file contents, whole documents — and this adapter never reads them at all.
// That is a privacy property first and a cost saving second: what is not
// selected cannot leak.
//
// m.id > ? — the id is INTEGER PRIMARY KEY AUTOINCREMENT, so it is never reused
// and never moves backwards, and a rowid watermark therefore reads each row at
// most once. It is deliberately a SECOND watermark: usage comes from a
// different table that advances at its own pace.
//
// A new row is not always a new message. Goose writes old messages again, with
// the same message id and created_timestamp but new row ids, in two cases:
//
//   - A FORK (`--fork`, or a fork by an ACP client) copies the conversation into
//     a new session. The `early` column marks the candidates: messages that are
//     not newer than their session. Such a message is a copy when an older
//     session has a message with the same id, second and tool requests (see
//     originalsQuery). The message id alone is not enough, because a provider can
//     use a short one ("chatcmpl-543") again.
//   - A REWRITE of one session (`--edit`, and compaction in goose 1.46) deletes
//     all its rows and inserts them again. The `rewritten` column finds this: the
//     session has no row at or below the watermark. The old rows are gone, so the
//     checkpoint keeps the last second with calls that was read per session, and
//     the ids of its messages (see lastCall). Calls up to there are not read
//     again. add_message never stores a message before an older one, so a later
//     call has no earlier time.
//
// Goose does not copy or change usage_ledger rows in these cases.
//
// `messages` is NOT append-only, and the watermark is honest about what that
// costs. Read out of the shipped goose 1.46 binary, the writer carries
// `UPDATE messages SET content_json = ? WHERE id = ?` (an in-place rewrite of a
// stored row) and two truncating deletes — `DELETE FROM messages WHERE
// session_id = ? AND (created_timestamp > ? OR (created_timestamp = ? AND
// id >= ?))` for a rewind and `DELETE FROM messages WHERE session_id = ?` for a
// session delete. The consequences, in order of how much they matter:
//
//   - A row REWRITTEN after it was read is never revisited, so a call added to
//     it later is not collected. That is an undercount of a secondary stream,
//     and it is the direction this ledger tolerates; the alternative — dropping
//     the watermark and re-decoding every assistant message on every poll —
//     still could not land the new call, because the dedup key of position 0 of
//     that row is already stored and would conflict-skip.
//   - A DELETE only removes rows from the SOURCE. The activity already
//     collected stays in aiusage's own ledger, which is the point of collecting
//     it. AUTOINCREMENT means the rows written after a rewind take fresh ids,
//     so no key ever collides with a deleted row's.
//   - goose's own reader selects a message's rows as a SET
//     (`SELECT id, content_json FROM messages WHERE session_id = ? AND
//     message_id = ? ORDER BY id ASC`), i.e. one message id MAY span several
//     rows. This machine's corpus has never done it (6 assistant rows, 6
//     distinct message ids), but if it does, TurnSeq/CallsInTurn describe the
//     ROW rather than the message. That is the split-identity bug class, and it
//     is inert here for one reason only: goose activity is never attributed, so
//     CallsInTurn is never a cost divisor. It would have to be settled per
//     MESSAGE — one query over the message's whole row range — the day this
//     adapter learns to attribute.
const activityQuery = `SELECT m.id, m.message_id, m.session_id, m.created_timestamp,
	m.content_json, s.working_dir,
	NOT EXISTS (SELECT 1 FROM messages p
		WHERE p.session_id = m.session_id AND p.id <= ?1) AS rewritten,
	COALESCE(m.message_id != '' AND ` + notNewer + `, 0) AS early
	FROM messages m
	LEFT JOIN sessions s ON s.id = m.session_id
	WHERE m.id > ?1 AND m.role = 'assistant'
	ORDER BY m.id`

// notNewer is true for a message that is not newer than its session, as all
// messages of a new fork are. Sessions store text, messages Unix seconds or, after
// an import, milliseconds.
const notNewer = `CASE WHEN m.created_timestamp > 10000000000
	THEN m.created_timestamp / 1000 ELSE m.created_timestamp END
	<= CAST(strftime('%s', s.created_at) AS INTEGER)`

// originalsQuery reads all messages with calls that share a message id with an
// early message above the watermark. It runs once per pass, because a search per
// message is quadratic when many messages have the same id.
const originalsQuery = `SELECT o.message_id, o.created_timestamp, o.session_id, o.content_json,
	julianday(os.created_at), os.rowid
	FROM messages o
	JOIN sessions os ON os.id = o.session_id
	WHERE o.role = 'assistant' AND o.content_json LIKE '%oolRequest"%'
	AND julianday(os.created_at) IS NOT NULL
	AND o.message_id IN (SELECT m.message_id FROM messages m
		JOIN sessions s ON s.id = m.session_id
		WHERE m.id > ?1 AND m.role = 'assistant' AND m.message_id != ''
		AND m.content_json LIKE '%oolRequest"%' AND ` + notNewer + `)`

// copyKey is what a copied message has in common with its original. The content
// itself can differ: goose adds generated titles to the `_meta` of a tool request
// in place (update_tool_request_meta), also after a fork. The ids and names of
// the requests stay.
type copyKey struct {
	messageID string
	createdTS int64
	requests  string
}

// requestKey joins the ids and names of the tool requests of a message, in order.
func requestKey(content []byte) string {
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return ""
	}
	var key strings.Builder
	for _, b := range blocks {
		if !b.isRequest() {
			continue
		}
		name := ""
		if b.ToolCall != nil && b.ToolCall.Value != nil {
			name = b.ToolCall.Value.Name
		}
		key.WriteString(strconv.Quote(b.ID) + strconv.Quote(name))
	}
	return key.String()
}

// originals returns the oldest session that holds each message.
func originals(ctx context.Context, db *sql.DB, watermark int64) (map[copyKey]string, error) {
	rows, err := db.QueryContext(ctx, originalsQuery, watermark)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type holder struct {
		session string
		created float64
		row     int64
	}
	oldest := make(map[copyKey]holder)
	for rows.Next() {
		var (
			key     copyKey
			h       holder
			content []byte
		)
		if err := rows.Scan(&key.messageID, &key.createdTS, &h.session, &content, &h.created, &h.row); err != nil {
			return nil, err
		}
		key.requests = requestKey(content)
		old, ok := oldest[key]
		if !ok || h.created < old.created || h.created == old.created && h.row < old.row {
			oldest[key] = h
		}
	}
	sessions := make(map[copyKey]string, len(oldest))
	for key, h := range oldest {
		sessions[key] = h.session
	}
	return sessions, rows.Err()
}

// lastCall is the last second with calls that was read from a session. Messages
// holds the ids of the messages with calls at that second. It is nil when an older
// version read them: then all calls of that second count as read.
type lastCall struct {
	TS       int64           `json:"ts"`
	Messages map[string]bool `json:"messages,omitempty"`
}

// covers reports whether a message with calls was read.
func (l lastCall) covers(createdTS int64, messageID string) bool {
	return createdTS < l.TS || createdTS == l.TS && (l.Messages == nil || l.Messages[messageID])
}

// add returns l with one more message. It changes l.Messages in place.
func (l lastCall) add(createdTS int64, messageID string) lastCall {
	switch {
	case createdTS > l.TS:
		return lastCall{TS: createdTS, Messages: map[string]bool{messageID: true}}
	case createdTS == l.TS && l.Messages != nil:
		l.Messages[messageID] = true
	}
	return l
}

// lastCallsQuery finds the time of the last call per session that an older
// version of this adapter read, because its checkpoint holds only the watermark.
// A session that goose rewrote after that read has no message row left at or
// below the watermark. Its ledger rows remain, and goose writes a ledger row
// after the message that it belongs to, so the last one that was read gives the
// time.
const lastCallsQuery = `SELECT session_id, MAX(created_timestamp) FROM messages
	WHERE id <= ?1 AND role = 'assistant' AND content_json LIKE '%oolRequest"%'
	GROUP BY session_id
	UNION ALL
	SELECT l.session_id, MAX(l.created_timestamp) FROM usage_ledger l
	WHERE l.id <= ?2 AND NOT EXISTS (SELECT 1 FROM messages m
		WHERE m.session_id = l.session_id AND m.id <= ?1)
	GROUP BY l.session_id`

// lastCalls runs lastCallsQuery for an old checkpoint.
func lastCalls(ctx context.Context, db *sql.DB, msgMark, usageMark int64) (map[string]lastCall, error) {
	rows, err := db.QueryContext(ctx, lastCallsQuery, msgMark, usageMark)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	last := make(map[string]lastCall)
	for rows.Next() {
		var session string
		var ts int64
		if err := rows.Scan(&session, &ts); err != nil {
			return nil, err
		}
		last[session] = lastCall{TS: ts}
	}
	return last, rows.Err()
}

// dropDeleted removes the sessions that goose deleted.
func dropDeleted(ctx context.Context, db *sql.DB, last map[string]lastCall) error {
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	live := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		live[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	maps.DeleteFunc(last, func(id string, _ lastCall) bool { return !live[id] })
	return nil
}

// contentBlock is the ALLOW-LIST decode of one block of messages.content_json.
// It is names, counts and the request id (see copyKey) only, enforced by the
// shape rather than by a filter: there is no field for a tool's `arguments`, none for a text block's `text`,
// none for a thinking block, so encoding/json DISCARDS every one of them while
// parsing and the content never becomes a value in this process.
//
// The `_meta` object is the sharpest case. Alongside `goose_extension` (a name)
// it carries `goose.toolSummary.title` and `goose.toolChain.summary` — both
// LLM-GENERATED PROSE about what the call was doing. blockMeta has one field, so
// those are dropped at the decode and could not reach an emitted row even if a
// later change forgot to exclude them.
type contentBlock struct {
	Type     string     `json:"type"`
	ID       string     `json:"id"`
	ToolCall *toolCall  `json:"toolCall"`
	Meta     *blockMeta `json:"_meta"`
}

// isRequest reports whether the block is a tool request.
func (b contentBlock) isRequest() bool {
	return b.Type == "toolRequest" || b.Type == "frontendToolRequest"
}

// toolCall is goose's tool_result_serde envelope reduced to the name. A failed
// call serialises as {"status":"error","error":...} and carries no name; there
// is no field here for the error text either.
type toolCall struct {
	Status string `json:"status"`
	Value  *struct {
		Name string `json:"name"`
	} `json:"value"`
}

// blockMeta is the one key of a tool request's `_meta` that is a NAME.
type blockMeta struct {
	Extension string `json:"goose_extension"`
}

// collectActivity reads tool calls from the messages above the watermark and
// returns them with the highest message rowid consumed. The final result
// reports whether the read completed: activity is a secondary observation and
// must never cost a cycle its usage events, so a failure here is reported by
// holding the checkpoint back rather than by failing the source.
//
// last holds the last calls read per session. The returned map also covers the
// calls of this read, with the copies that it did not emit. A nil
// last with a watermark comes from an older version of this adapter; only then
// is usageMark, the ledger watermark before this pass, needed.
func collectActivity(ctx context.Context, db *sql.DB, path string, watermark, usageMark int64, last map[string]lastCall) ([]model.ActivityEvent, int64, map[string]lastCall, bool) {
	if last == nil && watermark > 0 {
		var err error
		if last, err = lastCalls(ctx, db, watermark, usageMark); err != nil {
			return nil, watermark, nil, false
		}
	}
	rows, err := db.QueryContext(ctx, activityQuery, watermark)
	if err != nil {
		return nil, watermark, last, false
	}
	defer rows.Close()

	next := make(map[string]lastCall, len(last))
	for id, l := range last {
		next[id] = lastCall{TS: l.TS, Messages: maps.Clone(l.Messages)}
	}

	type found struct {
		calls []model.ActivityEvent
		early bool
		key   copyKey
	}
	var (
		messages []found
		anyEarly bool
		consumed = watermark
		clean    = true
	)
	for rows.Next() {
		if ctx.Err() != nil {
			return nil, watermark, last, false
		}
		var (
			rowID      int64
			messageID  sql.NullString
			sessionID  string
			createdTS  int64
			content    sql.NullString
			workingDir sql.NullString
			rewritten  bool
			early      bool
		)
		if err := rows.Scan(&rowID, &messageID, &sessionID, &createdTS, &content, &workingDir, &rewritten, &early); err != nil {
			clean = false
			continue
		}
		if content.Valid && content.String != "" {
			f := found{early: early, calls: messageCalls(
				[]byte(content.String), rowID, messageID.String, sessionID,
				createdTS, strings.TrimSpace(workingDir.String), path)}
			if len(f.calls) > 0 {
				next[sessionID] = next[sessionID].add(createdTS, messageID.String)
				if !rewritten || !last[sessionID].covers(createdTS, messageID.String) {
					if early {
						anyEarly = true
						f.key = copyKey{messageID.String, createdTS, requestKey([]byte(content.String))}
					}
					messages = append(messages, f)
				}
			}
		}
		if clean {
			consumed = rowID
		}
	}
	if rows.Err() != nil || !clean {
		return nil, watermark, last, false
	}
	rows.Close() // the database has one connection

	var oldest map[copyKey]string
	if anyEarly {
		if oldest, err = originals(ctx, db, watermark); err != nil {
			return nil, watermark, last, false
		}
	}
	var calls []model.ActivityEvent
	for _, f := range messages {
		if session, ok := oldest[f.key]; f.early && ok && session != f.calls[0].SessionID {
			continue // a copy of a message in an older session
		}
		calls = append(calls, f.calls...)
	}
	if err := dropDeleted(ctx, db, next); err != nil {
		return nil, watermark, last, false
	}
	return calls, consumed, next, true
}

// messageCalls turns one assistant message's content into activity rows.
//
// The names are resolved for the WHOLE message before any row is built, because
// TurnSeq and CallsInTurn describe the message's calls as a set: a goose
// assistant message is one turn, and a turn that requested three tools must say
// so on all three rows.
func messageCalls(content []byte, rowID int64, messageID, sessionID string, createdTS int64, project, path string) []model.ActivityEvent {
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil
	}
	var names []string
	for _, b := range blocks {
		if name, ok := callName(b); ok {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}

	ts := createdTS
	if ts > msTimestampThreshold {
		ts /= 1000
	}
	if ts <= 0 {
		// Undated: the same refusal buildEvent makes one file over, for the same
		// reason. activity_events stores event_time_unix NOT NULL and is
		// append-only, so a zero time.Time would land as year 1 — a row in every
		// all-time window, in a table with no UPDATE and no DELETE to take it
		// back out. messages.created_timestamp is NOT NULL and goose writes it
		// from the clock, so this is a corrupt or imported row, not a shape the
		// writer produces.
		return nil
	}
	when := time.Unix(ts, 0).UTC()

	out := make([]model.ActivityEvent, 0, len(names))
	for i, name := range names {
		out = append(out, model.ActivityEvent{
			Tool:      model.ToolGoose,
			Kind:      model.ActivityTool,
			Name:      name,
			SessionID: sessionID,
			Project:   project,
			// Model is left empty deliberately. usage_ledger and messages
			// disagree about it — the ledger records the model the provider
			// answered as ("gemma4:31b"), the session records the one that was
			// configured ("gemma4:31b-cloud") — and stamping a call with a model
			// no record ties to that call would be a guess wearing a field.
			EventTime: when,
			// NEVER attributed. usage_ledger carries no message id, and two of
			// its rows commonly share one created_timestamp (both rows of the
			// live tool-call session did), so the only available join is a
			// timestamp guess. An empty key makes the call unattributed, which
			// the store reports as unknown cost rather than as free.
			UsageDedupKey: "",
			MessageID:     messageID,
			TurnSeq:       i,
			CallsInTurn:   len(names),
			SourcePath:    path,
			DedupKey:      callKey(sessionID, rowID, i),
		})
	}
	return out
}

// callName resolves the name of one content block, reporting whether the block
// is a tool call at all.
//
// Goose's own convention is "<extension>__<tool>", which the provider sometimes
// sees whole and sometimes as a bare tool name with the extension in `_meta`
// (ToolRequest::tool_name_parts). Composing the two halves keeps `shell` from
// the developer extension distinct from `shell` from anything else; when the
// name already carries the prefix it is left exactly as goose wrote it.
func callName(b contentBlock) (string, bool) {
	if !b.isRequest() {
		return "", false
	}
	if b.ToolCall == nil || b.ToolCall.Value == nil {
		return "", false // {"status":"error"}: the model never made a valid call
	}
	name := strings.TrimSpace(b.ToolCall.Value.Name)
	if name == "" {
		return "", false
	}
	ext := ""
	if b.Meta != nil {
		ext = strings.TrimSpace(b.Meta.Extension)
	}
	if ext == "" || strings.HasPrefix(name, ext+"__") {
		return name, true
	}
	return ext + "__" + name, true
}

// callKey is the stable identity of one tool call: the message row it was
// written on plus its position among that row's calls.
//
// The position is an index within the RECORD, never a read position — a row's
// rowid is assigned once and never reassigned (AUTOINCREMENT), so the key is
// the same on every poll for as long as the row exists.
// The provider's own call id ("call_srht34n0") is deliberately not used: it is
// short and provider-generated, and nothing has counted it for uniqueness
// across a whole install, which is the standard of evidence an id has to meet
// before it becomes a dedup key.
func callKey(sessionID string, rowID int64, idx int) string {
	return model.ToolGoose + "|call|" + sessionID + "|" + strconv.FormatInt(rowID, 10) + "|" + strconv.Itoa(idx)
}
