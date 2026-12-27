package pricing

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// rows is a price table packed as sorted text: a "\t<fetch date>\t<digest of
// the model lines>" line, further "\t" lines with the license notice, then one "<key>\t<threshold>\t<rate>..." line for each model, columns in the
// order of Rates.cells. A lookup is a binary search on the text itself, so a
// table needs no decode and no heap: an embedded one stays in the read-only
// pages of the binary.
type rows string

// cells lists the rates in column order. The five long-context cells follow
// the seven base cells in the same bucket order.
func (r *Rates) cells() [12]*float64 {
	return [...]*float64{
		&r.Input, &r.Output, &r.CacheRead, &r.CacheWrite5m, &r.CacheWrite1h, &r.InputBatch, &r.OutputBatch,
		&r.Long.Input, &r.Long.Output, &r.Long.CacheRead, &r.Long.CacheWrite5m, &r.Long.CacheWrite1h,
	}
}

func pack(date string, models map[string]Rates) rows {
	var b []byte
	for _, key := range slices.Sorted(maps.Keys(models)) {
		if strings.ContainsAny(key, "\t\n") {
			continue
		}
		r := models[key]
		b = append(append(b, key...), '\t')
		if r.Free {
			b = append(b, "free"...)
		} else if r.Long.Threshold > 0 {
			b = strconv.AppendInt(b, r.Long.Threshold, 10)
		}
		for _, rate := range r.cells() {
			if b = append(b, '\t'); *rate != 0 {
				b = strconv.AppendFloat(b, *rate, 'g', -1, 64)
			}
		}
		b = append(bytes.TrimRight(b, "\t"), '\n')
	}
	return rows(fmt.Sprintf("\t%s\t%x\n%s", date, sha256.Sum256(b), b))
}

func unpack(line string) (r Rates) {
	col, rest, _ := strings.Cut(line, "\t")
	r.Free = col == "free"
	r.Long.Threshold, _ = strconv.ParseInt(col, 10, 64)
	for _, rate := range r.cells() {
		col, rest, _ = strings.Cut(rest, "\t")
		if col != "" {
			*rate, _ = strconv.ParseFloat(col, 64)
		}
	}
	return r
}

// head returns the fetch date and the digest. The digest identifies the rates
// alone: a new fetch date with the same prices keeps it.
func (t rows) head() (date, digest string) {
	line, _, _ := strings.Cut(strings.TrimPrefix(string(t), "\t"), "\n")
	date, digest, _ = strings.Cut(line, "\t")
	return date, digest
}

// valid checks the header, SHA-256 digest, line termination, and sorted key
// order of a disk-cached TSV table before trusting binary search over it.
func (t rows) valid() bool {
	if len(t) == 0 || t[0] != '\t' || t[len(t)-1] != '\n' {
		return false
	}
	first, rest, ok := strings.Cut(string(t[1:]), "\n")
	if !ok {
		return false
	}
	date, digest, ok := strings.Cut(first, "\t")
	if !ok || date == "" || len(digest) != 64 {
		return false
	}
	for strings.HasPrefix(rest, "\t") {
		_, rest, ok = strings.Cut(rest, "\n")
		if !ok {
			return false
		}
	}
	if fmt.Sprintf("%x", sha256.Sum256([]byte(rest))) != digest {
		return false
	}
	prev := ""
	for body := rest; body != ""; {
		line, next, _ := strings.Cut(body, "\n")
		key, _, hasTab := strings.Cut(line, "\t")
		if !hasTab || key == "" || (prev != "" && key <= prev) {
			return false
		}
		prev, body = key, next
	}
	return true
}

func (t rows) find(key string) (Rates, bool) {
	for lo, hi := 0, len(t); lo < hi; {
		start := lo + strings.LastIndexByte(string(t[lo:(lo+hi)/2]), '\n') + 1
		line, _, _ := strings.Cut(string(t[start:hi]), "\n")
		name, rest, _ := strings.Cut(line, "\t")
		switch c := strings.Compare(name, key); {
		case c == 0:
			return unpack(rest), true
		case c < 0:
			lo = start + len(line) + 1
		default:
			hi = start
		}
	}
	return Rates{}, false
}
