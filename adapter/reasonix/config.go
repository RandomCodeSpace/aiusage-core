package reasonix

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// configFileName is the global configuration in the Reasonix home. Only its
// storage.state key is read, because it can move the ledger.
const configFileName = "config.toml"

// maxConfigBytes bounds the read of config.toml. A larger file names no
// directory here.
const maxConfigBytes = 4 << 20

// configVar is the only variable form that Reasonix expands in config.toml. A
// plain $NAME stays literal there, and a default is not expanded again.
var configVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// configuredStatsDir returns the stats directory that storage.state names in the
// config.toml of the Reasonix home, or "" when it names none. Reasonix 2.x moves
// its ledger there. An override and REASONIX_STATE_HOME both outrank it.
func configuredStatsDir(cfg adapter.DiscoverConfig) string {
	if strings.TrimSpace(cfg.Overrides[model.ToolReasonix]) != "" || strings.TrimSpace(os.Getenv(StateHomeEnv)) != "" {
		return ""
	}
	home := stateRoot(cfg)
	if home == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(home, configFileName)) // read-only
	if err != nil {
		return ""
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil || len(body) > maxConfigBytes {
		return ""
	}
	state := configVar.ReplaceAllStringFunc(strings.TrimSpace(storageState(string(body))), func(ref string) string {
		part := configVar.FindStringSubmatch(ref)
		if v, ok := envValue(part[1]); ok && v != "" {
			return v
		}
		return part[2]
	})
	dir := expandTilde(state, cfg.Home)
	if !filepath.IsAbs(dir) {
		return "" // the writer resolves it against its own unknown directory
	}
	return filepath.Join(dir, statsDirName)
}

// storageState returns the string storage.state of a TOML text. Like the writer,
// it returns "" when it cannot read the complete text. No other value is kept.
func storageState(text string) string {
	s := tomlScan{rest: strings.TrimPrefix(text, "\ufeff")}
	var table []string
	for s.space(true); s.rest != "" && s.err == nil; s.space(true) {
		switch {
		case s.take("[["):
			s.key()
			s.want("]]")
			table = []string{"", ""} // an array of tables cannot be storage
		case s.take("["):
			table = s.key()
			s.want("]")
		default:
			s.pair(table)
		}
		s.space(false)
		if s.rest != "" && !strings.HasPrefix(s.rest, "\n") {
			s.fail()
		}
	}
	if s.err != nil {
		return ""
	}
	return s.state
}

// tomlScan walks the structure of a TOML text: tables, keys, strings, arrays and
// inline tables. It does not check numbers and dates.
type tomlScan struct {
	rest  string
	state string
	depth int
	err   error
}

func (s *tomlScan) fail() {
	s.err = errors.New("unreadable TOML")
	s.rest = ""
}

func (s *tomlScan) take(prefix string) bool {
	rest, ok := strings.CutPrefix(s.rest, prefix)
	s.rest = rest
	return ok
}

func (s *tomlScan) want(prefix string) {
	s.space(false)
	if !s.take(prefix) {
		s.fail()
	}
}

// space skips blanks and comments, and line ends when lines is true.
func (s *tomlScan) space(lines bool) {
	for {
		s.rest = strings.TrimLeft(s.rest, " \t\r")
		if strings.HasPrefix(s.rest, "#") {
			end := strings.IndexByte(s.rest, '\n')
			if end < 0 {
				end = len(s.rest)
			}
			s.rest = s.rest[end:]
		}
		if !lines || !s.take("\n") {
			return
		}
	}
}

// key reads a dotted key. Each part is bare or quoted.
func (s *tomlScan) key() []string {
	var parts []string
	for {
		s.space(false)
		if strings.HasPrefix(s.rest, `"`) || strings.HasPrefix(s.rest, "'") {
			parts = append(parts, s.text())
		} else {
			end := strings.IndexFunc(s.rest, func(r rune) bool {
				return r != '_' && r != '-' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
			})
			if end <= 0 {
				s.fail()
				return nil
			}
			parts = append(parts, s.rest[:end])
			s.rest = s.rest[end:]
		}
		s.space(false)
		if !s.take(".") {
			return parts
		}
	}
}

func (s *tomlScan) pair(table []string) {
	path := append(append([]string(nil), table...), s.key()...)
	s.want("=")
	s.value(path)
}

// value reads one value. It keeps only the string at the path storage.state.
func (s *tomlScan) value(path []string) {
	if s.depth++; s.depth > 100 {
		s.fail()
	}
	defer func() { s.depth-- }()
	s.space(false)
	switch {
	case strings.HasPrefix(s.rest, `"`), strings.HasPrefix(s.rest, "'"):
		text := s.text()
		// The writer's decoder ignores the case of the table name only.
		if len(path) == 2 && strings.EqualFold(path[0], "storage") && strings.TrimSpace(path[1]) == "state" {
			s.state = text
		}
	case s.take("["):
		for s.space(true); s.err == nil && !s.take("]"); s.space(true) {
			s.value(nil)
			if s.space(true); !s.take(",") && !strings.HasPrefix(s.rest, "]") {
				s.fail()
			}
		}
	case s.take("{"):
		for s.space(true); s.err == nil && !s.take("}"); s.space(true) {
			if path == nil {
				path = []string{"", ""}
			}
			s.pair(path)
			if s.space(true); !s.take(",") && !strings.HasPrefix(s.rest, "}") {
				s.fail()
			}
		}
	default:
		end := strings.IndexAny(s.rest, ",]}#\r\n")
		if end < 0 {
			end = len(s.rest)
		}
		if strings.TrimSpace(s.rest[:end]) == "" {
			s.fail()
			return
		}
		s.rest = s.rest[end:]
	}
}

// text reads one quoted string in any of the four TOML forms.
func (s *tomlScan) text() string {
	quote := s.rest[:1]
	multi := strings.HasPrefix(s.rest, strings.Repeat(quote, 3))
	if multi {
		s.rest = strings.TrimPrefix(strings.TrimPrefix(s.rest[3:], "\r"), "\n")
	} else {
		s.rest = s.rest[1:]
	}
	for i := 0; i < len(s.rest); i++ {
		switch {
		case s.rest[i] == '\\' && quote == `"`:
			i++
		case s.rest[i] == '\n' && !multi:
			s.fail()
			return ""
		case s.rest[i] == quote[0]:
			size := 1
			if multi {
				// Up to two quotes directly before the closing three are text.
				size = len(s.rest[i:]) - len(strings.TrimLeft(s.rest[i:], quote))
				if size < 3 {
					i += size - 1
					continue
				}
				i += min(size, 5) - 3
				size = 3
			}
			raw := s.rest[:i]
			s.rest = s.rest[i+size:]
			if quote == "'" {
				return raw
			}
			return unescape(raw)
		}
	}
	s.fail()
	return ""
}

// unescape resolves the escapes of a basic string. An escape that Go does not
// know stays as it is, because most strings here are never used.
func unescape(raw string) string {
	var b strings.Builder
	for raw != "" {
		if raw[0] != '\\' {
			b.WriteByte(raw[0])
			raw = raw[1:]
			continue
		}
		if next := strings.TrimLeft(raw[1:], " \t\r"); strings.HasPrefix(next, "\n") {
			raw = strings.TrimLeft(next, " \t\r\n") // a line-ending backslash
			continue
		}
		r, _, tail, err := strconv.UnquoteChar(raw, '"')
		if err != nil {
			b.WriteByte(raw[0])
			raw = raw[1:]
			continue
		}
		b.WriteRune(r)
		raw = tail
	}
	return b.String()
}
