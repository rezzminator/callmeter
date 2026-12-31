// Package doctor is callmeter's plugin doctor, `callmeter doctor [--since
// RFC3339]`, run by plugins/callmeter/libexec/doctor: one line per check on
// stdout, `{ok|WARN|FAIL} {check}: {text}[ — fix: {fix}]`, read-only. The
// shared base comes first (log-dir, errors, warnings, lock, log-size), then
// callmeter's own (store, config, missed, binary), then the watch's
// (default-logs, omp, disk, modes, last-event, lost-events, write-hold, coverage,
// self-check, redact-check).
//
// Entry points:
//   - CLI: the `doctor` subcommand: flags, then every line, exit 0; 2 on a usage error.
//   - Run: every check's lines for one environment.
//   - Announce: the alarms a SessionStart owes the person (checks.go).
//
// Other files: checks.go, the alarm registry and the watch's checks.
package doctor

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/rezzminator/callmeter/internal/callmeter/command"

	"github.com/rezzminator/callmeter/internal/config"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Status is a line's verdict: ok healthy, WARN degraded or recent faults,
// FAIL broken or losing data.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "WARN"
	Fail Status = "FAIL"
)

// Line is one check's verdict.
type Line struct {
	Status      Status
	Check, Text string
	Fix         string // "" when there is none
}

// String is the line as printed: one line, control characters removed.
func (l Line) String() string {
	text := l.Text
	if l.Fix != "" {
		text += " — fix: " + l.Fix
	}
	return string(l.Status) + " " + l.Check + ": " + oneLine(text)
}

func oneLine(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, text)
}

// event is one entry of the event table: the status an error or warning event
// earns and the operator's fix.
type event struct {
	status Status
	fix    string
}

// events is every error and warning event callmeter writes. An error event
// absent here is WARN with no fix; a warning event absent here is only counted.
// FAIL marks an event that lost a recorded event.
var events = map[string]event{
	"store-failed":                   {Fail, "another process held callmeter.db or the disk refused the write; `fuser` on the store names a holder, and the msg names the cause"},
	"store-busy-gave-up":             {Fail, "a writer held callmeter.db's write lock past a hook's busy wait; find it with `fuser` on the store and let it finish"},
	"ledger-store-busy":              {Warn, "a writer held callmeter.db during a cost-ledger ingest; its lines wait for the next hook, and frequent rows name a long writer `fuser` on the store finds"},
	"hook-panic":                     {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"hook-terminated":                {Fail, "the hook was killed before its event was stored; frequent rows mean the host is overloaded"},
	"append-missed":                  {Fail, "an event was lost uncounted: make the plugin log directory writable"},
	"meter-failed":                   {Fail, "a usage-meter reading was not stored; the msg names the cause"},
	"meter-kept":                     {Warn, "a meter reading waits for a later run in readings.kept; see the store line"},
	"meter-panic":                    {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"report-panic":                   {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"redact-panic":                   {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"classify-panic":                 {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"backfill-panic":                 {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"import-readings-panic":          {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"install-ping-panic":             {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"hand-over-line-kept":            {Warn, "a hook's held line was not removed: its event is counted lost beside its own outcome; see the msg"},
	"hand-over-unguarded":            {Warn, "a run of its own got a hook's event with no line held for it: should it be killed, the loss is not counted"},
	"hand-over-failed":               {Warn, "a hook stopped before it was through could not start the run that finishes its event; the msg names the cause"},
	"heartbeat-failed":               {Warn, "the time of the last recorded event is not kept: make CALLMETER_HOME writable"},
	"run-count-failed":               {Warn, "a command's outcome was not counted; see the store line"},
	"store-mode-failed":              {Warn, "the store or its folder stays readable by others: make them yours, or set them to 600 and 700 by hand"},
	"log-level-invalid":              {Warn, "set CALLMETER_LOG_LEVEL to debug, info, warning or error, or unset it"},
	"backfill-failed":                {Warn, "the msg names the cause; rerun `callmeter backfill`"},
	"payload-unparsable":             {Warn, "the msg names the input: a cost-ledger line means fixing the tool writing CALLMETER_COST_LEDGER_DIR; a hook payload means reporting it with the plugin version"},
	"plugin-log-rows-dropped":        {Warn, "make the plugin log directory writable; the dropped rows are gone"},
	"missed-ingest-failed":           {Warn, "the missed.log lines wait for the next run; see the store line"},
	"missed-count-failed":            {Warn, "see the store line"},
	"config-failed":                  {Warn, "correct or remove config.json under CALLMETER_HOME; reports refuse to run until then"},
	"config-env-invalid":             {Warn, envFix},
	"import-failed":                  {Warn, "nothing was imported: fix what the msg names and run `callmeter import-readings` again"},
	"host-unread":                    {Warn, "a machine named for the weekly-limit report did not answer; the report names it and its figures read low"},
	"unhooked-failed":                {Warn, "the homes the hooks do not cover were not read; the next weekly-limit report reads them again"},
	"report-failed":                  {Warn, "the msg names the cause; rerun the report once it is fixed"},
	"parse-failed":                   {Warn, "the msg names the cause; the next report parses again"},
	"price-failed":                   {Warn, "the msg names the cause; the next report prices again"},
	"classify-failed":                {Warn, "the msg names the cause"},
	"redact-failed":                  {Warn, "the msg names the cause; rerun `callmeter redact`"},
	"redact-check-failed":            {Warn, "the store and logs were not checked; the msg names the cause"},
	"omp-panic":                      {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"omp-ingest-failed":              {Warn, "an omp chat was not read to its end; the next read goes on from there, or run `callmeter omp ingest --all`; the msg names the cause"},
	"omp-ingest-partial":             {Warn, "an omp chat was recorded with less; the msg names the line or value left out"},
	"omp-extension-failed":           {Warn, "the omp extension was not written or removed; the msg names the cause"},
	"omp-failed":                     {Warn, "the msg names the cause; rerun the command"},
	"trace-panic":                    {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"trace-failed":                   {Warn, "the msg names the cause; rerun `callmeter trace {id}`"},
	"reconcile-failed":               {Warn, "the comparison with transcripts did not run; the msg names the cause, rerun `callmeter reconcile`"},
	"zone-unreadable":                {Warn, "the machine's time zone could not be read; sessions keep none until it can"},
	"selfcheck-panic":                {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"reconcile-panic":                {Fail, "a callmeter bug: report the row's msg with the plugin version"},
	"selfcheck-start-failed":         {Warn, "the weekly self check did not start; the msg names the cause"},
	"selfcheck-step-failed":          {Warn, "a step of the weekly self check failed; run `callmeter selfcheck`"},
	"selfcheck-priority-failed":      {Warn, "the self check or `callmeter redact` ran at normal priority"},
	"alarm-failed":                   {Warn, "an alarm could not be kept or shown; the msg names the cause"},
	"transcript-unreadable":          {Warn, "the msg names the transcript and why it could not be read; make it readable"},
	"recover-skipped":                {Warn, "a quiet session's transcript could not be read; make it readable"},
	"recover-failed":                 {Warn, "the next report recovers again; the msg names the cause"},
	"prune-failed":                   {Warn, "the next report prunes again; the msg names the cause"},
	"older-rules-failed":             {Warn, "the next report counts again; the msg names the cause"},
	"ledger-unreadable":              {Warn, "make CALLMETER_COST_LEDGER_DIR readable, or unset it"},
	"host-unreadable":                {Warn, "the host name could not be read; sessions keep no host until it can"},
	"log-capped":                     {Warn, "a level file reached its cap and moved aside; find the event filling it"},
	"installping-failed":             {Warn, "the anonymous install count was not sent; it retries the next day"},
	"marketplace-auto-update-failed": {Warn, "the marketplace does not update itself; the msg names the cause"},
	"installping-id-replaced":        {Warn, "the install id file held no UUID and was replaced"},
}

// staleLock is the age past which a download lock no live wrapper still holds.
const staleLock = 60 * time.Second

// Env is what one doctor run reads.
type Env struct {
	Getenv  paths.Getenv
	Now     time.Time
	Since   time.Time
	Version string // the running binary's
	Root    string // the plugin root, holding .claude-plugin/plugin.json
	// Free reads the free bytes where a path lies; nil reads the disk.
	Free func(path string) (int64, error)
}

// CLI runs `callmeter doctor [--since RFC3339]`: every line on stdout, exit 0;
// a usage error on stderr, exit 2.
func CLI(args []string, stdout, stderr io.Writer, getenv paths.Getenv, now time.Time, version string) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	sinceArg := flags.String("since", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		command.Say(stderr, "%v", "usage: callmeter doctor [--since 2026-11-30T12:00:00Z]")
		return 2
	}
	since := now.Add(-24 * time.Hour)
	if *sinceArg != "" {
		parsed, err := time.Parse(time.RFC3339, *sinceArg)
		if err != nil {
			command.Say(stderr, "callmeter doctor: --since %q is not an RFC 3339 time: %v", *sinceArg, err)
			return 2
		}
		since = parsed
	}
	root := getenv("CLAUDE_PLUGIN_ROOT")
	if root == "" {
		root = "."
	}
	for _, line := range Run(Env{Getenv: getenv, Now: now, Since: since, Version: version, Root: root}) {
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// Run is every check's lines, the base checks first.
func Run(env Env) []Line {
	dir := paths.LogDir(env.Getenv)
	home, homeErr := paths.Home(env.Getenv)
	lines := []Line{logDirLine(dir)}
	lines = append(lines, levelLines(dir, "errors", env.Since)...)
	lines = append(lines, levelLines(dir, "warnings", env.Since)...)
	lines = append(lines, lockLines(home, homeErr, dir, env.Now)...)
	lines = append(lines, sizeLines(dir)...)
	lines = append(lines, storeLine(home, homeErr), configLine(home, homeErr, env.Getenv), missedLine(dir), binaryLine(env.Root, env.Version))
	return append(lines, watchLines(env, home, homeErr)...)
}

func logDirLine(dir string) Line {
	if dir == "" {
		return Line{Fail, "log-dir", "no log directory: PLUGIN_LOG_DIR and HOME are both unset", "set PLUGIN_LOG_DIR or HOME"}
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Line{Status: OK, Check: "log-dir", Text: dir + " absent: no rows yet"}
	case err != nil:
		return Line{Status: Fail, Check: "log-dir", Text: "could not read " + dir + ": " + err.Error()}
	case !info.IsDir():
		return Line{Fail, "log-dir", dir + " is not a directory", "move it aside; the next row creates the directory"}
	case !writable(dir):
		return Line{Fail, "log-dir", dir + " is not writable", "chmod u+rwx " + dir}
	}
	return Line{Status: OK, Check: "log-dir", Text: dir + " writable"}
}

// writable is whether this process may write path (access(2), W_OK, plus
// X_OK for a directory's entries).
func writable(path string) bool {
	const wOK, xOK = 0x2, 0x1
	mode := uint32(wOK)
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		mode |= xOK
	}
	return syscall.Access(path, mode) == nil
}

// tally is one event's rows since the cut.
type tally struct {
	count   int
	last    time.Time
	lastMsg string
}

// levelLines is the errors or warnings check over {level}.jsonl.1 and
// {level}.jsonl: one line per event (errors: every event; warnings: the
// table's), the rest of the warnings summed in one ok line.
func levelLines(dir, level string, since time.Time) []Line {
	cut := since.UTC().Format(time.RFC3339)
	if dir == "" {
		return []Line{{Status: Warn, Check: level, Text: "could not look: no log directory"}}
	}
	var lines []Line
	byEvent := map[string]*tally{}
	unread := false
	for _, name := range []string{level + ".jsonl.1", level + ".jsonl"} {
		path := filepath.Join(dir, name)
		bad, err := readRows(path, since, byEvent)
		if err != nil {
			unread = true
			lines = append(lines, Line{Status: Warn, Check: level, Text: "could not read " + path + ": " + err.Error()})
		}
		if bad > 0 {
			lines = append(lines, Line{Status: Warn, Check: level, Text: fmt.Sprintf("%d %s of %s %s not decode", bad, plural(bad, "row", "rows"), path, plural(bad, "does", "do"))})
		}
	}
	names := make([]string, 0, len(byEvent))
	for name := range byEvent {
		names = append(names, name)
	}
	sort.Strings(names)
	other, listed := 0, 0
	for _, name := range names {
		seen := byEvent[name]
		entry, known := events[name]
		if level == "warnings" && !known {
			other += seen.count
			continue
		}
		if !known {
			entry = event{status: Warn}
		}
		listed++
		lines = append(lines, Line{entry.status, level, fmt.Sprintf("%d %s %s since %s, last %s: %s", seen.count, name, plural(seen.count, "row", "rows"), cut, seen.last.UTC().Format(time.RFC3339), cutRunes(seen.lastMsg, 200)), entry.fix})
	}
	switch {
	case level == "warnings" && other > 0:
		lines = append(lines, Line{Status: OK, Check: level, Text: fmt.Sprintf("%d other warning %s since %s", other, plural(other, "row", "rows"), cut)})
	case listed == 0 && !unread: // a file it could not read is never "no rows"
		lines = append(lines, Line{Status: OK, Check: level, Text: fmt.Sprintf("no %s rows since %s", strings.TrimSuffix(level, "s"), cut)})
	}
	return lines
}

// readRows adds the rows of path whose ts is at or after since to byEvent and
// returns how many rows did not decode; an absent file is no rows.
func readRows(path string, since time.Time, byEvent map[string]*tally) (int, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()
	bad := 0
	reader := bufio.NewReaderSize(file, 64<<10)
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(strings.TrimSpace(string(raw))) > 0 {
			var row pluginlog.Row
			ts, err := time.Time{}, json.Unmarshal(raw, &row)
			if err == nil {
				ts, err = time.Parse(time.RFC3339Nano, row.TS)
			}
			switch {
			case err != nil:
				bad++
			case !ts.Before(since):
				seen := byEvent[row.Event]
				if seen == nil {
					seen = &tally{}
					byEvent[row.Event] = seen
				}
				seen.count++
				if !ts.Before(seen.last) {
					seen.last, seen.lastMsg = ts, row.Msg
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return bad, nil
		}
		if readErr != nil {
			return bad, readErr
		}
	}
}

// lockLines is the lock check over every lock callmeter takes: the wrapper's
// download lock {home}/bin/.lock-{version} (a file, or a directory from an
// older wrapper; no pid, its age is its token) and the missed.log claims
// {log dir}/missed.log.ingest-{pid}[-n] a hook holds under flock.
func lockLines(home string, homeErr error, dir string, now time.Time) []Line {
	var lines []Line
	held := 0
	if homeErr != nil {
		lines = append(lines, Line{Status: Warn, Check: "lock", Text: "could not look for the download lock: " + homeErr.Error()})
	} else {
		bin := filepath.Join(home, "bin")
		entries, err := os.ReadDir(bin)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			lines = append(lines, Line{Status: Warn, Check: "lock", Text: "could not read " + bin + ": " + err.Error()})
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".lock-") {
				continue
			}
			held++
			path := filepath.Join(bin, entry.Name())
			info, err := entry.Info()
			if err != nil {
				lines = append(lines, Line{Status: Warn, Check: "lock", Text: "could not read " + path + ": " + err.Error()})
				continue
			}
			age := now.Sub(info.ModTime()).Truncate(time.Second)
			if age <= staleLock {
				lines = append(lines, Line{Status: OK, Check: "lock", Text: fmt.Sprintf("%s held for %s by a download in progress", path, age)})
				continue
			}
			remove := "rm " + path
			if entry.IsDir() {
				remove = "rm -r " + path
			}
			lines = append(lines, Line{Warn, "lock", fmt.Sprintf("%s held since %s, older than the 60 s a download takes", path, info.ModTime().UTC().Format(time.RFC3339)), remove})
		}
	}
	if dir != "" {
		claims, err := filepath.Glob(paths.Missed(dir) + ".ingest-*")
		if err != nil {
			lines = append(lines, Line{Status: Warn, Check: "lock", Text: "could not look for missed.log claims: " + err.Error()})
		}
		for _, path := range claims {
			held++
			lines = append(lines, claimLine(path))
		}
	}
	if held == 0 && len(lines) == 0 {
		lines = append(lines, Line{Status: OK, Check: "lock", Text: "no lock held"})
	}
	return lines
}

// claimLine is one missed.log claim: held by a live pid, or left by a dead one
// whose lines the next hook ingests.
func claimLine(path string) Line {
	suffix := strings.TrimPrefix(filepath.Base(path), "missed.log.ingest-")
	pid, err := strconv.Atoi(strings.SplitN(suffix, "-", 2)[0])
	if err != nil || pid <= 0 {
		return Line{Status: Warn, Check: "lock", Text: path + " names no holder pid"}
	}
	if alive(pid) {
		return Line{Status: OK, Check: "lock", Text: fmt.Sprintf("%s held by live pid %d", path, pid)}
	}
	since := "an unknown time"
	if info, err := os.Stat(path); err == nil {
		since = info.ModTime().UTC().Format(time.RFC3339)
	}
	return Line{Warn, "lock", fmt.Sprintf("%s claimed by dead pid %d since %s; its missed lines are not in the store yet", path, pid, since), "run any callmeter hook or `callmeter report faults` to ingest it; never rm it, its lines are uncounted lost events"}
}

// alive is whether pid names a running process (signal 0: delivered or refused).
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// sizeLines is the log-size check: a level file past 80 % of its cap.
func sizeLines(dir string) []Line {
	if dir == "" {
		return []Line{{Status: Warn, Check: "log-size", Text: "could not look: no log directory"}}
	}
	var lines []Line
	var largest string
	var largestSize int64 = -1
	for _, name := range []string{"errors.jsonl", "warnings.jsonl", "info.jsonl", "debug.jsonl"} {
		// debug.jsonl is a bounded ring; its size is no finding.
		if name == "debug.jsonl" {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			lines = append(lines, Line{Status: Warn, Check: "log-size", Text: "could not read " + path + ": " + err.Error()})
			continue
		}
		if info.Size() > largestSize {
			largest, largestSize = name, info.Size()
		}
		if info.Size() > pluginlog.CapBytes*8/10 {
			lines = append(lines, Line{Warn, "log-size", fmt.Sprintf("%s is %s, over 80 %% of the %s cap", path, mib(info.Size()), mib(pluginlog.CapBytes)), "find the event filling it; it moves aside at the cap"})
		}
	}
	if len(lines) == 0 {
		text := "no level files yet"
		if largestSize >= 0 {
			text = fmt.Sprintf("every level file under 80 %% of the %s cap, the largest %s at %s", mib(pluginlog.CapBytes), largest, mib(largestSize))
		}
		lines = append(lines, Line{Status: OK, Check: "log-size", Text: text})
	}
	return lines
}

func mib(size int64) string {
	return strconv.FormatFloat(float64(size)/(1<<20), 'f', 1, 64) + " MiB"
}

// storeHeader opens every SQLite database file.
const storeHeader = "SQLite format 3\x00"

// storeLine is the store check: CALLMETER_HOME and callmeter.db (with its
// -wal and -shm) readable and writable, the file a SQLite database. It reads
// the header bytes only: no SQLite connection, so no lock and no write.
func storeLine(home string, homeErr error) Line {
	if homeErr != nil {
		return Line{Fail, "store", "could not resolve CALLMETER_HOME: " + homeErr.Error(), "set CALLMETER_HOME or HOME"}
	}
	db := paths.Store(home)
	info, err := os.Stat(home)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Line{Status: OK, Check: "store", Text: "no store yet: " + home + " absent; the first hook creates it"}
	case err != nil:
		return Line{Status: Fail, Check: "store", Text: "could not read " + home + ": " + err.Error()}
	case !info.IsDir():
		return Line{Fail, "store", home + " is not a directory", "set CALLMETER_HOME to a directory"}
	case !writable(home):
		return Line{Fail, "store", home + " is not writable", "chmod u+rwx " + home}
	}
	file, err := os.Open(db)
	if errors.Is(err, fs.ErrNotExist) {
		return Line{Status: OK, Check: "store", Text: "no store yet at " + db + "; the first hook creates it"}
	}
	if err != nil {
		return Line{Fail, "store", "could not read " + db + ": " + err.Error(), "chmod u+rw " + db}
	}
	header := make([]byte, len(storeHeader))
	_, readErr := io.ReadFull(file, header)
	stat, statErr := file.Stat()
	if closeErr := file.Close(); readErr == nil {
		readErr = closeErr
	}
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return Line{Status: Fail, Check: "store", Text: "could not read " + db + ": " + readErr.Error()}
	}
	if statErr == nil && stat.Size() == 0 {
		// An opened store that has written nothing yet: SQLite's own empty database.
		return Line{Status: OK, Check: "store", Text: db + " empty: no row written yet"}
	}
	if string(header) != storeHeader {
		return Line{Fail, "store", db + " is not a SQLite database", "move it aside; the next hook starts a new store"}
	}
	for _, path := range []string{db, db + "-wal", db + "-shm"} {
		if _, err := os.Stat(path); err == nil && !writable(path) {
			return Line{Fail, "store", path + " is not writable", "chmod u+rw " + path}
		}
	}
	size := ""
	if statErr == nil {
		size = " (" + mib(stat.Size()) + ")"
	}
	return Line{Status: OK, Check: "store", Text: db + " readable and writable" + size}
}

// envFix is the fix of an option variable a report refused.
const envFix = "set " + paths.EnvRetentionDays + " to an integer from 0 to 36500, " + paths.EnvHosts + ", " +
	paths.EnvUnhookedRoots + " and " + paths.EnvCoverageSkipFolders + " to a JSON array of strings, or unset the one named"

// configLine is the config check: the settings file and option variable a
// report runs under (config.Resolve).
func configLine(home string, homeErr error, getenv paths.Getenv) Line {
	if homeErr != nil {
		return Line{Status: Warn, Check: "config", Text: "could not look: " + homeErr.Error()}
	}
	path := paths.Config(home)
	cfg, envErr, err := config.Resolve(path, getenv)
	switch {
	case err != nil:
		return Line{Warn, "config", err.Error(), "correct or remove " + path + "; reports refuse to run until then"}
	case envErr != nil:
		return Line{Warn, "config", envErr.Error(), envFix}
	case cfg.RetentionDays == 0:
		return Line{Status: OK, Check: "config", Text: "every row kept (retention_days unset or 0)"}
	}
	return Line{Status: OK, Check: "config", Text: fmt.Sprintf("rows kept %d days", cfg.RetentionDays)}
}

// missedLine is the missed check: lines in missed.log and its claims, each a
// hook event the wrapper or a stopped hook could not store, not yet counted
// in the store.
func missedLine(dir string) Line {
	if dir == "" {
		return Line{Status: Warn, Check: "missed", Text: "could not look: no log directory"}
	}
	path := paths.Missed(dir)
	claims, err := filepath.Glob(path + ".ingest-*")
	if err != nil {
		return Line{Status: Warn, Check: "missed", Text: "could not look for missed.log claims: " + err.Error()}
	}
	count, last := 0, ""
	for _, file := range append(claims, path) {
		raw, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Line{Status: Warn, Check: "missed", Text: "could not read " + file + ": " + err.Error()}
		}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			count++
			if fields := strings.Split(line, "\t"); len(fields) >= 3 {
				last = fields[1] + ": " + fields[2]
			}
		}
	}
	if count == 0 {
		return Line{Status: OK, Check: "missed", Text: "no missed hook lines wait for the store"}
	}
	return Line{Warn, "missed", fmt.Sprintf("%d missed hook %s wait in %s for the store, the last %s", count, plural(count, "line", "lines"), dir, cutRunes(last, 200)), "the next hook counts them as faults; lines that stay mean the store refuses them, see the store line"}
}

// binaryLine is the binary check: the running binary's version against the
// plugin's manifest.
func binaryLine(root, version string) Line {
	manifest := filepath.Join(root, ".claude-plugin", "plugin.json")
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return Line{Status: Warn, Check: "binary", Text: "callmeter " + version + "; could not read " + manifest + ": " + err.Error()}
	}
	var plugin struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &plugin); err != nil || plugin.Version == "" {
		return Line{Status: Warn, Check: "binary", Text: fmt.Sprintf("callmeter %s; %s names no version (%v)", version, manifest, err)}
	}
	if plugin.Version != version {
		return Line{Warn, "binary", fmt.Sprintf("callmeter %s runs the plugin %s", version, plugin.Version), "unset CALLMETER_BIN, or install the plugin's own binary"}
	}
	return Line{Status: OK, Check: "binary", Text: "callmeter " + version + " matches the plugin"}
}

func cutRunes(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return string(runes[:n])
	}
	return text
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
