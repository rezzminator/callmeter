package installping

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/rezzminator/callmeter/internal/faultlog"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// idPattern is the contract's id rule: a lowercase UUIDv4.
var idPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// versionPattern is the Worker's version rule.
var versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]{1,32})?$`)

func idPath(home string) string  { return filepath.Join(home, "install-id") }
func dayPath(home string) string { return filepath.Join(home, "install-ping-day") }

func manifestPath(pluginRoot string) string {
	return filepath.Join(pluginRoot, ".claude-plugin", "plugin.json")
}

// manifestVersion is the version in the plugin manifest at path; an error when
// the file, the field or its shape is not there (nothing is then sent).
func manifestVersion(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the plugin manifest: %w", err)
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(content, &manifest); err != nil {
		return "", fmt.Errorf("decode the plugin manifest %s: %w", path, err)
	}
	if !versionPattern.MatchString(manifest.Version) {
		return "", fmt.Errorf("the plugin manifest %s holds version %q, want [v]MAJOR.MINOR.PATCH[-suffix]", path, manifest.Version)
	}
	return manifest.Version, nil
}

// loadID returns the install id, creating the id file when it is missing or
// replacing it when it does not hold a valid id; created reports that this
// call wrote it.
func loadID(sink faultlog.Sink, stderr io.Writer, home string) (id string, created bool, err error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", false, fmt.Errorf("create the state directory: %w", err)
	}
	path := idPath(home)
	content, err := os.ReadFile(path)
	switch {
	case err == nil:
		id = strings.TrimSpace(string(content))
		if idPattern.MatchString(id) {
			return id, false, nil
		}
		faultlog.Level(stderr, sink, pluginlog.Row{Level: "warning", Event: "installping-id-replaced", Msg: "the id file does not hold a lowercase UUIDv4",
			Where: "internal/installping/state.go#loadID", Detail: map[string]string{"path": path}})
		id = uuid.NewString()
		if err := writeFile(path, id+"\n"); err != nil {
			return "", false, fmt.Errorf("write the install id: %w", err)
		}
		return id, true, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", false, fmt.Errorf("read the install id: %w", err)
	}
	return createID(path)
}

// createID publishes a new id only where none exists yet: a complete scratch
// file is hard-linked to path, which fails when path exists, so two first
// starts racing each other keep the winner's id and count as one install.
func createID(path string) (string, bool, error) {
	id := uuid.NewString()
	scratch, err := scratchFile(path, id+"\n")
	if err != nil {
		return "", false, fmt.Errorf("write the install id: %w", err)
	}
	defer os.Remove(scratch)
	err = os.Link(scratch, path)
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return "", false, fmt.Errorf("publish the install id: %w", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read the install id another start created: %w", err)
	}
	id = strings.TrimSpace(string(content))
	if !idPattern.MatchString(id) {
		return "", false, fmt.Errorf("the install id another start created at %s is not a lowercase UUIDv4: %q", path, id)
	}
	return id, false, nil
}

// lastDay is the UTC day (YYYY-MM-DD) of the last stored ping, or "" when none.
func lastDay(home string) (string, error) {
	content, err := os.ReadFile(dayPath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the last ping day: %w", err)
	}
	return strings.TrimSpace(string(content)), nil
}

func recordDay(home, day string) error {
	if err := writeFile(dayPath(home), day+"\n"); err != nil {
		return fmt.Errorf("record the ping day: %w", err)
	}
	return nil
}

// writeFile replaces path with content atomically, mode 0600.
func writeFile(path, content string) error {
	scratch, err := scratchFile(path, content)
	if err != nil {
		return err
	}
	if err := os.Rename(scratch, path); err != nil {
		os.Remove(scratch)
		return fmt.Errorf("rename %s onto %s: %w", scratch, path, err)
	}
	return nil
}

// scratchFile writes content to a new 0600 file beside path and returns its name.
func scratchFile(path, content string) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create a scratch file beside %s: %w", path, err)
	}
	_, writeErr := file.WriteString(content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("write %s: %w", file.Name(), err)
	}
	return file.Name(), nil
}
