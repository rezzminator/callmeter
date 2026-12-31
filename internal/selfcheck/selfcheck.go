// Package selfcheck is the weekly self check: the results its commands keep
// under CALLMETER_HOME/checks, the claim that lets one run at a time per
// machine, and the detached run of its steps. It opens no store: its steps do.
package selfcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Every is how old a result grows before the check runs again.
const Every = 7 * 24 * time.Hour

// retryAfter keeps a run that failed, or died, from starting again at once.
const retryAfter = 24 * time.Hour

// EnvSwitch set to "off" keeps the hooks from starting the check.
const EnvSwitch = "CALLMETER_SELF_CHECK"

// Command is the binary's subcommand that runs the steps.
const Command = "selfcheck"

// Steps are the program's own commands, run one after another.
var Steps = [][]string{{"backfill"}, {"reconcile", "--sample", "20"}, {"redact", "--check"}}

// Reconcile is the last comparison of a sample with the transcripts.
type Reconcile struct {
	TS         int64 `json:"ts"` // Unix ms
	Compared   int   `json:"compared"`
	Equal      int   `json:"equal"`
	Differ     int   `json:"differ"`
	Unknowable int   `json:"unknowable"`
	Seed       int64 `json:"seed"`
}

// Redact is the last privacy check: how many values it found that must not be there.
type Redact struct {
	TS    int64    `json:"ts"` // Unix ms
	Found int64    `json:"found"`
	Where []string `json:"where,omitempty"` // the column or file, the kind and the count of each finding, never a value
}

func dir(home string) string { return filepath.Join(home, "checks") }

// ReconcilePath and RedactPath are the result files under home.
func ReconcilePath(home string) string { return filepath.Join(dir(home), "reconcile.json") }
func RedactPath(home string) string    { return filepath.Join(dir(home), "redact.json") }

// Write puts v at path, whole or not at all, readable by its owner alone.
func Write(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("selfcheck: encode %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("selfcheck: create the directory of %s: %w", path, err)
	}
	scratch, err := os.CreateTemp(filepath.Dir(path), ".result-*")
	if err != nil {
		return fmt.Errorf("selfcheck: write %s: %w", path, err)
	}
	_, writeErr := scratch.Write(raw)
	if err := errors.Join(writeErr, scratch.Close()); err != nil {
		return errors.Join(fmt.Errorf("selfcheck: write %s: %w", path, err), os.Remove(scratch.Name()))
	}
	if err := os.Rename(scratch.Name(), path); err != nil {
		return errors.Join(fmt.Errorf("selfcheck: write %s: %w", path, err), os.Remove(scratch.Name()))
	}
	return nil
}

// Read fills v from path; found is false with no file, and an unreadable or
// undecodable one is an error, never "not found".
func Read(path string, v any) (found bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("selfcheck: read %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return false, fmt.Errorf("selfcheck: decode %s: %w", path, err)
	}
	return true, nil
}

// due reports whether a result is missing, unreadable or older than Every.
func due(home string, now time.Time) bool {
	for _, path := range []string{ReconcilePath(home), RedactPath(home)} {
		var result struct {
			TS int64 `json:"ts"`
		}
		found, err := Read(path, &result)
		if err != nil || !found || now.Sub(time.UnixMilli(result.TS)) > Every {
			return true
		}
	}
	return false
}

// Lock takes the machine's one place for what name says: a lock on
// checks/{name}, which the kernel drops when its last holder dies. nil with no
// error means another process holds it. It never waits.
func Lock(home, name string) (*os.File, error) {
	path := filepath.Join(dir(home), name)
	if err := os.MkdirAll(dir(home), 0o700); err != nil {
		return nil, fmt.Errorf("selfcheck: %s: %w", name, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("selfcheck: %s: %w", name, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, file.Close()
		}
		return nil, errors.Join(fmt.Errorf("selfcheck: lock %s: %w", path, err), file.Close())
	}
	return file, nil
}

// claim takes the lock on checks/claim. nil with no error is "not now":
// another process holds it, the results are fresh, or the last claim is
// younger than retryAfter.
func claim(home string, now time.Time) (*os.File, error) {
	file, err := Lock(home, "claim")
	if err != nil || file == nil {
		return nil, err
	}
	path := file.Name()
	raw := make([]byte, 32)
	n, _ := file.ReadAt(raw, 0) // an empty or short file: whatever it holds
	last, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw[:n])), 10, 64)
	if (parseErr == nil && now.Sub(time.UnixMilli(last)) < retryAfter) || !due(home, now) {
		return nil, file.Close()
	}
	stamp := strconv.FormatInt(now.UnixMilli(), 10)
	if _, err := file.WriteAt([]byte(stamp), 0); err != nil {
		return nil, errors.Join(fmt.Errorf("selfcheck: claim %s: %w", path, err), file.Close())
	}
	if err := file.Truncate(int64(len(stamp))); err != nil {
		return nil, errors.Join(fmt.Errorf("selfcheck: claim %s: %w", path, err), file.Close())
	}
	return file, nil
}

// Start starts `{exe} selfcheck` detached, in its own session, when a result is
// due and no other run holds the claim. The child inherits the claim.
func Start(home, exe string, now time.Time) (started bool, err error) {
	if !due(home, now) {
		return false, nil
	}
	file, err := claim(home, now)
	if err != nil || file == nil {
		return false, err
	}
	cmd := exec.Command(exe, Command)
	cmd.ExtraFiles = []*os.File{file}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return false, errors.Join(fmt.Errorf("selfcheck: start %s: %w", exe, err), file.Close())
	}
	return true, errors.Join(cmd.Process.Release(), file.Close())
}

// LowestPriority gives way to everything else on the machine, for what this
// goroutine does from now on and the processes it starts. Linux keeps the nice
// value per thread, so the goroutine stays on the one that lowered it.
func LowestPriority(ctx context.Context) {
	runtime.LockOSThread()
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, 19); err != nil {
		pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "selfcheck-priority-failed", Where: "internal/selfcheck/selfcheck.go#LowestPriority"}, err, nil)
	}
}

// Run runs the steps one after another at the lowest priority. A step that
// fails is logged and the rest still run; its own outcome is counted by the
// command. It returns 0 when every step ended well, else 1.
func Run(ctx context.Context, exe string) int {
	code := 0
	LowestPriority(ctx)
	defer runtime.UnlockOSThread()
	for _, step := range Steps {
		if err := exec.CommandContext(ctx, exe, step...).Run(); err != nil {
			code = 1
			pluginlog.From(ctx).Failed(pluginlog.Row{Event: "selfcheck-step-failed", Where: "internal/selfcheck/selfcheck.go#Run",
				Detail: pluginlog.Fields{pluginlog.FieldStep: step[0]}}, err, nil)
		}
	}
	return code
}
