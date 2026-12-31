package doctor

// The watch: the alarm registry with what a SessionStart announces (Announce),
// and the checks of the store's recording.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/config"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/omp/extension"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// Alarm is one row of the alarm registry: every field of the design's table.
type Alarm struct {
	ID, Condition, Window, Grouping, Channel, Environment, FirstAction, Quiet string
}

const (
	alarmStopped = "recording-stopped"
	alarmDisk    = "disk-nearly-full"
)

const (
	channelMessage  = "systemMessage of the synchronous SessionStart hook, shown to the person and not to the model"
	environmentLive = "the live store only: CALLMETER_ALARMS=off in the test jail and e2e"
)

// Alarms is every alarm callmeter raises.
var Alarms = []Alarm{
	{ID: alarmStopped, Condition: "a SessionStart run ends failed with cause binary-missing, store-full, store-io, store-corrupt or schema",
		Window: "this run", Grouping: "one message until it holds no more, then the end once", Channel: channelMessage, Environment: environmentLive,
		FirstAction: "callmeter doctor", Quiet: "one busy store; a run stopped by a signal; the first run ever; a download in progress"},
	{ID: alarmDisk, Condition: "free space where the store lies is under 5 GB", Window: "at a SessionStart", Grouping: "once a day, then the end once",
		Channel: channelMessage, Environment: environmentLive, FirstAction: "free space", Quiet: "a dip that is over at the next SessionStart"},
}

const (
	envAlarms    = "CALLMETER_ALARMS"
	envDiskBytes = "CALLMETER_ALARM_DISK_BYTES" // the drill's limit
	diskLimit    = int64(5_000_000_000)
)

// binaryMissingMarker is what the wrapper leaves in the log directory once it
// showed its own message that the binary cannot run.
const binaryMissingMarker = "alarm.binary-missing"

// stoppedBy are the causes that stop recording until somebody acts; a busy
// store and a signal pass by themselves.
var stoppedBy = map[outcome.Cause]string{
	outcome.StoreFull:    "the store's disk is full",
	outcome.StoreIO:      "the store cannot be read or written",
	outcome.StoreCorrupt: "the store is corrupt",
	outcome.Schema:       "the store was written by a newer callmeter",
}

// Seen is what one SessionStart run knows when it is over.
type Seen struct {
	Getenv     paths.Getenv
	Home, Logs string
	Now        time.Time
	Word       outcome.Word
	Cause      outcome.Cause
}

// alarmState is what was last said, kept in {logs}/alarms.json.
type alarmState struct {
	Stopped string `json:"stopped,omitempty"`  // the cause said, "" none holds
	DiskDay string `json:"disk_day,omitempty"` // the UTC day it was last said, "" none holds
}

// Announce is the message the person is owed: each alarm that began, or whose
// cause changed, and each that ended, once. It reads no store. An error beside
// a message means the message stands but may be shown again.
func Announce(seen Seen) (string, error) {
	if seen.Getenv(envAlarms) == "off" || seen.Logs == "" {
		return "", nil
	}
	path := filepath.Join(seen.Logs, "alarms.json")
	var state alarmState
	var failed []error
	corrupt := false
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			corrupt, state = true, alarmState{} // rewritten below, never read again
			failed = append(failed, fmt.Errorf("decode %s: %w", path, err))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		failed = append(failed, err)
	}
	before := state
	var said []string

	marker := filepath.Join(seen.Logs, binaryMissingMarker)
	_, markerErr := os.Stat(marker)
	why, stops := stoppedBy[seen.Cause]
	switch {
	case seen.Word == outcome.Failed && stops:
		if state.Stopped != string(seen.Cause) {
			state.Stopped = string(seen.Cause)
			said = append(said, "callmeter records nothing on this machine: "+why+" — run `callmeter doctor`")
		}
	case seen.Word == outcome.Done && (state.Stopped != "" || markerErr == nil):
		state.Stopped = ""
		said = append(said, "callmeter records again")
		if markerErr == nil {
			if err := os.Remove(marker); err != nil {
				failed = append(failed, err)
			}
		}
	}

	limit := diskLimit
	if raw := seen.Getenv(envDiskBytes); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s %q: %w", envDiskBytes, raw, err))
		} else {
			limit = n
		}
	}
	free, err := freeBytes(seen.Home)
	switch day := seen.Now.UTC().Format("2006-01-02"); {
	case err != nil:
		failed = append(failed, err) // could not look: neither begins nor ends
	case free < limit:
		if state.DiskDay != day {
			state.DiskDay = day
			said = append(said, fmt.Sprintf("callmeter: only %s free where it records, under %s — free space", gb(free), gb(limit)))
		}
	case state.DiskDay != "":
		state.DiskDay = ""
		said = append(said, "callmeter: the disk it records on has room again")
	}

	if state != before || corrupt {
		if err := selfcheck.Write(path, state); err != nil {
			failed = append(failed, err)
		}
		if err := markHeartbeat(seen.Home, state.Stopped != ""); err != nil {
			failed = append(failed, err)
		}
	}
	return strings.Join(said, "\n"), errors.Join(failed...)
}

// markHeartbeat puts the holding interrupt's id on the heartbeat's line, its
// time, the last commit, left as it was. A heartbeat that cannot be there
// (the store's folder is what broke) is left alone.
func markHeartbeat(home string, stopped bool) error {
	path := outcome.HeartbeatPath(home)
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	line := "ok\n"
	if stopped {
		line = alarmStopped + "\n"
	}
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		return fmt.Errorf("mark the heartbeat: %w", err)
	}
	return os.Chtimes(path, info.ModTime(), info.ModTime())
}

// freeBytes is the space an unprivileged process may still take where path
// lies, or its nearest existing parent.
func freeBytes(path string) (int64, error) {
	for {
		var stat syscall.Statfs_t
		err := syscall.Statfs(path, &stat)
		if err == nil {
			return int64(stat.Bavail) * int64(stat.Bsize), nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, fs.ErrNotExist) || parent == path {
			return 0, fmt.Errorf("read the free space of %s: %w", path, err)
		}
		path = parent
	}
}

func gb(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/1e9) }

const (
	quietHeartbeat = 10 * time.Minute
	longHold       = 2500 * time.Millisecond
	staleCheck     = selfcheck.Every + 24*time.Hour
)

// couldNotLook is the line of a check that did not run: never ok.
func couldNotLook(check, why string) Line {
	return Line{Status: Warn, Check: check, Text: "could not look: " + why}
}

// watchLines are the checks of what is recorded and whether it can go on.
func watchLines(env Env, home string, homeErr error) []Line {
	lines := append([]Line{defaultLogsLine(env.Getenv)}, ompLines(env.Getenv)...)
	if homeErr != nil {
		for _, check := range []string{"disk", "modes", "last-event", "lost-events", "write-hold", "coverage", "self-check"} {
			lines = append(lines, couldNotLook(check, homeErr.Error()))
		}
		return lines
	}
	lines = append(lines, diskLine(env, home), modesLine(home))
	ctx := context.Background()
	store, err := callmeter.OpenReadOnly(ctx, paths.Store(home))
	if err != nil {
		for _, check := range []string{"last-event", "lost-events", "write-hold", "coverage"} {
			lines = append(lines, couldNotLook(check, err.Error()))
		}
	} else {
		lines = append(lines, lastEventLine(ctx, env, home, store), lostLine(ctx, env, store), holdLine(ctx, env, store), coverageLine(ctx, env, home, store))
		if err := store.Close(); err != nil {
			lines = append(lines, couldNotLook("store", err.Error()))
		}
	}
	return append(lines, selfCheckLines(env, home)...)
}

// ompLines hold every omp home of the machine to this binary's extension, the
// one thing that tells callmeter an omp chat moved. No omp is healthy.
func ompLines(getenv paths.Getenv) []Line {
	var lines []Line
	current := 0
	for _, shared := range omp.Homes(getenv) {
		for _, home := range shared.Dirs() {
			fix := "callmeter omp install --home " + home
			_, statErr := os.Stat(extension.Path(home))
			isCurrent, err := extension.Current(home)
			switch {
			case errors.Is(statErr, fs.ErrNotExist):
				lines = append(lines, Line{Warn, "omp", "no extension in " + home + ": its chats are recorded only when `callmeter omp ingest --all` runs", fix})
			case statErr != nil || err != nil:
				lines = append(lines, couldNotLook("omp", errors.Join(statErr, err).Error()))
			case !isCurrent:
				lines = append(lines, Line{Warn, "omp", "the extension in " + home + " is not this version's", fix})
			default:
				current++
			}
		}
	}
	switch {
	case len(lines) > 0:
		return lines
	case current == 0:
		return []Line{{Status: OK, Check: "omp", Text: "no omp on this machine"}}
	}
	return []Line{{Status: OK, Check: "omp", Text: fmt.Sprintf("the extension is installed and current in %d omp %s", current, plural(current, "home", "homes"))}}
}

// recordedOmpHomes are the omp homes whose chats the extension sends here: a
// chat of another is said once, by ompLines.
func recordedOmpHomes(getenv paths.Getenv) []string {
	var homes []string
	for _, shared := range omp.Homes(getenv) {
		if slices.ContainsFunc(shared.Dirs(), func(home string) bool {
			_, err := os.Stat(extension.Path(home))
			return err == nil
		}) {
			homes = append(homes, shared.Dir)
		}
	}
	return homes
}

// defaultLogsLine looks at the default log folder too: a process without
// PLUGIN_LOG_DIR writes its losses there.
func defaultLogsLine(getenv paths.Getenv) Line {
	other := pluginlog.Dir("", getenv("HOME"), "callmeter")
	if other == "" {
		return couldNotLook("default-logs", "HOME is unset")
	}
	if other == paths.LogDir(getenv) {
		return Line{Status: OK, Check: "default-logs", Text: "logs go to the default folder " + other}
	}
	info, err := os.Stat(paths.Missed(other))
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() == 0:
		return Line{Status: OK, Check: "default-logs", Text: "no missed line waits in the default folder " + other}
	case err != nil:
		return couldNotLook("default-logs", err.Error())
	}
	return Line{Warn, "default-logs", "missed lines wait in the default folder " + other, "run a callmeter hook without PLUGIN_LOG_DIR, which counts them"}
}

func diskLine(env Env, home string) Line {
	free := env.Free
	if free == nil {
		free = freeBytes
	}
	n, err := free(home)
	switch {
	case err != nil:
		return couldNotLook("disk", err.Error())
	case n < diskLimit:
		return Line{Fail, "disk", fmt.Sprintf("%s free, under the %s limit", gb(n), gb(diskLimit)), "free space on the disk of " + home}
	}
	return Line{Status: OK, Check: "disk", Text: fmt.Sprintf("%s free, the limit %s", gb(n), gb(diskLimit))}
}

// modesLine holds the store's folder to 700 and its files to 600.
func modesLine(home string) Line {
	db := paths.Store(home)
	var open []string
	for _, path := range []string{home, db, db + "-wal", db + "-shm"} {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			if path == db {
				return couldNotLook("modes", "no store yet at "+db)
			}
			continue
		}
		if err != nil {
			return couldNotLook("modes", err.Error())
		}
		if info.Mode().Perm()&0o077 != 0 {
			open = append(open, fmt.Sprintf("%s is %o", path, info.Mode().Perm()))
		}
	}
	if len(open) > 0 {
		return Line{Warn, "modes", "readable by others: " + strings.Join(open, ", "), "chmod go-rwx on each"}
	}
	return Line{Status: OK, Check: "modes", Text: "the store and its folder are the owner's alone"}
}

// lastEventLine compares the heartbeat with the newest transcript of the seats
// the store knows: a transcript far newer is a chat nothing records.
func lastEventLine(ctx context.Context, env Env, home string, store *callmeter.Store) Line {
	beat, err := os.Stat(outcome.HeartbeatPath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return couldNotLook("last-event", "no heartbeat yet: no run has recorded since this version")
	}
	if err != nil {
		return couldNotLook("last-event", err.Error())
	}
	newest, at, err := newestTranscript(ctx, env.Getenv, store)
	if err != nil {
		return couldNotLook("last-event", err.Error())
	}
	age := max(env.Now.Sub(beat.ModTime()), 0).Truncate(time.Second)
	if at.Sub(beat.ModTime()) > quietHeartbeat {
		return Line{Fail, "last-event", fmt.Sprintf("the last event was recorded %s ago and %s changed %s after it", age, newest,
			at.Sub(beat.ModTime()).Truncate(time.Second)), "do what the other FAIL lines say, then reload that chat"}
	}
	return Line{Status: OK, Check: "last-event", Text: fmt.Sprintf("the last event was recorded %s ago", age)}
}

// newestTranscript is the latest changed chat transcript under the own seat,
// every seat the store recorded and every omp home with the extension; none is
// the zero time.
func newestTranscript(ctx context.Context, getenv paths.Getenv, store *callmeter.Store) (newest string, at time.Time, err error) {
	seats := map[string]bool{}
	if seat, err := paths.SeatDir(getenv); err == nil {
		seats[seat] = true
	}
	rows, err := store.DB().QueryContext(ctx, `SELECT DISTINCT seat_dir FROM sessions
		WHERE seat_dir IS NOT NULL AND seat_dir != '' AND engine IS NOT '`+callmeter.EngineOmp+`'`)
	if err != nil {
		return "", at, fmt.Errorf("read the recorded seats: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var seat string
		if err := rows.Scan(&seat); err != nil {
			return "", at, fmt.Errorf("read the recorded seats: %w", err)
		}
		seats[seat] = true
	}
	if err := rows.Err(); err != nil {
		return "", at, fmt.Errorf("read the recorded seats: %w", err)
	}
	var folders []string
	for seat := range seats {
		folders = append(folders, filepath.Join(seat, "projects"))
	}
	for _, home := range recordedOmpHomes(getenv) {
		folders = append(folders, filepath.Join(home, "sessions"))
	}
	if len(folders) == 0 {
		return "", at, errors.New("no Claude Code config dir is known")
	}
	for _, projects := range folders {
		dirs, err := os.ReadDir(projects)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", at, err
		}
		for _, dir := range dirs {
			files, err := os.ReadDir(filepath.Join(projects, dir.Name()))
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue // not a project folder
			}
			if err != nil {
				return "", at, err // one unread project may hold the newest chat
			}
			for _, file := range files {
				if info, err := file.Info(); err == nil && strings.HasSuffix(file.Name(), ".jsonl") && info.ModTime().After(at) {
					newest, at = filepath.Join(projects, dir.Name(), file.Name()), info.ModTime()
				}
			}
		}
	}
	return newest, at, nil
}

func lostLine(ctx context.Context, env Env, store *callmeter.Store) Line {
	losses, err := report.CountLosses(ctx, store, env.Since.UnixMilli())
	cut := env.Since.UTC().Format(time.RFC3339)
	switch {
	case err != nil:
		return couldNotLook("lost-events", err.Error())
	case losses.Lost > 0:
		return Line{Warn, "lost-events", fmt.Sprintf("%d lost since %s, the first at %s (%s)", losses.Lost, cut,
			time.UnixMilli(losses.First).UTC().Format(time.RFC3339), losses.CauseLabel()),
			"`callmeter report recording` names each run"}
	}
	return Line{Status: OK, Check: "lost-events", Text: "none lost since " + cut + losses.CountedNote()}
}

func holdLine(ctx context.Context, env Env, store *callmeter.Store) Line {
	var op string
	var ms int64
	err := store.DB().QueryRowContext(ctx, `SELECT COALESCE(op,''), COALESCE(MAX(hold_ms_max),0) FROM run_counts WHERE last_ts >= ?`, env.Since.UnixMilli()).Scan(&op, &ms)
	cut := env.Since.UTC().Format(time.RFC3339)
	switch {
	case err != nil:
		return couldNotLook("write-hold", err.Error())
	case time.Duration(ms)*time.Millisecond > longHold:
		return Line{Warn, "write-hold", fmt.Sprintf("%s held the write lock %d ms since %s, over %d ms", op, ms, cut, longHold.Milliseconds()),
			"`callmeter report recording --op " + op + "`, then shorten that write"}
	}
	return Line{Status: OK, Check: "write-hold", Text: fmt.Sprintf("the longest write since %s held the lock %d ms, the limit %d ms", cut, ms, longHold.Milliseconds())}
}

// coverageLine counts the chats seen on disk since Since that the store never
// recorded, but for those it could not have: from before the store, with no turn
// run, or whose file alone changed since. A chat run under the system temp
// folder (a test's, with its own store or without the plugin) is numbered apart
// and never warns, as is one run in a folder of coverage_skip_folders.
func coverageLine(ctx context.Context, env Env, home string, store *callmeter.Store) Line {
	own, _ := paths.SeatDir(env.Getenv) // none: the report's note says so
	table, folders, err := report.CoverageFolders(ctx, store, report.Filter{Since: env.Since, Limit: 1 << 30, OwnSeat: own,
		OmpHomes: recordedOmpHomes(env.Getenv)},
		func(string) (string, error) { return "", nil })
	if err != nil {
		return couldNotLook("coverage", err.Error())
	}
	var notes []string
	for _, note := range table.Notes {
		switch {
		case !strings.HasPrefix(note, "cannot read "):
			notes = append(notes, note)
		// A recorded config dir that is gone holds no chat: it was looked at.
		case !strings.HasSuffix(note, syscall.ENOENT.Error()):
			return couldNotLook("coverage", note)
		}
	}
	// A file or variable Resolve cannot take skips nothing, so no chat is hidden;
	// the config line reports it.
	cfg, _, _ := config.Resolve(paths.Config(home), env.Getenv)
	missing, skipped, temporary, first, firstWhy := 0, 0, 0, "", ""
	var skip []string
	for _, folder := range cfg.CoverageSkipFolders {
		skip = append(skip, spellings(folder)...)
	}
	for i, row := range table.Rows {
		if why := row[len(row)-1]; !slices.Contains([]string{"before-store", "no-turn", "before-window"}, why) {
			if slices.ContainsFunc(skip, func(root string) bool { return under(folders[i], root) }) {
				skipped++
				continue
			}
			if underTemp(folders[i]) {
				temporary++
				continue
			}
			if missing == 0 {
				first, firstWhy = fmt.Sprintf("%s in %s (%s)", row[2], row[0], why), why
			}
			missing++
		}
	}
	cut := env.Since.UTC().Format(time.RFC3339)
	if missing > 0 {
		text := fmt.Sprintf("%d %s changed since %s never recorded, the latest %s", missing, plural(missing, "chat", "chats"), cut, first)
		if skipped > 0 {
			text += fmt.Sprintf("; %d more in coverage_skip_folders, not warned of", skipped)
		}
		if temporary > 0 {
			text += fmt.Sprintf("; %d more under the system temp folder, not warned of", temporary)
		}
		fix := "check that the plugin is on for that seat, then reload the chat"
		if firstWhy == report.WhyNotRead {
			fix = "run `callmeter omp ingest --all`"
		}
		return Line{Warn, "coverage", text, fix}
	}
	summary := "every chat on disk is recorded"
	if len(notes) > 0 {
		summary = notes[0]
	}
	if skipped > 0 {
		summary += fmt.Sprintf("; %d of them in coverage_skip_folders, no warning", skipped)
	}
	if temporary > 0 {
		summary += fmt.Sprintf("; %d of them under the system temp folder, no warning", temporary)
	}
	return Line{Status: OK, Check: "coverage", Text: "since " + cut + ": " + summary}
}

// under reports whether dir is the clean folder root or lies inside it.
func under(dir, root string) bool {
	return dir == root || strings.HasPrefix(dir, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// underTemp reports whether dir lies in the system temp folder or /tmp, each
// also by the path its links lead to; an unknown folder ("") does not.
func underTemp(dir string) bool {
	for _, root := range []string{os.TempDir(), "/tmp"} {
		for _, r := range spellings(root) {
			// TMPDIR=/ names no temp folder: it would hide every chat.
			if r != string(filepath.Separator) && under(dir, r) {
				return true
			}
		}
	}
	return false
}

// spellings are a folder as written, cleaned, and where it exists the path its
// links lead to: a chat's folder is recorded as the latter.
func spellings(folder string) []string {
	out := []string{filepath.Clean(folder)}
	if real, err := filepath.EvalSymlinks(folder); err == nil {
		out = append(out, real)
	}
	return out
}

// selfCheckLines are the age and result of the weekly self check's two results.
func selfCheckLines(env Env, home string) []Line {
	const fix = "run `callmeter selfcheck`"
	age := func(ts int64) time.Duration { return max(env.Now.Sub(time.UnixMilli(ts)), 0).Truncate(time.Second) }
	line := func(check string, ts int64, text string, bad bool, badFix string) Line {
		text = fmt.Sprintf("last checked %s ago: %s", report.Age(env.Now, ts), text)
		switch {
		case age(ts) > staleCheck:
			return Line{Warn, check, text + "; older than the weekly check allows", fix}
		case bad:
			return Line{Warn, check, text, badFix}
		}
		return Line{Status: OK, Check: check, Text: text}
	}
	var compared selfcheck.Reconcile
	var redacted selfcheck.Redact
	var lines []Line
	switch found, err := selfcheck.Read(selfcheck.ReconcilePath(home), &compared); {
	case err != nil:
		lines = append(lines, couldNotLook("self-check", err.Error()))
	case !found:
		lines = append(lines, Line{Warn, "self-check", "not yet compared with transcripts", fix})
	default:
		lines = append(lines, line("self-check", compared.TS, fmt.Sprintf("%d chats compared with transcripts, %d differ, %d unknowable (seed %d)",
			compared.Compared, compared.Differ, compared.Unknowable, compared.Seed), compared.Differ > 0,
			fmt.Sprintf("`callmeter reconcile --sample 20 --seed %d` names the chats", compared.Seed)))
	}
	switch found, err := selfcheck.Read(selfcheck.RedactPath(home), &redacted); {
	case err != nil:
		lines = append(lines, couldNotLook("redact-check", err.Error()))
	case !found:
		lines = append(lines, Line{Warn, "redact-check", "the store and logs were never checked", fix})
	default:
		text := fmt.Sprintf("%d values that must not be stored or logged", redacted.Found)
		if len(redacted.Where) > 0 {
			text += ": " + strings.Join(redacted.Where, "; ")
		}
		lines = append(lines, line("redact-check", redacted.TS, text, redacted.Found > 0,
			"none is ever written: `callmeter redact` removes those of an older version; found again after it, it is a callmeter bug: report the line with the plugin version"))
	}
	return lines
}
