package pi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/jscan"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/rodb"
	"github.com/RandomCodeSpace/aiusage-core/adapter/internal/tail"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// OpenClaw 2026.8.1 moved the sessions to a database for each agent. A row of
// transcript_events is one former line, with the same keys, so a session that was
// imported does not count again. The text of a row is in event_json, in event_zstd
// (2026.9.6), or in a cold archive, sessions/cold/<sha256>.jsonl.zst, for a session
// without activity for 30 days. Some versions also delete the rows of an archive.
//
// The other tables hold sums of these rows, the trajectory or deleted sessions.
// They are not read.

const (
	maxEventBytes = 4 << 20  // the limit of the writer for one entry
	maxColdBytes  = 64 << 20 // the limit of the writer for one archive
)

var eventDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxEventBytes))

// dbCkpt is the checkpoint of a database. Files must stay the first member: the
// start of the text tells that nothing changed.
type dbCkpt struct {
	Files    dbStamp              `json:"files"`
	Sessions map[string]dbSession `json:"sessions,omitempty"`
	// Copies has the end of the usage key of each unmarked copy. A fork can have
	// the copy without the original.
	Copies []string `json:"copies,omitempty"`
}

type dbStamp struct {
	Size     int64 `json:"size"`
	MTime    int64 `json:"mtime"`
	WALSize  int64 `json:"walSize"`
	WALMTime int64 `json:"walMtime"`
}

// dbSession is the position in one session. Generation changes when OpenClaw
// replaces rows. An answer that is not newer than Newest is a copy.
type dbSession struct {
	Seq        int64     `json:"seq"`
	Generation string    `json:"gen,omitempty"`
	Newest     int64     `json:"newest,omitempty"`
	State      ckptState `json:"state"`
}

// collectDB reads the new rows of one database, in one snapshot. A session that
// fails keeps its old position and does not stop the others.
func (a Adapter) collectDB(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (obs adapter.Observation, err error) {
	fail := func(what string, err error) (adapter.Observation, error) {
		return adapter.Observation{}, fmt.Errorf("%s: %s %s: %w", a.tool, what, src.Path, err)
	}
	stamp := rodb.Stat(src.Path)
	if stamp.DBSize < 0 {
		return fail("stat", fs.ErrNotExist)
	}
	files := dbStamp{stamp.DBSize, stamp.DBMTime, max(stamp.WALSize, 0), stamp.WALMTime}
	var prev dbCkpt
	if cp != nil {
		text, _ := json.Marshal(files)
		if rest, ok := strings.CutPrefix(cp.State, `{"files":`); ok && strings.HasPrefix(rest, string(text)) {
			return obs, nil
		}
		if json.Unmarshal([]byte(cp.State), &prev) != nil {
			prev = dbCkpt{}
		}
	}
	db, err := rodb.Open(src.Path)
	if err != nil {
		return fail("open", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fail("snapshot", err)
	}
	defer tx.Rollback()
	r := dbReader{Adapter: a, tx: tx, path: src.Path, copies: map[string]bool{}}
	for _, key := range prev.Copies {
		r.copies[key] = true
	}
	heads, err := r.heads(ctx)
	if err != nil {
		return fail("read", err)
	}
	next := dbCkpt{Files: files, Sessions: map[string]dbSession{}}
	var errs []error
	for _, h := range heads {
		old, known := prev.Sessions[h.id]
		resume := known && old.Generation == h.generation && old.Seq <= h.seq
		if resume && old.Seq == h.seq {
			next.Sessions[h.id] = old
			continue
		}
		var got adapter.Observation
		pos, err := r.session(ctx, h, old, resume, &got)
		if errors.Is(err, errCopied) {
			got = adapter.Observation{}
			pos, err = r.session(ctx, h, dbSession{}, false, &got)
		}
		if ctx.Err() != nil {
			return adapter.Observation{}, ctx.Err()
		}
		obs.Events, obs.Activity = append(obs.Events, got.Events...), append(obs.Activity, got.Activity...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s session %s: %w", a.tool, src.Path, h.id, err))
			next.Files = dbStamp{} // the next pass tries it again
			pos = old
		}
		if err == nil || known {
			next.Sessions[h.id] = pos
		}
	}
	// A fork can come before its parent, so the copies go when all are known. The
	// original has the same calls.
	obs.Events = slices.DeleteFunc(obs.Events, func(e model.UsageEvent) bool { return r.copies[keyHash(e.DedupKey)] })
	obs.Activity = slices.DeleteFunc(obs.Activity, func(c model.ActivityEvent) bool {
		return c.UsageDedupKey != "" && r.copies[keyHash(c.UsageDedupKey)]
	})
	next.Copies = slices.Sorted(maps.Keys(r.copies))
	text, _ := json.Marshal(next)
	obs.Checkpoint = &model.SourceCheckpoint{
		Tool: a.tool, SourcePath: src.Path, Size: files.Size, MTimeNS: files.MTime, State: string(text),
	}
	return obs, errors.Join(errs...)
}

func keyHash(key string) string { return key[strings.LastIndexByte(key, '|')+1:] }

// dbReader reads the rows of one snapshot.
type dbReader struct {
	Adapter
	parser
	tx     *sql.Tx
	path   string
	copies map[string]bool
	plain  []byte // of a compressed row

	compressed, generations, cold, chunks bool // the parts of the schema that came later
}

type dbHead struct {
	id, generation string
	seq            int64 // the last one
}

// copyKey has the facts of an answer that a copy keeps.
type copyKey struct {
	at                        int64
	provider, model, response string
	counts                    [cacheWrite + 1]int64
}

var errCopied = errors.New("copied entry")

// session reads one session into obs, after from.Seq when it resumes there.
//
// OpenClaw writes the end of a branch again when it changes an entry in it. Newer
// versions mark such a copy. In an older one it is an answer with the time, the
// model and the counts of an earlier row. When a new row is older than the last
// answer, errCopied asks for a read from the start, which can find the original.
func (r *dbReader) session(ctx context.Context, h dbHead, from dbSession, resume bool, obs *adapter.Observation) (dbSession, error) {
	pos, after := dbSession{Seq: h.seq, Generation: h.generation}, int64(-1)
	if resume {
		after, pos.State, pos.Newest = from.Seq, from.State, from.Newest
	}
	first, seen := !resume, map[copyKey]bool{}
	var damage error // the first damaged row
	more := 0
	err := r.each(ctx, h, after, func(seq int64, raw []byte, err error) error {
		var e entry
		if e.damaged = err != nil; !e.damaged {
			e, err = r.parse(raw, first)
		}
		switch {
		case e.damaged && damage != nil:
			more++
			return nil
		case e.damaged:
			damage = fmt.Errorf("row %d: %w: %w", seq, adapter.ErrSourceFormat, err)
			return nil
		case err != nil:
			return fmt.Errorf("row %d: %w", seq, err)
		}
		first = false
		c := e.call
		if !e.copied && c.given && (e.kind == "message" || e.kind == "custom") && c.at > 0 && (c.n[input] != 0 || c.n[output] != 0) {
			if resume && c.at <= pos.Newest {
				return errCopied
			}
			key := copyKey{c.at, c.provider, c.model, c.responseID, [cacheWrite + 1]int64(c.n[:cacheWrite+1])}
			if seen[key] {
				var copied adapter.Observation
				r.apply(&copied, &pos.State, e, r.path)
				for _, ev := range copied.Events {
					r.copies[keyHash(ev.DedupKey)] = true
				}
				return nil
			}
			seen[key], pos.Newest = true, max(pos.Newest, c.at)
		}
		r.apply(obs, &pos.State, e, r.path)
		return nil
	})
	if more > 0 {
		damage = fmt.Errorf("%w (and %d more rows)", damage, more)
	}
	return pos, errors.Join(damage, err)
}

// schema finds the parts that this version of OpenClaw has. ok is false for a
// database without sessions, as before 2026.8.1.
func (r *dbReader) schema(ctx context.Context) (ok bool, err error) {
	rows, err := r.tx.QueryContext(ctx, `SELECT m.name, c.name FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type = 'table'
		AND (m.name GLOB 'transcript_*' OR m.name GLOB 'session_transcript_cold_*' OR m.name IN ('session_windows', 'session_nodes'))`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	tables := map[string]map[string]bool{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return false, err
		}
		if tables[table] == nil {
			tables[table] = map[string]bool{}
		}
		tables[table][column] = true
	}
	const archive = "session_id archive_name archive_sha256 archive_bytes event_count last_seq archive_blob "
	events, cold, chunks := tables["transcript_events"], tables["session_transcript_cold_archives"], tables["session_transcript_cold_archive_chunks"]
	r.compressed, r.generations = events["event_zstd"], tables["transcript_rewrite_watermarks"]["generation"]
	r.cold, r.chunks = cold != nil, chunks != nil
	missing := func(table map[string]bool, columns string) bool {
		return slices.ContainsFunc(strings.Fields(columns), func(c string) bool { return !table[c] })
	}
	switch {
	case rows.Err() != nil:
		return false, rows.Err()
	case events == nil && tables["session_windows"] == nil && tables["session_nodes"] == nil:
		return false, nil
	case events == nil:
		// A new table name must not look like an agent without sessions.
		return false, fmt.Errorf("%w: missing table transcript_events", adapter.ErrSourceFormat)
	case missing(events, "session_id seq event_json"):
		return false, fmt.Errorf("%w: missing columns in transcript_events", adapter.ErrSourceFormat)
	case r.cold && missing(cold, archive+"generation") || r.chunks && missing(chunks, archive+"chunk_index first_seq"):
		return false, fmt.Errorf("%w: missing columns in the cold archive tables", adapter.ErrSourceFormat)
	}
	return true, nil
}

// heads lists the sessions that have rows, an archive, or both. The recursive
// query jumps from one session to the next in the primary key, so its cost does
// not grow with the number of rows.
func (r *dbReader) heads(ctx context.Context) ([]dbHead, error) {
	if ok, err := r.schema(ctx); !ok {
		return nil, err
	}
	generation, archived := `''`, ``
	if r.generations {
		generation = `COALESCE((SELECT generation FROM transcript_rewrite_watermarks WHERE session_id = s.id), '')`
	}
	if r.cold {
		archived = ` UNION ALL SELECT session_id, last_seq, generation FROM session_transcript_cold_archives`
	}
	rows, err := r.tx.QueryContext(ctx, `WITH RECURSIVE s(id) AS (
			SELECT MIN(session_id) FROM transcript_events
			UNION ALL
			SELECT (SELECT MIN(session_id) FROM transcript_events WHERE session_id > s.id) FROM s WHERE s.id IS NOT NULL
		) SELECT id, (SELECT MAX(seq) FROM transcript_events WHERE session_id = s.id), `+generation+`
		FROM s WHERE id IS NOT NULL`+archived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]dbHead{}
	for rows.Next() {
		var h dbHead
		if err := rows.Scan(&h.id, &h.seq, &h.generation); err != nil {
			return nil, err
		}
		old := all[h.id]
		h.seq, h.generation = max(h.seq, old.seq), cmp.Or(old.generation, h.generation)
		all[h.id] = h
	}
	return slices.SortedFunc(maps.Values(all), func(a, b dbHead) int { return strings.Compare(a.id, b.id) }), rows.Err()
}

// each calls fn for the entries of a session after a sequence number, in order. An
// archive comes first: it stays complete while OpenClaw moves its entries back to
// the table. fn also gets the fault of a row that has no readable text.
func (r *dbReader) each(ctx context.Context, h dbHead, after int64, fn func(int64, []byte, error) error) error {
	archives, err := r.archives(ctx, h.id)
	if err != nil {
		return err
	}
	for _, c := range archives {
		if c.lastSeq > after {
			if err := r.eachCold(ctx, h.id, c, after, fn); err != nil {
				return fmt.Errorf("cold archive: %w", err)
			}
			after = c.lastSeq
		}
	}
	body := "NULL"
	if r.compressed {
		body = "event_zstd"
	}
	rows, err := r.tx.QueryContext(ctx, `SELECT seq, event_json, `+body+` FROM transcript_events
		WHERE session_id = ? AND seq > ? ORDER BY seq`, h.id, after)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var plain, packed sql.RawBytes
		if err := rows.Scan(&seq, &plain, &packed); err != nil {
			return err
		}
		raw, fault := []byte(plain), error(nil)
		if plain == nil && packed == nil {
			fault = errors.New("no content and no cold archive")
		} else if plain == nil {
			raw, fault = eventDecoder.DecodeAll(packed, r.plain[:0])
			r.plain = raw
		}
		if err := fn(seq, raw, fault); err != nil {
			return err
		}
	}
	return rows.Err()
}

// coldArchive is one archive file, or one chunk of a divided archive.
type coldArchive struct {
	chunk                            int64 // -1 for an archive that is not divided
	name, sha256                     string
	bytes, events, firstSeq, lastSeq int64
	embedded                         bool // its bytes are in the database, as in a backup
}

// archives lists the archives of one session in order.
func (r *dbReader) archives(ctx context.Context, session string) ([]coldArchive, error) {
	if !r.cold {
		return nil, nil
	}
	query := `SELECT -1 AS part, archive_name, archive_sha256, archive_bytes, event_count, -1, last_seq, archive_blob IS NOT NULL
		FROM session_transcript_cold_archives WHERE session_id = ?1`
	if r.chunks {
		query += ` UNION ALL SELECT chunk_index, archive_name, archive_sha256, archive_bytes, event_count, first_seq, last_seq,
			archive_blob IS NOT NULL FROM session_transcript_cold_archive_chunks WHERE session_id = ?1`
	}
	rows, err := r.tx.QueryContext(ctx, query+` ORDER BY part`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []coldArchive
	for rows.Next() {
		var c coldArchive
		if err := rows.Scan(&c.chunk, &c.name, &c.sha256, &c.bytes, &c.events, &c.firstSeq, &c.lastSeq, &c.embedded); err != nil {
			return nil, err
		}
		all = append(all, c)
	}
	if err := rows.Err(); err != nil || len(all) < 2 {
		return all, err
	}
	// The row of a divided archive has no file. It has the totals of the chunks.
	whole, chunks := all[0], all[1:]
	complete := whole.chunk < 0 && chunks[len(chunks)-1].lastSeq == whole.lastSeq
	for i, c := range chunks {
		complete = complete && c.chunk == int64(i) && (i == 0 || c.firstSeq > chunks[i-1].lastSeq)
		whole.events -= c.events
	}
	if !complete || whole.events != 0 {
		return nil, fmt.Errorf("%w: cold archive chunks are not complete", adapter.ErrSourceFormat)
	}
	return chunks, nil
}

// load returns the bytes of one archive after a check of their size and hash.
func (r *dbReader) load(ctx context.Context, session string, c coldArchive) (blob []byte, err error) {
	if c.bytes > maxColdBytes {
		return nil, fmt.Errorf("%s: more than %d bytes", c.name, int64(maxColdBytes))
	}
	if c.embedded {
		query, args := `SELECT archive_blob FROM session_transcript_cold_archives WHERE session_id = ?`, []any{session}
		if c.chunk >= 0 {
			query, args = `SELECT archive_blob FROM session_transcript_cold_archive_chunks WHERE session_id = ? AND chunk_index = ?`, []any{session, c.chunk}
		}
		err = r.tx.QueryRowContext(ctx, query, args...).Scan(&blob)
	} else {
		// The name comes from the database. It must not leave the directory.
		if strings.ContainsAny(c.name, `/\`) || !strings.HasSuffix(c.name, ".jsonl.zst") {
			return nil, fmt.Errorf("%w: archive name", adapter.ErrSourceFormat)
		}
		dir := filepath.Dir(r.path)
		if filepath.Base(dir) == "agent" {
			dir = filepath.Join(filepath.Dir(dir), dirSessions)
		}
		f, openErr := os.Open(filepath.Join(dir, "cold", c.name))
		if openErr != nil {
			return nil, openErr
		}
		defer f.Close()
		blob, err = io.ReadAll(io.LimitReader(f, c.bytes+1))
	}
	if sum := sha256.Sum256(blob); err == nil && (int64(len(blob)) != c.bytes || hex.EncodeToString(sum[:]) != c.sha256) {
		err = fmt.Errorf("%s: content does not match its registered size and hash", c.name)
	}
	return blob, err
}

// eachCold reads one archive. The number of entries and their range must agree
// with the database, so that a new form of record does not look like no usage.
func (r *dbReader) eachCold(ctx context.Context, session string, c coldArchive, after int64, fn func(int64, []byte, error) error) error {
	blob, err := r.load(ctx, session, c)
	if err != nil {
		return err
	}
	dec, err := zstd.NewReader(bytes.NewReader(blob), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer dec.Close()
	limited := &io.LimitedReader{R: dec, N: maxColdBytes + 1}
	lines := tail.New(limited, 0, maxLine)
	defer lines.Close()
	var line, row jscan.Object
	var events, last int64
	for lines.Next(ctx) {
		if len(lines.Raw) == 0 {
			continue
		}
		valid := line.Parse(lines.Raw)
		line.Obj("row", &row)
		kind, seq, text := line.Str("kind"), row.Int("seq"), row.Str("event_json")
		if limited.N > 0 && (!valid || line.Bad+row.Bad != "") {
			return fmt.Errorf("%w: %s: malformed record", adapter.ErrSourceFormat, c.name)
		}
		if kind != "event" {
			continue
		}
		if events == 0 && c.chunk >= 0 && seq != c.firstSeq {
			return fmt.Errorf("%w: %s: wrong first entry", adapter.ErrSourceFormat, c.name)
		}
		if events, last = events+1, seq; seq > after {
			if err := fn(seq, []byte(text), nil); err != nil {
				return err
			}
		}
	}
	switch {
	case lines.Err() != nil:
		return lines.Err()
	case limited.N <= 0:
		return fmt.Errorf("%s: more than %d bytes", c.name, int64(maxColdBytes))
	case events != c.events || last != c.lastSeq:
		return fmt.Errorf("%w: %s: %d entries to %d, want %d to %d", adapter.ErrSourceFormat, c.name, events, last, c.events, c.lastSeq)
	}
	return nil
}
