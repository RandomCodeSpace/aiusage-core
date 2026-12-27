// Package jscan reads JSON records in place: no reflection, no map, and no
// copy of a value that the caller does not ask for.
//
// Parse accepts exactly the text encoding/json accepts. Two rules differ from a
// struct decode: member names match case-sensitively, and the caller says how a
// value of the wrong type is treated, through Object.Bad.
package jscan

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Value is the raw text of one JSON value, a sub-slice of the parsed input.
// nil means that the member is absent.
type Value []byte

type member struct{ key, val []byte }

// Object is one parsed object. The zero value is ready for use, and a reused
// Object does not allocate. Its values are valid while the input is.
type Object struct {
	members []member
	// Bad names the first member that Str, Int or Obj found with a wrong type.
	// null and absent are not wrong: they read as the zero value.
	Bad string
}

// Parse validates raw as one JSON object and indexes its members.
func (o *Object) Parse(raw []byte) bool {
	o.members, o.Bad = o.members[:0], ""
	i := space(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return false
	}
	end := members(raw, i+1, 1, func(k, v []byte) { o.members = append(o.members, member{k, v}) })
	if end <= 0 || space(raw, end) != len(raw) {
		o.members = o.members[:0]
		return false
	}
	return true
}

// Valid reports whether raw is one JSON value.
func Valid(raw []byte) bool {
	end := value(raw, space(raw, 0), 0)
	return end > 0 && space(raw, end) == len(raw)
}

// Get returns a member, or nil. The last duplicate wins, as in encoding/json.
func (o *Object) Get(key string) Value {
	plainKey := strings.IndexByte(key, '\\') < 0 && utf8.ValidString(key)
	hasRepl := plainKey && strings.ContainsRune(key, utf8.RuneError)
	for i := len(o.members) - 1; i >= 0; i-- {
		k := o.members[i].key
		if plainKey && len(k) == len(key)+2 && string(k[1:len(k)-1]) == key {
			return o.members[i].val
		}
		if (bytes.IndexByte(k, '\\') >= 0 || hasRepl && !utf8.Valid(k)) && Value(k).Text() == key {
			return o.members[i].val
		}
	}
	return nil
}

func (o *Object) bad(key string) {
	if o.Bad == "" {
		o.Bad = key
	}
}

// Str returns a string member.
func (o *Object) Str(key string) string {
	v := o.Get(key)
	if len(v) > 0 && v[0] != '"' && v[0] != 'n' {
		o.bad(key)
	}
	return v.Text()
}

// Int returns an integer member.
func (o *Object) Int(key string) int64 {
	v := o.Get(key)
	n, ok := v.Int()
	if !ok && len(v) > 0 && v[0] != 'n' {
		o.bad(key)
	}
	return n
}

// Obj parses an object member into sub and reports whether it was one.
func (o *Object) Obj(key string, sub *Object) bool {
	v := o.Get(key)
	ok := sub.Parse(v)
	if !ok && len(v) > 0 && v[0] != 'n' {
		o.bad(key)
	}
	return ok
}

// Null reports an explicit null.
func (v Value) Null() bool { return len(v) > 0 && v[0] == 'n' }

// Text returns the string that v holds, or "".
func (v Value) Text() string {
	if len(v) < 2 || v[0] != '"' {
		return ""
	}
	body := v[1 : len(v)-1]
	for _, c := range body {
		if c == '\\' || c >= utf8.RuneSelf {
			var s string
			_ = json.Unmarshal(v, &s) // validated by Parse; this repairs bad UTF-8 too
			return s
		}
	}
	return string(body)
}

// Int returns the number that v holds, by the rules of an int64 struct field.
func (v Value) Int() (n int64, ok bool) {
	if len(v) == 0 || len(v) > 20 || v[0] != '-' && (v[0] < '0' || v[0] > '9') {
		return 0, false
	}
	if len(v) < 19 && v[0] != '-' {
		for _, c := range v {
			if c -= '0'; c > 9 {
				return 0, false
			}
			n = n*10 + int64(c)
		}
		return n, true
	}
	n, err := strconv.ParseInt(string(v), 10, 64)
	return n, err == nil
}

// Time returns the RFC 3339 instant that v holds, in UTC, or the zero time.
func (v Value) Time() time.Time { return ParseTime(v.Text()) }

// ParseTime reads an RFC 3339 stamp, or returns the zero time. One layout is
// enough: time.Parse accepts a fractional second that the layout omits.
func ParseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// Loose returns a count that the writer stored as a number or as a numeric
// string. A fraction is cut; a value that int64 cannot hold is refused.
func (v Value) Loose() (int64, bool) {
	if n, ok := v.Int(); ok {
		return n, true
	}
	s := string(v)
	if len(v) > 0 && v[0] == '"' {
		s = strings.TrimSpace(v.Text())
	}
	if len(s) == 0 || number([]byte(s), 0) != len(s) {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	} else if errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f > math.MinInt64 && f < math.MaxInt64) {
		return 0, false
	}
	return int64(f), true
}

// Items yields the elements of an array, and nothing for any other value.
func (v Value) Items() iter.Seq[Value] {
	return func(yield func(Value) bool) {
		if len(v) == 0 || v[0] != '[' {
			return
		}
		for i := space(v, 1); i < len(v) && v[i] != ']'; {
			end := value(v, i, 1)
			if end < 0 || !yield(v[i:end]) {
				return
			}
			if i = space(v, end); i < len(v) && v[i] == ',' {
				i = space(v, i+1)
			}
		}
	}
}

// maxDepth is the nesting limit of encoding/json.
const maxDepth = 10000

func space(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	return i
}

// members scans from after '{' to after the matching '}', or returns -1.
func members(b []byte, i, depth int, visit func(k, v []byte)) int {
	if depth > maxDepth {
		return -1
	}
	i = space(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1
	}
	for i < len(b) && b[i] == '"' {
		k := text(b, i)
		if k < 0 {
			return -1
		}
		c := space(b, k)
		if c >= len(b) || b[c] != ':' {
			return -1
		}
		from := space(b, c+1)
		end := value(b, from, depth)
		if end < 0 {
			return -1
		}
		if visit != nil {
			visit(b[i:k], b[from:end])
		}
		if i = space(b, end); i >= len(b) {
			return -1
		}
		switch b[i] {
		case '}':
			return i + 1
		case ',':
			i = space(b, i+1)
		default:
			return -1
		}
	}
	return -1
}

// value validates the value at i and returns the index after it, or -1.
func value(b []byte, i, depth int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		return text(b, i)
	case '{':
		return members(b, i+1, depth+1, nil)
	case '[':
		if depth >= maxDepth {
			return -1
		}
		if i = space(b, i+1); i < len(b) && b[i] == ']' {
			return i + 1
		}
		for {
			if i = value(b, i, depth+1); i < 0 {
				return -1
			}
			if i = space(b, i); i >= len(b) {
				return -1
			}
			if b[i] == ']' {
				return i + 1
			}
			if b[i] != ',' {
				return -1
			}
			i = space(b, i+1)
		}
	case 't':
		return word(b, i, "true")
	case 'f':
		return word(b, i, "false")
	case 'n':
		return word(b, i, "null")
	}
	return number(b, i)
}

func word(b []byte, i int, w string) int {
	if len(b)-i < len(w) || string(b[i:i+len(w)]) != w {
		return -1
	}
	return i + len(w)
}

func digits(b []byte, i int) int {
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	return i
}

func number(b []byte, i int) int {
	if b[i] == '-' {
		i++
	}
	end := digits(b, i)
	if end == i || b[i] == '0' && end > i+1 {
		return -1
	}
	if i = end; i < len(b) && b[i] == '.' {
		if end = digits(b, i+1); end == i+1 {
			return -1
		}
		i = end
	}
	if i < len(b) && b[i]|0x20 == 'e' {
		if i++; i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if end = digits(b, i); end == i {
			return -1
		}
		i = end
	}
	return i
}

const ones, highs = 0x0101010101010101, 0x8080808080808080

// text validates the string at i, eight bytes at a time while they are plain.
func text(b []byte, i int) int {
	for i++; ; {
		for i+8 <= len(b) {
			x := binary.LittleEndian.Uint64(b[i:])
			quote, slash := x^ones*'"', x^ones*'\\'
			if ((quote-ones)&^quote|(slash-ones)&^slash|(x-ones*0x20)&^x)&highs != 0 {
				break
			}
			i += 8
		}
		// The next stop, if any, is inside this word: walk to it.
		for i < len(b) && b[i] != '"' && b[i] != '\\' {
			if b[i] < 0x20 {
				return -1
			}
			i++
		}
		if i >= len(b) {
			return -1
		}
		if b[i] == '"' {
			return i + 1
		}
		if i+1 >= len(b) {
			return -1
		}
		switch b[i+1] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			i += 2
		case 'u':
			if i+6 > len(b) {
				return -1
			}
			for _, c := range b[i+2 : i+6] {
				if !(c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'f') {
					return -1
				}
			}
			i += 6
		default:
			return -1
		}
	}
}
