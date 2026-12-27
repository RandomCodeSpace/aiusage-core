package rodb

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func seed(tb testing.TB) string {
	name := "a ?#%.db"
	if runtime.GOOS == "windows" {
		name = "a #%.db"
	}
	p := filepath.Join(tb.TempDir(), name)
	slashed := filepath.ToSlash(p)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	w, err := sql.Open("sqlite", u.String())
	if err != nil {
		tb.Fatal(err)
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t(v) VALUES('x'),('y')"} {
		if _, err := w.Exec(q); err != nil {
			tb.Fatal(err)
		}
	}
	tb.Cleanup(func() { w.Close() })
	return p
}
func TestOpenCannotWriteAndSeesTheWAL(t *testing.T) {
	p := seed(t)
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows %d, %v", n, err)
	}
	if _, err := db.Exec("INSERT INTO t(v) VALUES('z')"); err == nil {
		t.Fatal("a read-only handle wrote")
	}
	if s := Stat(p); s.DBSize <= 0 || s.WALSize <= 0 || s != Stat(p) {
		t.Fatalf("stamp %+v", s)
	}
	if s := Stat(p + "none"); s != (Stamp{DBSize: -1, WALSize: -1}) {
		t.Fatalf("missing %+v", s)
	}
}
func BenchmarkOpenQuery(b *testing.B) {
	p := seed(b)
	b.ReportAllocs()
	for b.Loop() {
		db, _ := Open(p)
		var n int
		db.QueryRow("SELECT COUNT(*) FROM t").Scan(&n)
		db.Close()
	}
}
func BenchmarkStat(b *testing.B) {
	p := seed(b)
	b.ReportAllocs()
	for b.Loop() {
		Stat(p)
	}
}
