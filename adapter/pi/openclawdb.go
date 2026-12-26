package pi

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite" // register the pure-Go "sqlite" driver

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// OpenClaw 2026.8.1 moved the transcripts from JSONL files to a database for
// each agent. One row of transcript_events is one former JSONL line, addressed
// by (session_id, seq), and row 0 is the session header. The rows go through the
// same decode and the same dedup keys as the files, so a transcript that
// `openclaw doctor` imported does not count again.
//
// A row has its JSON in one of three places:
//   - event_json, plain text;
//   - event_zstd (2026.9.6 and later), for entries of 1 KiB and more;
//   - a cold archive, sessions/cold/<sha256>.jsonl.zst, for a session without
//     activity for 30 days. The row then has neither column.
//
// NOT READ: session_usage_* tables (OpenClaw's own sums of these rows), the
// trajectory log, incognito databases, PostgreSQL stores, and the archives of
// sessions that the user deleted.

const (
	// maxEventBytes is the writer's own limit for one compressed entry.
	maxEventBytes = 4 << 20
	// maxColdBytes limits one decompressed archive. The writer limits a chunk to
	// 64 MiB of entries plus its own search records.
	maxColdBytes = 256 << 20
)

var eventDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxEventBytes))

// dbCkpt is the checkpoint of one agent database. Equal file stamps skip the
// database. Otherwise each session continues after its last sequence number.
type dbCkpt struct {
	Files    dbStamp              `json:"files"`
	Sessions map[string]dbSession `json:"sessions,omitempty"`
}

type dbStamp struct {
	Size     int64 `json:"size"`
	MTime    int64 `json:"mtime"`
	WALSize  int64 `json:"walSize"`
	WALMTime int64 `json:"walMtime"`
}

// dbSession is the read position of one session. Generation changes when
// OpenClaw replaces stored rows, and then the session is read again from the
// start. Newest is the latest response time seen; an older one in a later row
// means that OpenClaw copied entries.
type dbSession struct {
	Seq        int64     `json:"seq"`
	Generation string    `json:"gen,omitempty"`
	Newest     int64     `json:"newest,omitempty"`
	State      ckptState `json:"state"`
}

func stampDB(path string) (dbStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return dbStamp{}, err
	}
	s := dbStamp{Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
	wal, err := os.Stat(path + "-wal")
	if err == nil {
		s.WALSize, s.WALMTime = wal.Size(), wal.ModTime().UnixNano()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return dbStamp{}, err
	}
	return s, nil
}

// collectDB reads the new transcript rows of one agent database in one
// read-only snapshot. A session that fails keeps its old position and does not
// stop the others.
func (a Adapter) collectDB(ctx context.Context, src adapter.Source, cp *model.SourceCheckpoint) (adapter.Observation, error) {
	files, err := stampDB(src.Path)
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: stat %s: %w", a.tool, src.Path, err)
	}
	var prev dbCkpt
	if cp != nil && cp.State != "" && json.Unmarshal([]byte(cp.State), &prev) == nil && prev.Files == files {
		return adapter.Observation{}, nil // unchanged: skip, keep stored checkpoint
	}
	abs, err := filepath.Abs(src.Path)
	if err != nil {
		return adapter.Observation{}, err
	}
	// mode=ro without immutable: the newest rows can be in the WAL.
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: open %s: %w", a.tool, src.Path, err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: snapshot %s: %w", a.tool, src.Path, err)
	}
	defer tx.Rollback()

	r := dbReader{tx: tx, path: abs}
	present, err := r.readSchema(ctx)
	if err != nil {
		return adapter.Observation{}, fmt.Errorf("%s: schema %s: %w", a.tool, src.Path, err)
	}
	next := dbCkpt{Files: files, Sessions: map[string]dbSession{}}
	var (
		obs         adapter.Observation
		diagnostics error
	)
	if present {
		heads, err := r.heads(ctx)
		if err != nil {
			return adapter.Observation{}, fmt.Errorf("%s: sessions %s: %w", a.tool, src.Path, err)
		}
		for _, h := range heads {
			old, known := prev.Sessions[h.id]
			if known && old.Seq == h.seq && old.Generation == h.generation {
				next.Sessions[h.id] = old
				continue
			}
			tail := known && old.Generation == h.generation && old.Seq < h.seq
			got, pos, retry, err := a.readDBSession(ctx, r, h, old, tail)
			if tail && retry {
				got, pos, _, err = a.readDBSession(ctx, r, h, dbSession{}, false)
			}
			if ctx.Err() != nil {
				return adapter.Observation{}, ctx.Err()
			}
			obs.Events = append(obs.Events, got.Events...)
			obs.Activity = append(obs.Activity, got.Activity...)
			if err != nil {
				diagnostics = errors.Join(diagnostics, fmt.Errorf("%s: %s session %s: %w", a.tool, src.Path, h.id, err))
				next.Files = dbStamp{} // try this session again in the next pass
				if known {
					next.Sessions[h.id] = old
				}
				continue
			}
			next.Sessions[h.id] = pos
		}
	}
	state, err := json.Marshal(next)
	if err != nil {
		return obs, errors.Join(diagnostics, err)
	}
	obs.Checkpoint = &model.SourceCheckpoint{
		Tool: a.tool, SourcePath: src.Path, Size: files.Size, MTimeNS: files.MTime, State: string(state),
	}
	return obs, diagnostics
}

// copyKey holds the facts of one response that stay the same when OpenClaw
// copies its message to a new entry.
type copyKey struct {
	at                                   int64
	provider, model, response            string
	input, output, cacheRead, cacheWrite int64
}

// readDBSession parses the rows of one session. With tail it continues after
// from.Seq, and retry reports that a copied entry needs a read from the start.
//
// COPIES. A rewrite, for example after a tool result was cut, appends the rest
// of the branch again under new entry ids. Newer versions mark each copy with
// supersedesEntryId, and apply skips it. Older versions with a database have no
// mark: 2026.10.10 does not write it and 2026.11.5 does. There a copy is a
// response with the same time in milliseconds, model and counters as an earlier
// row.
func (a Adapter) readDBSession(ctx context.Context, r dbReader, h dbHead, from dbSession, tail bool) (obs adapter.Observation, pos dbSession, retry bool, err error) {
	pos = dbSession{Seq: h.seq, Generation: h.generation}
	after := int64(-1)
	if tail {
		after, pos.State, pos.Newest = from.Seq, from.State, from.Newest
	}
	first := !tail
	seen := map[copyKey]struct{}{}
	var malformed error
	err = r.each(ctx, h, after, func(seq int64, raw []byte) error {
		var e entry
		if err := json.Unmarshal(raw, &e); err != nil {
			// One bad row is visible but does not hide the rows after it.
			malformed = errors.Join(malformed, fmt.Errorf("row %d: %w: %w", seq, adapter.ErrSourceFormat, err))
			return nil
		}
		if anchor := missingAnchor(e, first); anchor != "" {
			return fmt.Errorf("row %d: %w: missing or incompatible %s", seq, adapter.ErrSourceFormat, anchor)
		}
		first = false
		if key, ok := responseKey(e); ok {
			if tail && key.at <= pos.Newest {
				retry = true
				return errCopied
			}
			if _, dup := seen[key]; dup {
				return nil
			}
			seen[key] = struct{}{}
			pos.Newest = max(pos.Newest, key.at)
		}
		a.apply(&obs, &pos.State, e, r.path)
		return nil
	})
	if retry {
		return adapter.Observation{}, dbSession{}, true, nil
	}
	if err = errors.Join(malformed, err); err != nil {
		// Keep the rows before the fault. Their keys make a second read harmless.
		return obs, dbSession{}, false, err
	}
	return obs, pos, false, nil
}

var errCopied = errors.New("copied entry")

// responseKey returns the copy identity of an entry that carries usage. A marked
// copy has none, because apply skips it.
func responseKey(e entry) (copyKey, bool) {
	var (
		u *usage
		k copyKey
	)
	if e.SupersedesEntryID != "" {
		return k, false
	}
	if at := e.attempt(); at != nil {
		u, k = at.Usage, copyKey{at: millis(at.Timestamp), provider: at.Provider, model: at.Model}
	} else if m := e.Message; e.Type == "message" && m != nil && m.Role == "assistant" {
		u, k = m.Usage, copyKey{at: millis(m.Timestamp), provider: m.Provider, model: m.Model, response: m.ResponseID}
	}
	if u == nil || u.Input == nil || u.Output == nil || k.at <= 0 || (*u.Input == 0 && *u.Output == 0) {
		return copyKey{}, false
	}
	k.input, k.output, k.cacheRead, k.cacheWrite = *u.Input, *u.Output, u.CacheRead, u.CacheWrite
	return k, true
}

// dbReader reads transcript rows inside one snapshot.
type dbReader struct {
	tx                          *sql.Tx
	path                        string
	compressed, generations     bool
	cold, coldChunks, coldBlobs bool
}

// dbHead is one session and its last sequence number.
type dbHead struct {
	id, generation string
	seq            int64
}

// readSchema reports whether the database holds transcripts. OpenClaw 2026.6.1
// to 2026.7.x has the same file without them. The optional parts came later.
func (r *dbReader) readSchema(ctx context.Context) (bool, error) {
	var events, base, tables int
	err := r.tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events')),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events') WHERE name IN ('session_id','seq','event_json')),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events') WHERE name = 'event_zstd'),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_rewrite_watermarks') WHERE name = 'generation'),
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archives') WHERE name IN ('session_id','archive_name','archive_blob')) = 3,
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archive_chunks') WHERE name IN ('session_id','chunk_index','archive_name')) = 3,
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archive_chunks') WHERE name = 'archive_blob')`).
		Scan(&events, &base, &r.compressed, &r.generations, &r.cold, &r.coldChunks, &r.coldBlobs)
	if err != nil {
		return false, err
	}
	if events == 0 {
		// A new table name must not look like an agent without sessions.
		err := r.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('session_windows','session_nodes')`).Scan(&tables)
		if err == nil && tables > 0 {
			err = fmt.Errorf("%w: missing table transcript_events", adapter.ErrSourceFormat)
		}
		return false, err
	}
	if base != 3 {
		return false, fmt.Errorf("%w: missing columns in transcript_events", adapter.ErrSourceFormat)
	}
	return true, nil
}

// heads lists the sessions. The recursive query jumps from one session to the
// next in the primary key, so its cost does not grow with the number of rows.
func (r dbReader) heads(ctx context.Context) ([]dbHead, error) {
	generation := `''`
	if r.generations {
		generation = `COALESCE((SELECT generation FROM transcript_rewrite_watermarks WHERE session_id = s.id), '')`
	}
	rows, err := r.tx.QueryContext(ctx, `WITH RECURSIVE s(id) AS (
			SELECT MIN(session_id) FROM transcript_events
			UNION ALL
			SELECT (SELECT MIN(session_id) FROM transcript_events WHERE session_id > s.id) FROM s WHERE s.id IS NOT NULL
		) SELECT id, (SELECT MAX(seq) FROM transcript_events WHERE session_id = s.id), `+generation+`
		FROM s WHERE id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dbHead
	for rows.Next() {
		var h dbHead
		if err := rows.Scan(&h.id, &h.seq, &h.generation); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// each calls fn for the entries of one session after a sequence number, in
// order. The archive of a cold session comes first: it stays complete while
// OpenClaw moves entries back to the table.
func (r dbReader) each(ctx context.Context, h dbHead, after int64, fn func(int64, []byte) error) error {
	archives, err := r.coldArchives(ctx, h.id)
	if err != nil {
		return err
	}
	for _, open := range archives {
		last, err := eachCold(ctx, open, after, fn)
		if err != nil {
			return err
		}
		after = max(after, last)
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
		var (
			seq         int64
			plain, zipd sql.RawBytes
		)
		if err := rows.Scan(&seq, &plain, &zipd); err != nil {
			return err
		}
		raw := []byte(plain)
		if plain == nil {
			if zipd == nil {
				return fmt.Errorf("row %d: %w: no content and no cold archive", seq, adapter.ErrSourceFormat)
			}
			if raw, err = eventDecoder.DecodeAll(zipd, nil); err != nil {
				return fmt.Errorf("row %d: decompress: %w", seq, err)
			}
		}
		if err := fn(seq, raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

// coldArchives returns the archive files of one session in order, or nothing
// for a session whose rows are all in the table. A backup keeps the bytes in the
// database instead of in a file.
func (r dbReader) coldArchives(ctx context.Context, session string) ([]func() (io.ReadCloser, error), error) {
	if !r.cold {
		return nil, nil
	}
	query, args := `SELECT archive_name, archive_blob FROM session_transcript_cold_archives WHERE session_id = ?`, []any{session}
	if r.coldChunks {
		blob := "NULL"
		if r.coldBlobs {
			blob = "archive_blob"
		}
		// The parent row of a divided archive repeats no chunk. Use it only when
		// the session has no chunks.
		query = `SELECT archive_name, ` + blob + ` FROM (
				SELECT archive_name, archive_blob, chunk_index FROM session_transcript_cold_archive_chunks WHERE session_id = ?1
				UNION ALL
				SELECT archive_name, archive_blob, 0 FROM session_transcript_cold_archives WHERE session_id = ?1
					AND NOT EXISTS (SELECT 1 FROM session_transcript_cold_archive_chunks WHERE session_id = ?1)
			) ORDER BY chunk_index`
	}
	rows, err := r.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dir := filepath.Dir(r.path)
	if filepath.Base(dir) == "agent" {
		dir = filepath.Join(filepath.Dir(dir), dirSessions)
	}
	var out []func() (io.ReadCloser, error)
	for rows.Next() {
		var (
			name string
			blob []byte
		)
		if err := rows.Scan(&name, &blob); err != nil {
			return nil, err
		}
		if blob != nil {
			out = append(out, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(blob)), nil })
			continue
		}
		// The name comes from the database. It must not leave the directory.
		if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".jsonl.zst") {
			return nil, fmt.Errorf("%w: cold archive name", adapter.ErrSourceFormat)
		}
		path := filepath.Join(dir, "cold", name)
		out = append(out, func() (io.ReadCloser, error) { return os.Open(path) })
	}
	return out, rows.Err()
}

// eachCold reads one archive. Its lines are records with a kind, and only the
// event records hold transcript entries. It returns the last sequence number.
func eachCold(ctx context.Context, open func() (io.ReadCloser, error), after int64, fn func(int64, []byte) error) (int64, error) {
	f, err := open()
	if err != nil {
		return after, fmt.Errorf("cold archive: %w", err)
	}
	defer f.Close()
	z, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return after, fmt.Errorf("cold archive: %w", err)
	}
	defer z.Close()
	limited := &io.LimitedReader{R: z, N: maxColdBytes}
	br := bufio.NewReaderSize(limited, 64*1024)
	for {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		line, rerr := br.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			return after, fmt.Errorf("cold archive: %w", rerr)
		}
		if limited.N <= 0 {
			return after, fmt.Errorf("cold archive exceeds %d bytes", int64(maxColdBytes))
		}
		if len(bytes.TrimSpace(line)) > 0 {
			var rec struct {
				Kind string `json:"kind"`
				Row  struct {
					Seq   int64  `json:"seq"`
					Event string `json:"event_json"`
				} `json:"row"`
			}
			if err := json.Unmarshal(line, &rec); err != nil {
				return after, fmt.Errorf("cold archive: %w: %w", adapter.ErrSourceFormat, err)
			}
			if rec.Kind == "event" && rec.Row.Seq > after {
				if err := fn(rec.Row.Seq, []byte(rec.Row.Event)); err != nil {
					return after, err
				}
				after = rec.Row.Seq
			}
		}
		if rerr == io.EOF {
			return after, nil
		}
	}
}
