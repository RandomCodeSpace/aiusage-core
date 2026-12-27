package jscan

import (
	"encoding/json"
	"testing"
)

func FuzzWriterParity(f *testing.F) {
	f.Add("a<b>&\u2028\xff", int64(-5))
	f.Add("", int64(0))
	f.Add("plain \"q\" \\ \x7f é", int64(7))
	f.Fuzz(func(t *testing.T, s string, n int64) {
		want, _ := json.Marshal(struct {
			A string  `json:"a,omitempty"`
			B int64   `json:"b"`
			C int64   `json:"c,omitempty"`
			D *string `json:"d"`
		}{s, n, n, &s})
		var w Writer
		w.Str("a", s)
		w.Int("b", n)
		w.Opt("c", n)
		w.Any("d", s)
		if w.String() != string(want) {
			t.Fatalf("%s\n%s", w.String(), want)
		}
	})
}
