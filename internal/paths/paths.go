// Package paths resolves every filesystem location callmeter reads or writes:
// its own state home and the files under it, and the Claude Code directories
// a hook reports. Each resolver takes the environment as a Getenv, never the
// process environment directly, so a test hands in a map.
package paths

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// EnvHome names the variable that overrides the state home.
const EnvHome = "CALLMETER_HOME"

// EnvRetentionDays names the variable that overrides config.json's
// retention_days.
const EnvRetentionDays = "CALLMETER_RETENTION_DAYS"

// EnvHosts and EnvUnhookedRoots name the variables that override config.json's
// hosts and unhooked_roots.
const (
	EnvHosts         = "CALLMETER_HOSTS"
	EnvUnhookedRoots = "CALLMETER_UNHOOKED_ROOTS"
	// EnvCoverageSkipFolders overrides config.json's coverage_skip_folders.
	EnvCoverageSkipFolders = "CALLMETER_COVERAGE_SKIP_FOLDERS"
)

// Getenv reads one environment variable: os.Getenv in production, a map
// lookup in a test.
type Getenv func(string) string

// Home is callmeter's state directory: $CALLMETER_HOME when set, else
// $XDG_STATE_HOME/callmeter when XDG_STATE_HOME is absolute, else
// $HOME/.local/state/callmeter. Inside go test with $CALLMETER_HOME empty it
// is an error, never the real home: a test that reaches here without its jail
// must fail loudly rather than write to a live store.
func Home(getenv Getenv) (string, error) {
	return resolveHome(getenv, testing.Testing())
}

// LiveHome is the directory Home names outside go test. It is for a guard that
// compares paths with the live store's and never opens or writes it.
func LiveHome(getenv Getenv) (string, error) {
	return resolveHome(getenv, false)
}

func resolveHome(getenv Getenv, underTest bool) (string, error) {
	if home := getenv(EnvHome); home != "" {
		return home, nil
	}
	if underTest {
		return "", fmt.Errorf("paths: %s is empty under go test; refusing to resolve the real state home", EnvHome)
	}
	if state := getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		return filepath.Join(state, "callmeter"), nil
	}
	user, err := userHome(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(user, ".local", "state", "callmeter"), nil
}

// Store is the database file under home.
func Store(home string) string { return filepath.Join(home, "callmeter.db") }

// Config is the optional settings file under home (internal/config).
func Config(home string) string { return filepath.Join(home, "config.json") }

// EnvPluginLogDir names the variable every plugin's logs go under, as
// {dir}/callmeter.
const EnvPluginLogDir = "PLUGIN_LOG_DIR"

// LogDir is the plugin log directory missed.log and the level
// files live in: $PLUGIN_LOG_DIR/callmeter, else
// $HOME/.local/state/callmeter/logs; "" (logging off) when neither is set.
// CALLMETER_HOME places the store, never the logs.
func LogDir(getenv Getenv) string {
	return pluginlog.Dir(getenv(EnvPluginLogDir), getenv("HOME"), "callmeter")
}

// Missed is the log the wrapper appends to when it could not run the binary,
// in the plugin log directory dir; "" when dir is.
func Missed(dir string) string { return inDir(dir, "missed.log") }

func inDir(dir, name string) string {
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

// BinCache is the cached binary of one version under home.
func BinCache(home, version string) string {
	return filepath.Join(home, "bin", version, "callmeter")
}

// SeatDir is the seat a hook ran from: $CLAUDE_CONFIG_DIR made absolute and
// clean, symlinks unresolved; unset or empty, $HOME/.claude.
func SeatDir(getenv Getenv) (string, error) {
	seat := getenv("CLAUDE_CONFIG_DIR")
	if seat == "" {
		return ConfigDir(getenv)
	}
	abs, err := filepath.Abs(seat)
	if err != nil {
		return "", fmt.Errorf("paths: make CLAUDE_CONFIG_DIR %q absolute: %w", seat, err)
	}
	return abs, nil
}

// AccountFile is the file Claude Code keeps the seat's signed-in account in:
// $CLAUDE_CONFIG_DIR/.claude.json when that is set, else $HOME/.claude.json
// (beside $HOME/.claude, never inside it).
func AccountFile(getenv Getenv) (string, error) {
	if getenv("CLAUDE_CONFIG_DIR") != "" {
		seat, err := SeatDir(getenv)
		if err != nil {
			return "", err
		}
		return filepath.Join(seat, ".claude.json"), nil
	}
	user, err := userHome(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(user, ".claude.json"), nil
}

// ConfigDir is the user's own Claude Code directory, $HOME/.claude.
func ConfigDir(getenv Getenv) (string, error) {
	user, err := userHome(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(user, ".claude"), nil
}

func userHome(getenv Getenv) (string, error) {
	user := getenv("HOME")
	if user == "" {
		return "", errors.New("paths: HOME is empty")
	}
	return user, nil
}

// EnvCostLedgerDir names the variable that names the cost ledger's directory,
// the one another tool writes and callmeter only reads.
const EnvCostLedgerDir = "CALLMETER_COST_LEDGER_DIR"

// CostLedger is the directory of the optional cost ledger: $CALLMETER_COST_LEDGER_DIR,
// "" when it is unset, and then no ledger is read. callmeter reads it as data
// and never requires it to exist.
func CostLedger(getenv Getenv) string {
	return getenv(EnvCostLedgerDir)
}
