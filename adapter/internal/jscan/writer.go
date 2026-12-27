package jscan

import (
	"encoding/json"
	"strconv"
)

// Writer builds the audit object of an allow-list, member by member, with the
// bytes that json.Marshal writes for a struct with the same fields. What a
// caller does not name cannot reach the ledger.
type Writer struct{ b []byte }

func (w *Writer) key(k string) {
	sep := byte(',')
	if w.b == nil {
		w.b, sep = make([]byte, 0, 256), '{'
	}
	w.b = append(appendString(append(w.b, sep), k), ':')
}

// Str writes a string and omits an empty one.
func (w *Writer) Str(k, v string) {
	if v != "" {
		w.key(k)
		w.b = appendString(w.b, v)
	}
}

// Int writes a count, zero included.
func (w *Writer) Int(k string, n int64) {
	w.key(k)
	w.b = strconv.AppendInt(w.b, n, 10)
}

// Opt writes a count and omits zero.
func (w *Writer) Opt(k string, n int64) {
	if n != 0 {
		w.Int(k, n)
	}
}

// Any writes a value of another type.
func (w *Writer) Any(k string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	w.key(k)
	w.b = append(w.b, b...)
}

func (w *Writer) String() string {
	if w.b == nil {
		return "{}"
	}
	return string(append(w.b, '}'))
}

func appendString(b []byte, s string) []byte {
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			quoted, _ := json.Marshal(s)
			return append(b, quoted...)
		}
	}
	return append(append(append(b, '"'), s...), '"')
}
