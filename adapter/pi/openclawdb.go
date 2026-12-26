package pi

import (
	"bufio"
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
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
//     activity for 30 days. The row then has neither column. 2026.9.5 to
//     2026.11.9 delete the rows, and only the archive table has the session.
//
// NOT READ: session_usage_* tables (OpenClaw's own sums of these rows), the
// trajectory log, incognito databases, PostgreSQL stores, and the archives of
// sessions that the user deleted.

const (
	// maxEventBytes is the writer's own limit for one compressed entry.
	maxEventBytes = 4 << 20
	// maxColdBytes is the writer's own limit for one decompressed archive.
	maxColdBytes = 64 << 20
)

var eventDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxEventBytes))

// dbCkpt is the checkpoint of one agent database. Equal file stamps skip the
// database. Otherwise each session continues after its last sequence number.
type dbCkpt struct {
	Files    dbStamp              `json:"files"`
	Sessions map[string]dbSession `json:"sessions,omitempty"`
	// Copies holds the hash part of the usage key of each unmarked copy. A fork
	// can contain the copy without the original, so the copy must stay known.
	Copies []string `json:"copies,omitempty"`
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
	copies := make(map[string]struct{}, len(prev.Copies))
	for _, c := range prev.Copies {
		copies[c] = struct{}{}
	}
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
			got, pos, retry, err := a.readDBSession(ctx, r, h, old, tail, copies)
			if tail && retry {
				got, pos, _, err = a.readDBSession(ctx, r, h, dbSession{}, false, copies)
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
	// All sessions are read now, so a fork that came before its parent is clean too.
	dropCopies(&obs, copies)
	next.Copies = slices.Sorted(maps.Keys(copies))
	state, err := json.Marshal(next)
	if err != nil {
		return obs, errors.Join(diagnostics, err)
	}
	obs.Checkpoint = &model.SourceCheckpoint{
		Tool: a.tool, SourcePath: src.Path, Size: files.Size, MTimeNS: files.MTime, State: string(state),
	}
	return obs, diagnostics
}

// keyHash returns the last part of a usage key.
func keyHash(key string) string { return key[strings.LastIndexByte(key, '|')+1:] }

// dropCopies removes the usage of known copies, and the calls that name it. The
// original has the same calls.
func dropCopies(obs *adapter.Observation, copies map[string]struct{}) {
	if len(copies) == 0 {
		return
	}
	known := func(key string) bool {
		_, ok := copies[keyHash(key)]
		return ok
	}
	obs.Events = slices.DeleteFunc(obs.Events, func(e model.UsageEvent) bool { return known(e.DedupKey) })
	obs.Activity = slices.DeleteFunc(obs.Activity, func(c model.ActivityEvent) bool {
		return c.UsageDedupKey != "" && known(c.UsageDedupKey)
	})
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
// row. Its usage key goes into copies, because a fork takes over the copy with
// its id but not always the original.
//
// A marked copy can also be in a fork without its original. The parent session
// has the original, and OpenClaw does not bill the inherited part of a fork.
func (a Adapter) readDBSession(ctx context.Context, r dbReader, h dbHead, from dbSession, tail bool, copies map[string]struct{}) (obs adapter.Observation, pos dbSession, retry bool, err error) {
	pos = dbSession{Seq: h.seq, Generation: h.generation}
	after := int64(-1)
	if tail {
		after, pos.State, pos.Newest = from.Seq, from.State, from.Newest
	}
	first := !tail
	seen := map[copyKey]struct{}{}
	var (
		malformed error // the first bad row
		bad       int
	)
	err = r.each(ctx, h, after, func(seq int64, raw []byte, rowErr error) error {
		var e entry
		if rowErr == nil {
			rowErr = json.Unmarshal(raw, &e)
		}
		if rowErr != nil {
			// A bad row is visible but does not hide the rows after it.
			if bad++; bad == 1 {
				malformed = fmt.Errorf("row %d: %w: %w", seq, adapter.ErrSourceFormat, rowErr)
			}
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
				var copied adapter.Observation
				state := pos.State
				a.apply(&copied, &state, e, r.path)
				for _, ev := range copied.Events {
					copies[keyHash(ev.DedupKey)] = struct{}{}
				}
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
	if bad > 1 {
		malformed = fmt.Errorf("%w (and %d more rows)", malformed, bad-1)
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
	tx                      *sql.Tx
	path                    string
	compressed, generations bool
	cold, coldChunks        bool
}

// dbHead is one session and its last sequence number.
type dbHead struct {
	id, generation string
	seq            int64
}

// readSchema reports whether the database holds transcripts. OpenClaw 2026.6.1
// to 2026.7.x has the same file without them. The optional parts came later.
func (r *dbReader) readSchema(ctx context.Context) (bool, error) {
	const (
		archive = `'session_id','archive_name','archive_sha256','archive_bytes','event_count','last_seq','archive_blob'`
		parent  = `'generation'`
		chunk   = `'chunk_index','first_seq'`
	)
	var events, base, tables, cold, coldColumns, chunks, chunkColumns int
	err := r.tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events')),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events') WHERE name IN ('session_id','seq','event_json')),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_events') WHERE name = 'event_zstd'),
		(SELECT COUNT(*) FROM pragma_table_info('transcript_rewrite_watermarks') WHERE name = 'generation'),
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archives')),
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archives') WHERE name IN (`+archive+`,`+parent+`)),
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archive_chunks')),
		(SELECT COUNT(*) FROM pragma_table_info('session_transcript_cold_archive_chunks') WHERE name IN (`+archive+`,`+chunk+`))`).
		Scan(&events, &base, &r.compressed, &r.generations, &cold, &coldColumns, &chunks, &chunkColumns)
	if err != nil {
		return false, err
	}
	r.cold, r.coldChunks = cold > 0, chunks > 0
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
	if r.cold && coldColumns != 8 || r.coldChunks && chunkColumns != 9 {
		return false, fmt.Errorf("%w: missing columns in the cold archive tables", adapter.ErrSourceFormat)
	}
	return true, nil
}

// heads lists the sessions. The recursive query jumps from one session to the
// next in the primary key, so its cost does not grow with the number of rows. A
// session can have rows, an archive, or both.
func (r dbReader) heads(ctx context.Context) ([]dbHead, error) {
	generation := `''`
	if r.generations {
		generation = `COALESCE((SELECT generation FROM transcript_rewrite_watermarks WHERE session_id = s.id), '')`
	}
	all := map[string]dbHead{}
	read := func(query string) error {
		rows, err := r.tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h dbHead
			if err := rows.Scan(&h.id, &h.seq, &h.generation); err != nil {
				return err
			}
			if old, ok := all[h.id]; ok {
				h.seq, h.generation = max(h.seq, old.seq), cmp.Or(old.generation, h.generation)
			}
			all[h.id] = h
		}
		return rows.Err()
	}
	if err := read(`WITH RECURSIVE s(id) AS (
			SELECT MIN(session_id) FROM transcript_events
			UNION ALL
			SELECT (SELECT MIN(session_id) FROM transcript_events WHERE session_id > s.id) FROM s WHERE s.id IS NOT NULL
		) SELECT id, (SELECT MAX(seq) FROM transcript_events WHERE session_id = s.id), ` + generation + `
		FROM s WHERE id IS NOT NULL`); err != nil {
		return nil, err
	}
	if r.cold {
		if err := read(`SELECT session_id, last_seq, generation FROM session_transcript_cold_archives`); err != nil {
			return nil, err
		}
	}
	return slices.SortedFunc(maps.Values(all), func(a, b dbHead) int { return cmp.Compare(a.id, b.id) }), nil
}

// each calls fn for the entries of one session after a sequence number, in
// order. The archive of a cold session comes first: it stays complete while
// OpenClaw moves entries back to the table. fn also gets the fault of a row that
// has no readable content.
func (r dbReader) each(ctx context.Context, h dbHead, after int64, fn func(int64, []byte, error) error) error {
	archives, err := r.coldArchives(ctx, h.id)
	if err != nil {
		return err
	}
	for _, c := range archives {
		if c.lastSeq <= after {
			continue
		}
		if err := r.eachCold(ctx, h.id, c, after, fn); err != nil {
			return fmt.Errorf("cold archive: %w", err)
		}
		after = c.lastSeq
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
		var rowErr error
		if plain == nil && zipd == nil {
			rowErr = errors.New("no content and no cold archive")
		} else if plain == nil {
			raw, rowErr = eventDecoder.DecodeAll(zipd, nil)
		}
		if err := fn(seq, raw, rowErr); err != nil {
			return err
		}
	}
	return rows.Err()
}

// coldArchive is one registered archive file, or one chunk of a divided one.
// OpenClaw checks the same facts before it accepts an archive.
type coldArchive struct {
	chunk                            int64 // -1 for an archive that is not divided
	name, sha256                     string
	bytes, events, firstSeq, lastSeq int64
	embedded                         bool // the bytes are in the database, as in a backup
}

// coldArchives returns the archives of one session in order, or nothing for a
// session whose rows are all in the table. It does not load their content.
func (r dbReader) coldArchives(ctx context.Context, session string) ([]coldArchive, error) {
	if !r.cold {
		return nil, nil
	}
	list := func(query string) (out []coldArchive, err error) {
		rows, err := r.tx.QueryContext(ctx, query, session)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var c coldArchive
			if err := rows.Scan(&c.chunk, &c.name, &c.sha256, &c.bytes, &c.events, &c.firstSeq, &c.lastSeq, &c.embedded); err != nil {
				return nil, err
			}
			out = append(out, c)
		}
		return out, rows.Err()
	}
	whole, err := list(`SELECT -1, archive_name, archive_sha256, archive_bytes, event_count, -1, last_seq, archive_blob IS NOT NULL
		FROM session_transcript_cold_archives WHERE session_id = ?`)
	if err != nil || len(whole) == 0 || !r.coldChunks {
		return whole, err
	}
	chunks, err := list(`SELECT chunk_index, archive_name, archive_sha256, archive_bytes, event_count, first_seq, last_seq, archive_blob IS NOT NULL
		FROM session_transcript_cold_archive_chunks WHERE session_id = ? ORDER BY chunk_index`)
	if err != nil || len(chunks) == 0 {
		return whole, err
	}
	// The row of a divided archive has no file. It has the totals of the chunks.
	var events int64
	for i, c := range chunks {
		if c.chunk != int64(i) || i > 0 && c.firstSeq <= chunks[i-1].lastSeq {
			return nil, fmt.Errorf("%w: cold archive chunks are not complete", adapter.ErrSourceFormat)
		}
		events += c.events
	}
	if events != whole[0].events || chunks[len(chunks)-1].lastSeq != whole[0].lastSeq {
		return nil, fmt.Errorf("%w: cold archive chunks are not complete", adapter.ErrSourceFormat)
	}
	return chunks, nil
}

// openCold opens one archive after a check of its size and hash.
func (r dbReader) openCold(ctx context.Context, session string, c coldArchive) (io.ReadCloser, error) {
	var in interface {
		io.ReadSeeker
		io.Closer
	}
	if c.embedded {
		if c.bytes > maxColdBytes {
			return nil, fmt.Errorf("%s: more than %d bytes", c.name, int64(maxColdBytes))
		}
		query, args := `SELECT archive_blob FROM session_transcript_cold_archives WHERE session_id = ?`, []any{session}
		if c.chunk >= 0 {
			query, args = `SELECT archive_blob FROM session_transcript_cold_archive_chunks WHERE session_id = ? AND chunk_index = ?`, []any{session, c.chunk}
		}
		var blob []byte
		if err := r.tx.QueryRowContext(ctx, query, args...).Scan(&blob); err != nil {
			return nil, err
		}
		in = struct {
			io.ReadSeeker
			io.Closer
		}{bytes.NewReader(blob), io.NopCloser(nil)}
	} else {
		// The name comes from the database. It must not leave the directory.
		if c.name != filepath.Base(c.name) || strings.ContainsAny(c.name, `/\`) || !strings.HasSuffix(c.name, ".jsonl.zst") {
			return nil, fmt.Errorf("%w: archive name", adapter.ErrSourceFormat)
		}
		dir := filepath.Dir(r.path)
		if filepath.Base(dir) == "agent" {
			dir = filepath.Join(filepath.Dir(dir), dirSessions)
		}
		f, err := os.Open(filepath.Join(dir, "cold", c.name))
		if err != nil {
			return nil, err
		}
		in = f
	}
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(in, c.bytes+1))
	if err == nil && (n != c.bytes || hex.EncodeToString(sum.Sum(nil)) != c.sha256) {
		err = fmt.Errorf("%s: content does not match its registered size and hash", c.name)
	}
	if err == nil {
		_, err = in.Seek(0, io.SeekStart)
	}
	if err != nil {
		in.Close()
		return nil, err
	}
	return in, nil
}

// eachCold reads one archive. Its lines are records with a kind, and only the
// event records hold transcript entries. The number of entries and their range
// must agree with the database, so a new record form cannot pass as no usage.
func (r dbReader) eachCold(ctx context.Context, session string, c coldArchive, after int64, fn func(int64, []byte, error) error) error {
	f, err := r.openCold(ctx, session, c)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer z.Close()
	limited := &io.LimitedReader{R: z, N: maxColdBytes + 1}
	br := bufio.NewReaderSize(limited, 64*1024)
	var events, last int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, rerr := br.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		if limited.N <= 0 {
			return fmt.Errorf("%s: more than %d bytes", c.name, int64(maxColdBytes))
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
				return fmt.Errorf("%w: %w", adapter.ErrSourceFormat, err)
			}
			if rec.Kind == "event" {
				if events == 0 && c.chunk >= 0 && rec.Row.Seq != c.firstSeq {
					return fmt.Errorf("%w: %s: wrong first entry", adapter.ErrSourceFormat, c.name)
				}
				events, last = events+1, rec.Row.Seq
				if last > after {
					if err := fn(last, []byte(rec.Row.Event), nil); err != nil {
						return err
					}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if events != c.events || last != c.lastSeq {
		return fmt.Errorf("%w: %s: %d entries to %d, want %d to %d", adapter.ErrSourceFormat, c.name, events, last, c.events, c.lastSeq)
	}
	return nil
}
