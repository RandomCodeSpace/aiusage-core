package reasonix

import (
	"bufio"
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
	state := configVar.ReplaceAllStringFunc(strings.TrimSpace(storageState(f)), func(ref string) string {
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

// storageState reads the one-line string state of the [storage] table, which is
// the form that Reasonix writes. Other TOML forms, such as a dotted key or an
// inline table, name no directory here. No other key becomes a value.
func storageState(r io.Reader) string {
	inStorage := false
	for sc := bufio.NewScanner(r); sc.Scan(); {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			name, _, _ := strings.Cut(line[1:], "]")
			inStorage = strings.TrimSpace(name) == "storage"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inStorage || !ok || strings.Trim(key, " \t\"'") != "state" {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "'") {
			value, _, _ = strings.Cut(value[1:], "'")
			return value
		}
		quoted, err := strconv.QuotedPrefix(value)
		if err != nil {
			return ""
		}
		value, _ = strconv.Unquote(quoted)
		return value
	}
	return ""
}
