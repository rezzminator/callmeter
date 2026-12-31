package callmeter

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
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

	modernsqlite "modernc.org/sqlite"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// ingestInfix names the file IngestMissed claims: {missed.log}.ingest-{pid}.
const ingestInfix = ".ingest-"

// doneInfix names an ingested claim kept for its grace period:
// {missed.log}.done-{bytes ingested}-{claim suffix}.
const doneInfix = ".done-"

// DoneGrace is how long an ingested claim is kept after its last write before
// it is removed: an appender that opened missed.log before the claim's rename
// writes into the claimed file within microseconds of its open.
const DoneGrace = 2 * time.Second

// unparsedLimit is how many bytes of a malformed missed.log line its fault keeps.
const unparsedLimit = 200

// IngestMissed turns missed.log into rows, and returns how many faults it
// wrote. A line (outcome.ParseLine) is a run whose store could not be reached:
// it is counted in run_counts by its verdict (outcome.Verdict), and one that
// lost something is a fault too, `binary` for a wrapper's line and `terminated`
// for one the binary wrote itself (missedStage), stamped at the line's time,
// its error `{event}: {reason}`, its ids the line's. A line that does not parse
// becomes a fault `unparsed missed.log line: …` of its first 200 bytes stamped
// at its file's last write, never a dropped line.
//
// What missed.count holds beyond the lines read is a loss whose line was never
// written (a full disk): counted as outcome.UnknownHook, failed, cause unnamed,
// one fault each (settleMissed).
//
// The file is renamed to {path}.ingest-{pid} first, so the wrapper's next
// append starts a new missed.log, and every older {path}.ingest-* a crashed
// run left is ingested with it. Hooks run in parallel, so a claim is ingested
// only by the run holding its exclusive flock: a claim another live run holds
// is left to that run, and a claim whose run died has no lock left. All the
// faults go in one transaction. The claim this run just made has never been
// ingested, so each of its lines is a fault, a line identical to a stored fault
// included (two hooks of one session cancelled in one second, ingested by two
// runs). From every other file a fault is written only beyond the identical
// rows (ts, stage, session_id, tool_use_id, error) the store already holds: a
// claim whose run died after its commit is ingested again with no fault twice,
// and identical lines of one ingest stay as many faults. After the commit,
// still under its lock, each claim is renamed {path}.done-{bytes read}-… and
// kept until DoneGrace has passed since its last write: a line appended through
// a handle opened before the claim's rename lands there, and the first ingest
// after the grace writes the lines past the bytes read in its own transaction
// and removes the file after its commit. A failed commit leaves every file for
// the next run. A claim that cannot be opened, locked or read is left for a
// later run and named in the error returned after every other file is
// ingested. A path with no file is 0, nil; an empty path is an error.
func (s *Store) IngestMissed(ctx context.Context, path string) (int, error) {
	return s.IngestMissedHeld(ctx, path, nil)
}

// IngestMissedHeld is IngestMissed calling hold, when not nil, once the
// faults are written and before they commit, and the release it returns once
// the files are moved or removed: a hook holds its signal handler off across
// commit and move, so a signal there waits for both.
func (s *Store) IngestMissedHeld(ctx context.Context, path string, hold func() (release func())) (n int, err error) {
	if path == "" {
		return 0, errNoMissedLog
	}
	own, err := claimMissed(path, path)
	if err != nil {
		return 0, err
	}
	// Claimed before the listing below; an error leaves that line for a later run.
	heldErr := claimHeld(path)
	claims, err := ingestFiles(path, ingestInfix)
	if err != nil {
		return 0, err
	}
	dones, err := ingestFiles(path, doneInfix)
	if err != nil {
		return 0, err
	}
	now := clock.Real.Now()
	var taken []takenClaim
	var lines []missedLine // from files a dead run may already have ingested
	var fresh []missedLine // from own: never ingested
	var locks []*os.File
	// lockErr names each file that could not be read: it stays for a later
	// run, and every other file is ingested all the same.
	lockErr := heldErr
	defer func() {
		for _, held := range locks {
			if closeErr := held.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("callmeter store %s: release %s: %w", s.path, held.Name(), closeErr))
			}
		}
	}()
	for _, file := range claims {
		held, data, info, err := lockClaim(file)
		if err != nil {
			lockErr = errors.Join(lockErr, fmt.Errorf("callmeter store %s: %w", s.path, err))
			continue
		}
		if held == nil {
			continue
		}
		locks = append(locks, held)
		taken = append(taken, takenClaim{file: file, read: len(data)})
		if file == own {
			fresh = append(fresh, parseMissed(data, info.ModTime().UnixMilli())...)
		} else {
			lines = append(lines, parseMissed(data, info.ModTime().UnixMilli())...)
		}
	}
	for _, file := range dones {
		if named, err := os.Lstat(file); err == nil && now.Sub(named.ModTime()) < DoneGrace {
			continue // inside its grace: a later run takes it
		}
		held, data, info, err := lockClaim(file)
		if err != nil {
			lockErr = errors.Join(lockErr, fmt.Errorf("callmeter store %s: %w", s.path, err))
			continue
		}
		if held == nil {
			continue
		}
		locks = append(locks, held)
		if now.Sub(info.ModTime()) < DoneGrace { // written since the listing
			continue
		}
		taken = append(taken, takenClaim{file: file, done: true})
		if read := doneRead(path, file); read < len(data) {
			lines = append(lines, parseMissed(data[read:], info.ModTime().UnixMilli())...)
		}
	}
	count, err := s.readMissedCount(ctx, filepath.Dir(path), now)
	if err != nil {
		lockErr = errors.Join(lockErr, err)
	}
	if len(taken) == 0 && count.owed() == 0 {
		return 0, lockErr
	}
	release := func() {}
	defer func() { release() }()
	if err := s.Batch(ctx, func(tx *Tx) error {
		// The other files first: their check counts only rows stored before this ingest.
		fresh, err := tx.unstoredLines(ctx, lines, fresh)
		if err != nil {
			return err
		}
		n = 0
		for _, line := range fresh {
			faults, err := tx.addMissedLine(ctx, line)
			if err != nil {
				return err
			}
			n += faults
			if line.raised {
				count.lines++
			}
		}
		unnamed, err := tx.settleMissed(ctx, count)
		if err != nil {
			return err
		}
		n += unnamed
		if hold != nil {
			release = hold()
		}
		return nil
	}); err != nil {
		return 0, errors.Join(lockErr, fmt.Errorf("callmeter store %s: ingest %d missed.log lines: %w", s.path, len(lines)+len(fresh), err))
	}
	pluginlog.From(ctx).Record(pluginlog.Row{Level: "info", Event: "missed-ingested", Msg: "losses written down while the store was out of reach are in it",
		Where: "internal/callmeter/missed.go#IngestMissedHeld", Detail: pluginlog.Fields{pluginlog.FieldRows: n}})
	var moveErr error
	for _, claim := range taken {
		if claim.done {
			if err := os.Remove(claim.file); err != nil {
				moveErr = errors.Join(moveErr, fmt.Errorf("callmeter store %s: remove ingested %s: %w", s.path, claim.file, err))
			}
			continue
		}
		if err := keepDone(path, claim, now); err != nil {
			moveErr = errors.Join(moveErr, fmt.Errorf("callmeter store %s: %w", s.path, err))
		}
	}
	return n, errors.Join(lockErr, moveErr)
}

// takenClaim is a file one ingest holds: a claim and the bytes read from it,
// or an ingested claim past its grace period (done).
type takenClaim struct {
	file string
	read int
	done bool
}

// keepDone renames an ingested claim {path}.done-{bytes read}-{claim suffix},
// never over another file, and then stamps its grace from now: a claim left
// unrenamed keeps its last write time, which its unparsed lines are stamped
// at, so the next ingest of it finds them stored.
func keepDone(path string, claim takenClaim, now time.Time) error {
	suffix := strings.TrimPrefix(filepath.Base(claim.file), filepath.Base(path)+ingestInfix)
	base := path + doneInfix + strconv.Itoa(claim.read) + "-" + suffix
	target := base
	for n := 1; ; n++ {
		_, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return fmt.Errorf("look for %s: %w", target, err)
		}
		target = fmt.Sprintf("%s-%d", base, n)
	}
	if err := os.Rename(claim.file, target); err != nil {
		return fmt.Errorf("keep ingested %s as %s: %w", claim.file, target, err)
	}
	if err := os.Chtimes(target, now, now); err != nil {
		return fmt.Errorf("stamp ingested %s: %w", target, err)
	}
	return nil
}

// doneRead is the count of bytes the ingest that kept file had read, from its
// name; a name that holds none reads as 0, so every line is ingested again
// and only those not yet stored are written.
func doneRead(path, file string) int {
	field, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(file), filepath.Base(path)+doneInfix), "-")
	read, err := strconv.Atoi(field)
	if err != nil || read < 0 {
		return 0
	}
	return read
}

// missedLine is one line of missed.log as the store takes it: how its run
// ended, and, when that is a loss, the fault; raised is whether missed.count
// was raised for it.
type missedLine struct {
	fault  Fault // its Op, Outcome and Cause name the run even when it lost nothing
	raised bool
}

// unstoredLines is every line of fresh after those of lines the store does not
// hold yet: of identical lines, only the ones beyond the identical fault rows
// already stored. A line that lost nothing leaves no fault to know it by.
// shortcut: such a line of a claim whose run died between its commit and its
// rename is counted twice; give it a row if one is ever seen.
func (t *Tx) unstoredLines(ctx context.Context, lines, fresh []missedLine) ([]missedLine, error) {
	stored := map[Fault]int{}
	var left []missedLine
	for _, line := range lines {
		if !line.fault.Outcome.Loss() {
			left = append(left, line)
			continue
		}
		key := Fault{TS: line.fault.TS, Stage: line.fault.Stage, SessionID: line.fault.SessionID, ToolUseID: line.fault.ToolUseID, Error: line.fault.Error}
		if _, seen := stored[key]; !seen {
			var n int
			if err := t.tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM faults WHERE ts = ? AND stage = ? AND session_id IS ? AND tool_use_id IS ? AND error = ?",
				key.TS, key.Stage, nullString(key.SessionID), nullString(key.ToolUseID), key.Error,
			).Scan(&n); err != nil {
				return nil, fmt.Errorf("callmeter store %s: count stored %s faults: %w", t.path, key.Stage, err)
			}
			stored[key] = n
		}
		if stored[key] > 0 {
			stored[key]--
			continue
		}
		left = append(left, line)
	}
	return append(left, fresh...), nil
}

// addMissedLine counts the run of line and writes its fault, when it lost
// something: 1, else 0.
func (t *Tx) addMissedLine(ctx context.Context, line missedLine) (faults int, err error) {
	fault := line.fault
	if t.complete {
		if err := outcome.Count(ctx, t, fault.Op, fault.Outcome, fault.Cause, 1, fault.TS); err != nil {
			return 0, fmt.Errorf("callmeter store %s: %w", t.path, err)
		}
	}
	if !fault.Outcome.Loss() {
		return 0, nil
	}
	return 1, t.AddFault(ctx, fault)
}

// missedCount is missed.count beside the store's own row of how far it was
// read. raised is what the file holds, last when it was last raised; before is
// the store's raised, read the lines read that were announced in it, unnamed
// the losses already written for announcements without a line.
type missedCount struct {
	path           string // "" leaves everything as it is
	raised, before int64
	read, unnamed  int64
	last           int64
	settled        bool  // no writer can still be between its raise and its line
	lines          int64 // announced lines this ingest read
}

// owed is how many losses without a line the store lacks; negative is how many
// it holds whose line came late.
func (c missedCount) owed() int64 {
	if c.path == "" || !c.settled {
		return 0
	}
	return c.raised - c.read - c.lines - c.unnamed
}

// unnamedLimit bounds the unnamed losses one ingest writes, a hook holding the
// write lock over them; the next ingest goes on.
const unnamedLimit = 1000

// unnamedFault is the error of a loss announced in missed.count whose line
// never came.
const unnamedFault = "announced in missed.count, its line never read"

// readMissedCount reads missed.count under logs and the store's row for it.
//
// shortcut: missed.count belongs to a log directory and the row to a store, so
// two stores (CALLMETER_HOME) sharing one log directory each count the losses
// whose lines the other read; key the lines by their store if that is needed.
func (s *Store) readMissedCount(ctx context.Context, logs string, now time.Time) (missedCount, error) {
	raised, last, err := outcome.Raised(logs)
	if err != nil || raised == 0 || !s.complete {
		return missedCount{}, err
	}
	c := missedCount{path: outcome.CountPath(logs), raised: raised, last: last.UnixMilli(), settled: now.Sub(last) >= DoneGrace}
	return c, c.load(ctx, s.db, s.path)
}

func (c *missedCount) load(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, store string) error {
	err := db.QueryRowContext(ctx, "SELECT raised, read, unnamed FROM missed_counters WHERE path = ?",
		asStored(fmt.Sprint(bound{column: "missed_counters.path", value: c.path}.stored()))).Scan(&c.before, &c.read, &c.unnamed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		path := c.path
		*c = missedCount{}
		return fmt.Errorf("callmeter store %s: read how far %s was read: %w", store, path, err)
	}
	if c.raised < c.before { // the file was made again: it counts from 0
		c.read, c.unnamed = 0, 0
	}
	return nil
}

// settleMissed writes what c still owes, at most unnamedLimit losses, or takes
// back the ones whose line came late, and stores how far missed.count is read.
// It returns the faults it wrote.
func (t *Tx) settleMissed(ctx context.Context, c missedCount) (written int, err error) {
	if c.path == "" {
		return 0, nil
	}
	// Read again under the lock: another run may have settled since.
	now := c
	if err := now.load(ctx, t.tx, t.path); err != nil {
		return 0, err
	}
	c.read, c.unnamed, c.lines = now.read+c.lines, now.unnamed, 0
	fail := func(err error) (int, error) {
		return 0, fmt.Errorf("callmeter store %s: settle %s: %w", t.path, c.path, err)
	}
	for owed := min(c.owed(), unnamedLimit); owed > 0; owed-- {
		if _, err := t.addMissedLine(ctx, missedLine{fault: Fault{TS: c.last, Stage: StageBinary, Error: unnamedFault,
			Op: outcome.UnknownHook, Outcome: outcome.Failed, Cause: outcome.Unnamed}}); err != nil {
			return 0, err
		}
		c.unnamed++
		written++
	}
	for c.owed() < 0 && c.unnamed > 0 {
		var id, ts int64
		err := t.tx.QueryRowContext(ctx, `SELECT fault_id, ts FROM faults WHERE session_id IS NULL AND stage = ? AND error = ?
			ORDER BY fault_id DESC LIMIT 1`, StageBinary, unnamedFault).Scan(&id, &ts)
		if errors.Is(err, sql.ErrNoRows) { // pruned
			c.unnamed--
			continue
		}
		if err != nil {
			return fail(err)
		}
		if _, err := t.tx.ExecContext(ctx, "DELETE FROM faults WHERE fault_id = ?", id); err != nil {
			return fail(err)
		}
		if err := outcome.Uncount(ctx, t, ts, outcome.UnknownHook, outcome.Failed, outcome.Unnamed, 1, 0); err != nil {
			return fail(err)
		}
		c.unnamed--
	}
	if _, err := t.tx.ExecContext(ctx, `INSERT INTO missed_counters (path, raised, read, unnamed) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT(path) DO UPDATE SET raised = ?2, read = ?3, unnamed = ?4`, bound{column: "missed_counters.path", value: c.path}, c.raised, c.read, c.unnamed); err != nil {
		return fail(err)
	}
	return written, nil
}

// claimHeld claims each line held for a run that ended without counting its
// event (outcome.HandedInfix): its lock is free. A held one is left.
func claimHeld(path string) error {
	files, err := ingestFiles(path, outcome.HandedInfix)
	if err != nil {
		return err
	}
	var failed error
	for _, file := range files {
		held, _, _, err := lockClaim(file)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("callmeter missed log: %w", err))
			continue
		}
		if held == nil {
			continue
		}
		// Counted now it is a loss; a failed raise leaves the line for a later run.
		if err = outcome.Raise(filepath.Dir(path)); err == nil {
			_, err = claimMissed(path, file)
		}
		failed = errors.Join(failed, err, held.Close())
	}
	return failed
}

// claimMissed renames from, path itself or a line held beside it, to a claim of
// path nothing appends to and returns that file's path; an absent from is "",
// not an error. An existing claim of the same pid (a crashed run's, its pid reused)
// is never overwritten: the new claim takes a numbered name beside it.
func claimMissed(path, from string) (string, error) {
	target := path + ingestInfix + strconv.Itoa(os.Getpid())
	for n := 1; ; n++ {
		_, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("callmeter missed log: look for %s: %w", target, err)
		}
		target = fmt.Sprintf("%s%s%d-%d", path, ingestInfix, os.Getpid(), n)
	}
	if err := os.Rename(from, target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("callmeter missed log: claim %s as %s: %w", from, target, err)
	}
	return target, nil
}

// lockClaim opens a claimed file and takes its exclusive flock without
// waiting, returning the open file, which holds the lock, its content and its
// stat. A nil file and nil error mean the claim is not this run's: another run
// holds its lock, or took it, ingested it and removed or renamed it in between.
func lockClaim(file string) (*os.File, []byte, os.FileInfo, error) {
	held, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		// Gone since the listing: another run ingested it. A name that is
		// still there (a dangling link) is unreadable, never absent.
		if _, lstatErr := os.Lstat(file); errors.Is(lstatErr, os.ErrNotExist) {
			return nil, nil, nil, nil
		}
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open %s: %w", file, err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		closeErr := held.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			if closeErr != nil {
				return nil, nil, nil, fmt.Errorf("close %s held by another run: %w", file, closeErr)
			}
			return nil, nil, nil, nil
		}
		return nil, nil, nil, errors.Join(fmt.Errorf("lock %s: %w", file, err), closeErr)
	}
	// The lock is on the inode opened; the name must still point at it, or a
	// run that held the lock before us has already ingested and removed or
	// renamed it.
	opened, statErr := held.Stat()
	named, lstatErr := os.Lstat(file)
	if errors.Is(lstatErr, os.ErrNotExist) || (statErr == nil && lstatErr == nil && !os.SameFile(opened, named)) {
		if err := held.Close(); err != nil {
			return nil, nil, nil, fmt.Errorf("close %s already ingested: %w", file, err)
		}
		return nil, nil, nil, nil
	}
	if err := errors.Join(statErr, lstatErr); err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("stat %s: %w", file, err), held.Close())
	}
	data, err := io.ReadAll(held)
	if err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("read %s: %w", file, err), held.Close())
	}
	// Stat again after the read: the stamp is the last write the data holds.
	if opened, err = held.Stat(); err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("stat %s: %w", file, err), held.Close())
	}
	return held, data, opened, nil
}

// errNoMissedLog refuses a missed.log path that resolved to nothing: no plugin
// log directory, so there is no file to read, never "." in its place.
var errNoMissedLog = errors.New("callmeter missed log: no plugin log directory (PLUGIN_LOG_DIR or HOME)")

// CountMissed counts, read-only, the lines of path (missed.log) and of every
// claim {path}.ingest-* a run left, by the stage IngestMissed would give their
// faults (StageBinary or StageTerminated, an unparsed line StageBinary): what
// a report says was lost when no store exists to ingest them into. An ingested
// claim {path}.done-* is not counted: its lines went into a store. A file gone
// between its listing and its read counts nothing; a file that cannot be read
// is the error, returned beside every other file's counts.
func CountMissed(path string) (map[string]int, error) {
	if path == "" {
		return nil, errNoMissedLog
	}
	claims, err := ingestFiles(path, ingestInfix)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	var unread []error
	for _, file := range append([]string{path}, claims...) {
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			// That file alone goes uncounted: the others' counts stand beside the error.
			unread = append(unread, fmt.Errorf("callmeter missed log: read %s: %w", file, err))
			continue
		}
		for _, line := range parseMissed(data, 0) {
			if line.fault.Outcome.Loss() {
				counts[line.fault.Stage]++
			}
		}
	}
	return counts, errors.Join(unread...)
}

// ingestFiles lists {path}{infix}* in name order.
func ingestFiles(path, infix string) ([]string, error) {
	dir, prefix := filepath.Dir(path), filepath.Base(path)+infix
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("callmeter missed log: list %s: %w", dir, err)
	}
	var files []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

// parseMissed reads the lines of one missed.log; written, the file's last
// write, stamps a line that carries no time of its own, so the same file
// ingested again gives the same faults.
func parseMissed(data []byte, written int64) []missedLine {
	var lines []missedLine
	for _, raw := range bytes.Split(data, []byte("\n")) {
		raw = bytes.TrimSuffix(raw, []byte("\r"))
		if len(raw) == 0 {
			continue
		}
		line, ok := outcome.ParseLine(string(raw))
		if !ok {
			kept := raw
			if len(kept) > unparsedLimit {
				kept = kept[:unparsedLimit]
			}
			lines = append(lines, missedLine{raised: line.Raised, fault: Fault{
				TS: written, Stage: StageBinary, Error: "unparsed missed.log line: " + strings.ToValidUTF8(string(kept), ""),
				Op: outcome.UnknownHook, Outcome: outcome.Failed, Cause: outcome.Unnamed}})
			continue
		}
		word, cause := line.Verdict()
		lines = append(lines, missedLine{raised: line.Raised, fault: Fault{
			TS: line.TS, SessionID: line.IDs.Session, AgentID: line.IDs.Agent, ToolUseID: line.IDs.Call,
			Stage: missedStage(line.Reason), Error: line.Event + ": " + line.Reason,
			Op: outcome.OpOf(line.Event), Outcome: word, Cause: cause}})
	}
	return lines
}

// missedStage is the stage of a missed.log line's fault: StageTerminated for a
// line the binary wrote itself, StageBinary for the wrapper's.
func missedStage(reason string) string {
	if _, cause := outcome.Verdict(reason); cause == outcome.BinaryMissing || strings.HasPrefix(reason, "killed by signal") {
		return StageBinary
	}
	return StageTerminated
}

// BatchWithoutCalls is the payload fault for a PostToolBatch naming no calls.
const BatchWithoutCalls = "PostToolBatch payload carries no tool_calls"

// The StoreClass labels: why a store could not be written, as
// StoreFailureClass reads an error, and StoreClassNoHome.
const (
	StoreClassNewerSchema = "newer schema" // its user_version is newer than SchemaVersion
	StoreClassFull        = "full"         // SQLITE_FULL, ENOSPC
	StoreClassReadonly    = "readonly"     // SQLITE_READONLY, SQLITE_PERM, EROFS, EACCES, EPERM
	StoreClassIO          = "io"           // SQLITE_IOERR, EIO
	StoreClassCorrupt     = "corrupt"      // SQLITE_CORRUPT, SQLITE_NOTADB
	StoreClassOpen        = "open"         // SQLITE_CANTOPEN, any other file-system error
	StoreClassOther       = "other"        // anything else, a constraint or a trigger's abort among them
	StoreClassNoHome      = "no home"      // no store directory resolves (paths.Home), so no store was opened
)

// StoreFailureClass reads why a store could not be written as one of the
// StoreClass labels: a refused newer schema (ErrNewerSchema), else SQLite's
// primary result code, else the file system's errno, else any other
// file-system error as StoreClassOpen; the rest is StoreClassOther. The error's
// own text never reaches the label.
func StoreFailureClass(err error) string {
	if errors.Is(err, ErrNewerSchema) {
		return StoreClassNewerSchema
	}
	var sqliteError *modernsqlite.Error
	if errors.As(err, &sqliteError) {
		switch sqliteError.Code() & 0xff {
		case sqliteFull:
			return StoreClassFull
		case sqliteReadonly, sqlitePerm:
			return StoreClassReadonly
		case sqliteIOErr:
			return StoreClassIO
		case sqliteCorrupt, sqliteNotADB:
			return StoreClassCorrupt
		case sqliteCantOpen:
			return StoreClassOpen
		}
		return StoreClassOther
	}
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return StoreClassFull
	case errors.Is(err, syscall.EROFS), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return StoreClassReadonly
	case errors.Is(err, syscall.EIO):
		return StoreClassIO
	}
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return StoreClassOpen
	}
	return StoreClassOther
}

// StoreFailureCause is the cause of a run whose store failed with err.
func StoreFailureCause(err error) outcome.Cause {
	if IsBusy(err) {
		return outcome.StoreBusy
	}
	_, cause := outcome.Verdict(outcome.StoreUnavailableReason + StoreFailureClass(err))
	return cause
}

// SQLite's primary result codes StoreFailureClass reads.
const (
	sqlitePerm     = 3
	sqliteReadonly = 8
	sqliteIOErr    = 10
	sqliteCorrupt  = 11
	sqliteFull     = 13
	sqliteCantOpen = 14
	sqliteNotADB   = 26
)
