// Package extension holds callmeter.ts, the extension that tells callmeter when
// an omp (Oh My Pi) chat moved, and puts it into an omp home or takes it out.
package extension

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed callmeter.ts
var source []byte

// name is the extension's file under {omp home}/extensions.
const name = "callmeter.ts"

// mark opens every callmeter.ts this package wrote; a file without it is not
// callmeter's and is never overwritten or removed.
var mark = []byte("// callmeter's recorder for omp ")

// envLine is the source line Install fills with the settings of its own
// environment (settings).
const envLine = "const INSTALLED_ENV: Record<string, string> = "

// settings are the variables Install writes into the extension: omp is started
// from a shell, which lacks what Claude Code gives a plugin's hooks, and both
// must reach the same store and logs. CALLMETER_BIN is not one of them: it
// overrides a single run.
var settings = []string{
	"CALLMETER_HOME", "PLUGIN_LOG_DIR", "CALLMETER_LOG_LEVEL", "CALLMETER_COST_LEDGER_DIR",
	"CALLMETER_RETENTION_DAYS", "CALLMETER_HOSTS", "CALLMETER_UNHOOKED_ROOTS", "CALLMETER_COVERAGE_SKIP_FOLDERS",
}

// ErrForeign is a callmeter.ts in the way that callmeter did not write.
var ErrForeign = errors.New("not written by callmeter")

// Path is where the extension lies in the omp home.
func Path(home string) string { return filepath.Join(home, "extensions", name) }

// Install writes the extension into the omp home, whole or not at all, and
// leaves a file that already says the same alone. A callmeter.ts of another
// author is ErrForeign and stays.
func Install(home string) error {
	path := Path(home)
	installed, err := read(path)
	if err != nil {
		return err
	}
	want, err := fill()
	if err != nil {
		return err
	}
	if bytes.Equal(installed, want) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("omp extension: %w", err)
	}
	// omp loads every .ts file of the folder: the scratch name ends otherwise.
	scratch, err := os.CreateTemp(filepath.Dir(path), "."+name+".*")
	if err != nil {
		return fmt.Errorf("omp extension: %w", err)
	}
	_, err = scratch.Write(want)
	err = errors.Join(err, scratch.Chmod(0o644), scratch.Close())
	if err == nil {
		err = os.Rename(scratch.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("omp extension: %w", errors.Join(err, os.Remove(scratch.Name())))
	}
	return nil
}

// Uninstall removes the extension from the omp home; one that is not there is
// done already. A callmeter.ts of another author is ErrForeign and stays.
func Uninstall(home string) error {
	installed, err := read(Path(home))
	if err != nil || installed == nil {
		return err
	}
	if err := os.Remove(Path(home)); err != nil {
		return fmt.Errorf("omp extension: %w", err)
	}
	return nil
}

// Current is whether the omp home has this binary's extension, whatever
// settings it was installed with.
func Current(home string) (bool, error) {
	installed, err := read(Path(home))
	if errors.Is(err, ErrForeign) {
		return false, nil
	}
	return err == nil && bytes.Equal(withoutEnv(installed), withoutEnv(source)), err
}

// read is the extension at path: nil when there is none, ErrForeign when it is
// not callmeter's.
func read(path string) ([]byte, error) {
	installed, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("omp extension: %w", err)
	}
	if !bytes.HasPrefix(installed, mark) {
		return nil, fmt.Errorf("omp extension: %s: %w", path, ErrForeign)
	}
	return installed, nil
}

// fill is the source with this process's settings in it.
func fill() ([]byte, error) {
	env := map[string]string{}
	for _, key := range settings {
		if value := os.Getenv(key); value != "" {
			env[key] = value
		}
	}
	values, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("omp extension: %w", err)
	}
	return bytes.Replace(source, []byte(envLine+"{};"), []byte(envLine+string(values)+";"), 1), nil
}

// withoutEnv is an extension's text less its line of settings.
func withoutEnv(text []byte) []byte {
	before, after, found := bytes.Cut(text, []byte(envLine))
	if !found {
		return text
	}
	_, after, _ = bytes.Cut(after, []byte("\n"))
	return append(bytes.Clone(before), after...)
}
