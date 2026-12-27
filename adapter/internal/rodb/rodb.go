// Package rodb opens a harness database that another process can be writing.
// mode=ro cannot write; immutable=1 is never used, because it can read a stale
// main file while the rows are in the WAL.
package rodb

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // the pure-Go driver, for CGO_ENABLED=0
)

// Open returns a read-only handle with one connection. It does not touch the
// file: the first query does.
func Open(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Stamp identifies the state of a database without opening it. A WAL commit
// changes only the WAL, so both files count. The tags are the checkpoint keys
// that crush and goose already store.
type Stamp struct {
	DBSize   int64 `json:"dbSize"`
	DBMTime  int64 `json:"dbMtime"`
	WALSize  int64 `json:"walSize"`
	WALMTime int64 `json:"walMtime"`
}

// Stat stamps a database. Take it before the read, so that a commit during the
// read is seen again.
func Stat(path string) (s Stamp) {
	s.DBSize, s.DBMTime = File(path)
	s.WALSize, s.WALMTime = File(path + "-wal")
	return s
}

// File returns the size and mtime of one file, or -1 and 0 without it.
func File(path string) (size, mtimeNS int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, 0
	}
	return fi.Size(), fi.ModTime().UnixNano()
}
