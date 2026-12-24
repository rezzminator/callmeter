package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// RedactUsage is the redact action's usage text.
const RedactUsage = `usage: callmeter redact [--check]
  --check: read the text columns of the store and of archive.db, and both logs,
  for an email address, a secret's shape or a field never declared, and print
  where and how many, never the value; changes nothing. In the store a secret starts a token and has 16 or
  more characters after its prefix, and an address in a command or a path is not
  counted: those are stored as typed.
  without it: rewrite the rows already stored, in the store and in archive.db,
  under the privacy rules (heredoc bodies and
  secrets cut out of Bash commands, free text and tool output replaced by its size), in
  short writes so hooks go on recording, and print the rows changed per column and
  the longest write; a run stopped halfway is finished by the next; never run automatically`

// Redact is `callmeter redact`: callmeter.Backfiller.Redact over the store and
// archive.db under
// CALLMETER_HOME, printing the rows changed per column. args starts with
// "redact". It returns the process exit code: 0 done (or no store to
// rewrite), 1 a store or archive error, 2 usage.
func Redact(args []string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	check := len(args) == 2 && args[0] == "redact" && args[1] == "--check"
	if !check && (len(args) != 1 || args[0] != "redact") {
		Say(stderr, "%v", RedactUsage)
		pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/redact.go#Redact", "invalid redact arguments")
		return 2
	}
	home, err := paths.Home(getenv)
	if err != nil {
		sayFailed(stderr, getenv, "error", "redact-failed", "internal/callmeter/command/redact.go#Redact", err, "callmeter redact")
		return 1
	}
	path := paths.Store(home)
	archive := filepath.Join(filepath.Dir(path), callmeter.ArchiveFile)
	if check {
		return redactCheck(home, path, archive, stdout, stderr, getenv)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stdout, "callmeter redact: no store at %s, nothing to rewrite\n", path)
	} else if err != nil {
		sayFailed(stderr, getenv, "error", "store-failed", "internal/callmeter/command/redact.go#Redact", err, "callmeter redact: store %s", path)
		return 1
	} else if code := redactFile(path, callmeter.OpenDB, stdout, stderr, getenv); code != 0 {
		return code
	}
	if _, err := os.Stat(archive); errors.Is(err, fs.ErrNotExist) {
		return 0
	} else if err != nil {
		sayFailed(stderr, getenv, "error", "store-failed", "internal/callmeter/command/redact.go#Redact", err, "callmeter redact: archive %s", archive)
		return 1
	}
	return redactFile(archive, callmeter.OpenArchive, stdout, stderr, getenv)
}

// redactFile rewrites one database, the store or its archive, and prints its
// figures under its path.
func redactFile(path string, open func(context.Context, string) (*callmeter.Store, error), stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/callmeter/command/redact.go#redactFile"
	ctx := pluginlog.With(context.Background(), pluginlog.Open("", getenv, stderr).Bind(""))
	db, err := open(ctx, path)
	if err != nil {
		sayFailed(stderr, getenv, "error", "redact-failed", where, err, "callmeter redact")
		return 1
	}
	b, pauseErr := pausingBackfiller(ctx, db, 0)
	counts, err := b.Redact(ctx)
	var emptied bool
	if err == nil {
		emptied, err = b.TruncateWAL(ctx)
	}
	err = errors.Join(err, *pauseErr)
	if closeErr := db.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close store %s: %w", path, closeErr))
	}
	if err != nil {
		sayFailed(stderr, getenv, "error", "redact-failed", "internal/callmeter/command/redact.go#redactFile", err, "callmeter redact (rows already rewritten stay rewritten; run it again to finish)")
		return 1
	}
	fmt.Fprintf(stdout, "callmeter redact: %s\n", path)
	for _, c := range counts {
		what := "rows rewritten"
		if c.Column == "command_parts" {
			what = "rows deleted (parsed again by the next report)"
		}
		fmt.Fprintf(stdout, "%-15s %d %s\n", c.Column, c.Rows, what)
		if len(c.Unreadable) > 0 {
			fmt.Fprintf(stdout, "%-15s %d rows could not be read and keep their stored text: %s\n",
				c.Column, len(c.Unreadable), strings.Join(c.Unreadable, ", "))
		}
	}
	fmt.Fprintf(stdout, "longest write lock held: %d ms\n", b.LongestMS)
	if !emptied {
		fmt.Fprintf(stdout, "%s-wal stayed in use and may still hold removed text: run callmeter redact again\n", path)
	}
	return 0
}

// redactCheck is `callmeter redact --check`: it stores how many it found, for
// doctor to say. A store or log it cannot read is exit 1 and stores nothing.
func redactCheck(home, path, archive string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/callmeter/command/redact.go#redactCheck"
	findings, err := findSensitive(path, archive, getenv)
	if err != nil {
		sayFailed(stderr, getenv, "error", "redact-check-failed", where, err, "callmeter redact --check: could not look")
		return 1
	}
	result := selfcheck.Redact{TS: clock.Real.Now().UnixMilli()}
	for _, f := range findings {
		fmt.Fprintf(stdout, "%s holds %s: %d\n", f.Column, f.What, f.N)
		result.Found += f.N
	}
	fmt.Fprintf(stdout, "callmeter redact --check: %d found\n", result.Found)
	if err := selfcheck.Write(selfcheck.RedactPath(home), result); err != nil {
		sayFailed(stderr, getenv, "error", "redact-check-failed", where, err, "callmeter redact --check")
		return 1
	}
	return 0
}

// checkFile is callmeter.Check over the database at path; a missing one has no
// findings.
func checkFile(path string) (findings []callmeter.Finding, err error) {
	ctx := context.Background()
	db, err := callmeter.OpenReadOnly(ctx, path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	findings, err = callmeter.Check(ctx, db.DB())
	if err := errors.Join(err, db.Close()); err != nil {
		return nil, fmt.Errorf("check %s: %w", path, err)
	}
	return findings, nil
}

// findSensitive checks the store and its archive, each when there is one, and
// both log folders: the one this process logs under and the default one under
// HOME. A finding in the archive is named by it.
func findSensitive(path, archive string, getenv paths.Getenv) (findings []callmeter.Finding, err error) {
	findings, err = checkFile(path)
	if err != nil {
		return nil, err
	}
	archived, err := checkFile(archive)
	if err != nil {
		return nil, err
	}
	for _, f := range archived {
		f.Column = callmeter.ArchiveFile + " " + f.Column
		findings = append(findings, f)
	}
	dirs := []string{paths.LogDir(getenv), pluginlog.Dir("", getenv("HOME"), "callmeter")}
	if dirs[1] == dirs[0] {
		dirs = dirs[:1]
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		found, err := pluginlog.Check(dir)
		if err != nil {
			return nil, err
		}
		keys := slices.SortedFunc(maps.Keys(found), func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
		for _, k := range keys {
			findings = append(findings, callmeter.Finding{Column: filepath.Join(dir, k[0]), What: k[1], N: found[k]})
		}
	}
	return findings, nil
}
