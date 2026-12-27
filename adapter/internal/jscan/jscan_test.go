package jscan

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func FuzzParity(f *testing.F) {
	for _, s := range []string{`{}`, `{"a":1}`, ` {"a":[1,-0.5e+3,true,false,null,"x\u00e9\n"],"b":{"c":""}} `, `{"a":01}`, `{"a":"\x"}`, "{\"a\":\"\x01\"}", `{"a":1,}`, `{"a":1}{`, `{"a":"\ud800"}`, `{"a":9223372036854775808}`, `{"a":-9223372036854775808}`, `{"a":1.0}`, `{"\u0061":7}`, `{"a":1,"a":2}`, "{\"a\":\"\xff\"}", `{"a":"long enough to fill words \" and more \\ text here"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		var o Object
		got := o.Parse(raw)
		var m map[string]json.RawMessage
		want := json.Unmarshal(raw, &m) == nil && m != nil
		if got != want {
			t.Fatalf("Parse(%q) = %v, encoding/json = %v", raw, got, want)
		}
		if !got {
			return
		}
		for k, v := range m {
			g := o.Get(k)
			if strings.ContainsRune(k, 0xfffd) {
				continue
			}
			if string(g) != string(v) {
				t.Fatalf("%q: member %q = %q, want %q", raw, k, g, v)
			}
			var s string
			if v[0] == '"' {
				json.Unmarshal(v, &s)
				if g.Text() != s {
					t.Fatalf("Text(%q) = %q, want %q", v, g.Text(), s)
				}
			}
			var n int64
			err := json.Unmarshal(v, &n)
			if gn, ok := g.Int(); string(v) != "null" && (ok != (err == nil) || ok && gn != n) {
				t.Fatalf("Int(%q) = %d %v, want %d %v", v, gn, ok, n, err)
			}
			var arr []json.RawMessage
			if v[0] == '[' {
				json.Unmarshal(v, &arr)
				i := 0
				for it := range g.Items() {
					if string(it) != string(arr[i]) {
						t.Fatalf("item %d", i)
					}
					i++
				}
				if i != len(arr) {
					t.Fatalf("items %d want %d", i, len(arr))
				}
			}
		}
	})
}

var line = []byte(`{"timestamp":"2026-12-01T10:00:00.200Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + strings.Repeat(`The quick brown fox jumps over the lazy dog. \n\"quoted\" code: if (a < b) { return; } `, 60) + `"}]}}`)

func BenchmarkParse(b *testing.B) {
	b.SetBytes(int64(len(line)))
	b.ReportAllocs()
	var o Object
	for b.Loop() {
		if !o.Parse(line) {
			b.Fatal()
		}
	}
}
func BenchmarkValid(b *testing.B) {
	b.SetBytes(int64(len(line)))
	b.ReportAllocs()
	for b.Loop() {
		json.Valid(line)
	}
}
func BenchmarkMapDecode(b *testing.B) {
	b.SetBytes(int64(len(line)))
	b.ReportAllocs()
	for b.Loop() {
		var m map[string]json.RawMessage
		json.Unmarshal(line, &m)
	}
}

func TestEdgeCases(t *testing.T) {
	// Bug 3: Object.Get escape/collision/invalid-UTF-8 parity.
	var o Object
	if !o.Parse([]byte(`{"a\nb":1}`)) || o.Get(`a\nb`) != nil || string(o.Get("a\nb")) != "1" {
		t.Fatalf("escape mismatch: raw=%q decoded=%q", o.Get(`a\nb`), o.Get("a\nb"))
	}
	if !o.Parse([]byte(`{"\\u0061":2,"\u0061":1}`)) || string(o.Get(`\u0061`)) != "2" || string(o.Get("a")) != "1" {
		t.Fatalf("collision mismatch: esc=%q a=%q", o.Get(`\u0061`), o.Get("a"))
	}
	if !o.Parse([]byte("{\"\xff\":42}")) || string(o.Get("\ufffd")) != "42" || o.Get("\xff") != nil {
		t.Fatalf("invalid UTF-8 mismatch: repl=%q raw=%q", o.Get("\ufffd"), o.Get("\xff"))
	}

	// Bug 4: Writer escapes keys and drops unmarshalable Any values.
	var w Writer
	w.Str(`bad"key`, "val")
	w.Any("nan", math.NaN())
	w.Int("ok", 3)
	if !json.Valid([]byte(w.String())) {
		t.Fatalf("invalid writer JSON: %s", w.String())
	}
	var wm map[string]any
	if err := json.Unmarshal([]byte(w.String()), &wm); err != nil || wm[`bad"key`] != "val" || wm["ok"] != float64(3) {
		t.Fatalf("writer decode mismatch: %v %#v", err, wm)
	}
	if _, exists := wm["nan"]; exists {
		t.Fatalf("writer emitted unmarshalable key: %s", w.String())
	}

	// Bug 8: maxDepth 10001 empty containers rejected.
	deepArr := []byte(strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1))
	if Valid(deepArr) {
		t.Fatal("accepted depth 10001 array")
	}
	deepObj := []byte(strings.Repeat(`{"a":`, maxDepth) + `{}` + strings.Repeat("}", maxDepth))
	if Valid(deepObj) || o.Parse(deepObj) {
		t.Fatal("accepted depth 10001 object")
	}

	// Bug 9: failed Parse resets stale members.
	if o.Parse([]byte(`{"a":1,"b":BAD}`)) || o.Get("a") != nil {
		t.Fatalf("stale members after bad parse: %q", o.Get("a"))
	}
	if o.Parse([]byte(`{"a":1} trailing`)) || o.Get("a") != nil {
		t.Fatalf("stale members after trailing garbage: %q", o.Get("a"))
	}

	// Bug 10: Value.Loose rejects out-of-range ints and Go hex/underscore floats.
	for _, bad := range []string{"-9223372036854775809", `"0x1p10"`, `"1_000"`, `"+5"`} {
		if n, ok := Value(bad).Loose(); ok {
			t.Fatalf("Loose(%s) = %d, want false", bad, n)
		}
	}
	if n, ok := Value("-9223372036854775808").Loose(); !ok || n != math.MinInt64 {
		t.Fatalf("Loose(MinInt64) = %d %v", n, ok)
	}
}
