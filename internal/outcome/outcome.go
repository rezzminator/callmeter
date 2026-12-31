// Package outcome is the one door a run's end goes through: every hook run,
// `meter` run and command ends in exactly one counted outcome, a word and a
// cause. It writes into the transaction its caller hands it and knows nothing
// of the store beyond the run_counts table.
//
// An entry opens the run and closes it on every path:
//
//		run := outcome.Start(ctx, "hook.PostToolUse", outcome.IDs{Session: …, Call: …}, outcome.Files{Home: home, Logs: logs})
//		defer run.Close()
//		err := run.End(ctx, tx, outcome.Done, outcome.Stored) // inside the run's transaction; run.Committed() once it committed
//		err := run.Missed(outcome.Failed, outcome.StoreBusy)  // where no transaction can be had
//
//	  - words.go: the words, the causes, the operations (Ops) and what a missed.log reason means (Verdict).
//	  - count.go: missed.count, the losses announced before their line is written.
//	  - line.go: a missed.log line, written and read.
//	  - hold.go: how long the process held the store's write lock.
package outcome

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// IDs name the work a run was for, in Claude Code's own ids; empty is unknown.
type IDs struct{ Session, Agent, Call string }

// Files are the directories a run counts in: Home is CALLMETER_HOME, for the
// heartbeat, Logs the plugin log directory, for missed.log and missed.count.
// Clock stamps the counts; nil is the real one.
type Files struct {
	Home, Logs string
	Clock      clock.Clock
}

// Tx is the caller's open transaction. Countable is false on a store whose
// schema lacks run_counts still: the run is then counted by its missed.log
// line once the transaction committed.
type Tx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	Countable() bool
}

// Run is one run of the binary. A nil Run counts nothing.
type Run struct {
	mu      sync.Mutex
	log     pluginlog.Bound
	op      string
	ids     IDs
	files   Files
	started time.Time
	counted *entry // committed, or written as a line
	open    *entry // End's, until Committed
}

// entry is one verdict as it stands in run_counts, or in missed.log (line).
type entry struct {
	hour  int64
	op    string
	word  Word
	cause Cause
	ms    int64
	line  bool
}

// Start opens a run of op, its log the one ctx carries.
func Start(ctx context.Context, op string, ids IDs, files Files) *Run {
	if files.Clock == nil {
		files.Clock = clock.Real
	}
	resetHold()
	r := &Run{log: pluginlog.From(ctx), op: op, ids: ids, files: files, started: files.Clock.Now()}
	if files.Logs != "" {
		// Made while the disk still has room; a run that needs it and cannot
		// have it says so then (Missed).
		_ = makeCount(files.Logs)
	}
	if op != UnknownHook {
		r.record("start", nil)
	}
	return r
}

// Name says what the run is for, once its payload decoded, and only then does a
// run started as UnknownHook write its start row; the log is the one bound to
// its chat.
func (r *Run) Name(op string, ids IDs, log pluginlog.Bound) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.op, r.ids, r.log = op, ids, log
	r.record("start", nil)
}

// Op is the run's operation, "" on a nil Run.
func (r *Run) Op() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.op
}

// Counted reports whether the run's outcome is counted.
func (r *Run) Counted() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counted != nil
}

// Verdict is the word and cause the run is counted as; ok is false before.
func (r *Run) Verdict() (word Word, cause Cause, ok bool) {
	if r == nil {
		return "", "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counted == nil {
		return "", "", false
	}
	return r.counted.word, r.counted.cause, true
}

// End counts the run in tx as word and cause, with the time it took and the
// longest it held the write lock so far. A run may end in each of its
// transactions: the count stays one, its time grows, and another verdict takes
// the place of the one before. It stands once the caller says Committed; an
// End whose transaction rolled back never was.
func (r *Run) End(ctx context.Context, tx Tx, word Word, cause Cause) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counted != nil && r.counted.line {
		return nil // its line is written: one outcome
	}
	now := r.files.Clock.Now()
	next := entry{hour: hourOf(now.UnixMilli()), op: r.op, word: word, cause: cause, ms: max(now.Sub(r.started).Milliseconds(), 0)}
	if !tx.Countable() {
		next.line = true
		r.open = &next
		return nil
	}
	n, ms := int64(1), next.ms
	if was := r.counted; was != nil {
		if was.op == next.op && was.word == word && was.cause == cause {
			next.hour, n, ms = was.hour, 0, max(next.ms-was.ms, 0)
		} else if err := Uncount(ctx, tx, was.hour, was.op, was.word, was.cause, 1, was.ms); err != nil {
			return err
		}
	}
	if err := count(ctx, tx, next, n, ms, now.UnixMilli(), LongestHold().Milliseconds()); err != nil {
		return err
	}
	r.open = &next
	return nil
}

// Committed makes the last End stand and touches the heartbeat.
func (r *Run) Committed() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open == nil {
		return
	}
	was := r.open
	r.open = nil
	if was.line {
		_ = r.miss(was.word, was.cause, "") // said by miss
		return
	}
	r.counted = was
	if err := Beat(r.files.Home, r.files.Clock.Now()); err != nil {
		r.log.Failed(pluginlog.Row{Level: "warning", Event: "heartbeat-failed", Where: "internal/outcome/outcome.go#Committed"}, err, nil)
	}
}

// Missed counts the run where its store cannot be reached: missed.count is
// raised, then the line is written that the next run with a store reads. why
// is the reason the line gives, reasonOf's when none is named. A run counted
// already writes nothing. The error is a loss that is not counted, or counted
// without its name; it is logged here.
func (r *Run) Missed(word Word, cause Cause, why ...string) error {
	if r == nil {
		return errors.New("no run to count")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.miss(word, cause, strings.Join(why, " "))
}

func (r *Run) miss(word Word, cause Cause, why string) error {
	if r.counted != nil {
		return nil
	}
	if why == "" {
		why = reasonOf(word, cause)
	}
	now := r.files.Clock.Now()
	r.counted = &entry{op: r.op, word: word, cause: cause, line: true, ms: max(now.Sub(r.started).Milliseconds(), 0)}
	err := appendLine(r.files.Logs, r.op, why, r.ids, now)
	if err != nil {
		r.log.Failed(pluginlog.Row{Event: "append-missed", Msg: "a run's outcome was not written down", Where: "internal/outcome/outcome.go#Missed",
			Detail: r.fields(pluginlog.Fields{pluginlog.FieldOutcome: string(word), pluginlog.FieldCause: string(cause)})}, err, nil)
	}
	return err
}

// HoldLoss writes the line that counts this run as lost, locked for the run it
// is about to start (holdLine).
func (r *Run) HoldLoss(reason string) (held *os.File, path string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return holdLine(r.files.Logs, r.op, reason, r.ids, r.files.Clock.Now())
}

// Kept says the run left what it was given for a later run, which counts it
// when it stores that (callmeter.KeepReadings).
func (r *Run) Kept() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counted == nil {
		r.counted = &entry{op: r.op, word: Done, cause: Stored, line: true}
	}
}

// Close ends the run: one that reached no End and no Missed is counted here as
// failed, so no path out of an entry goes uncounted.
func (r *Run) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counted == nil {
		_ = r.miss(Failed, Unnamed, "") // said by miss
	}
	ended := r.counted
	r.record("end", pluginlog.Fields{pluginlog.FieldOutcome: string(ended.word), pluginlog.FieldCause: string(ended.cause),
		pluginlog.FieldDurMS: max(r.files.Clock.Now().Sub(r.started).Milliseconds(), 0)})
}

// record writes the {family}-start or -end row: debug for the runs a chat
// makes by the thousand, info for a command.
func (r *Run) record(edge string, fields pluginlog.Fields) {
	family, _, _ := strings.Cut(r.op, ".")
	level := "info"
	if family == "hook" || family == "meter" || family == "omp" {
		level = "debug"
	}
	r.log.Record(pluginlog.Row{Level: level, Event: family + "-" + edge, Msg: r.op + " " + edge, Where: "internal/outcome/outcome.go#Run",
		Detail: r.fields(fields)})
}

func (r *Run) fields(fields pluginlog.Fields) pluginlog.Fields {
	if fields == nil {
		fields = pluginlog.Fields{}
	}
	fields[pluginlog.FieldOp] = r.op
	if r.ids.Agent != "" {
		fields[pluginlog.FieldAgent] = r.ids.Agent
	}
	if r.ids.Call != "" {
		fields[pluginlog.FieldCall] = r.ids.Call
	}
	return fields
}

// Count adds n runs of op that ended word and cause at ts: a line read from
// missed.log, a hook recovery found lost.
func Count(ctx context.Context, tx Tx, op string, word Word, cause Cause, n, ts int64) error {
	return count(ctx, tx, entry{hour: hourOf(ts), op: op, word: word, cause: cause}, n, 0, ts, 0)
}

func count(ctx context.Context, tx Tx, e entry, n, ms, ts, holdMS int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?9)
		ON CONFLICT (hour, op, outcome, cause) DO UPDATE SET n = n + excluded.n, ms_sum = ms_sum + excluded.ms_sum,
			ms_max = max(ms_max, excluded.ms_max), hold_ms_max = max(hold_ms_max, excluded.hold_ms_max),
			first_ts = min(first_ts, excluded.first_ts), last_ts = max(last_ts, excluded.last_ts)`,
		e.hour, e.op, string(e.word), string(e.cause), n, ms, e.ms, holdMS, ts); err != nil {
		return fmt.Errorf("count %s %s: %w", e.op, e.word, err)
	}
	return nil
}

// Uncount takes n runs and their ms out of the row of run_counts that holds
// ts, the row with its last run.
func Uncount(ctx context.Context, tx Tx, ts int64, op string, word Word, cause Cause, n, ms int64) error {
	const key = "hour = ? AND op = ? AND outcome = ? AND cause = ?"
	args := []any{hourOf(ts), op, string(word), string(cause)}
	if _, err := tx.ExecContext(ctx, "UPDATE run_counts SET n = n - ?, ms_sum = max(ms_sum - ?, 0) WHERE "+key,
		append([]any{n, ms}, args...)...); err != nil {
		return fmt.Errorf("uncount %s %s: %w", op, word, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM run_counts WHERE n <= 0 AND "+key, args...); err != nil {
		return fmt.Errorf("uncount %s %s: %w", op, word, err)
	}
	return nil
}

func hourOf(ts int64) int64 { return ts - ts%time.Hour.Milliseconds() }

// HeartbeatPath is the heartbeat under home: a file whose mtime is the last
// commit, to the minute, and whose one line is the state of the store, `ok` or
// the id of the interrupt that holds.
func HeartbeatPath(home string) string { return filepath.Join(home, "heartbeat") }

// heartbeatEvery bounds how often a commit touches the heartbeat.
const heartbeatEvery = time.Minute

// Beat says at now that a run committed: the file is made with the state `ok`,
// or its time moved, its state left to whoever sets it.
func Beat(home string, now time.Time) error {
	if home == "" {
		return nil
	}
	path := HeartbeatPath(home)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.WriteFile(path, []byte("ok\n"), 0o600); err != nil {
			return fmt.Errorf("make the heartbeat: %w", err)
		}
	case err != nil:
		return fmt.Errorf("read the heartbeat: %w", err)
	case now.Sub(info.ModTime()) < heartbeatEvery:
		return nil
	}
	if err := os.Chtimes(path, now, now); err != nil {
		return fmt.Errorf("touch the heartbeat: %w", err)
	}
	return nil
}
