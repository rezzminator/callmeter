package outcome

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// raisedMark opens a missed.log line whose loss missed.count holds; a line of
// an older binary or wrapper has none. An older reader takes it for the sign
// of the time.
const raisedMark = "+"

// Line is one line of missed.log.
type Line struct {
	TS     int64  // Unix ms, whole seconds; 0 when the line names no time
	Event  string // the hook event, or the operation of any other run
	Reason string // with the writer's ` (pid N)` at its end
	IDs    IDs
	Raised bool // missed.count was raised for it
	Torn   bool // cut short: what stands of it is read, its cause unknown
}

// appendLine raises missed.count, then writes
// `+{unix seconds}\t{event}\t{reason} (pid N)\t{session}\t{agent}\t{call}`.
// The mark is left out when the raise failed, so the two never disagree.
func appendLine(logs, op, reason string, ids IDs, now time.Time) error {
	if logs == "" {
		return errors.New("no missed.log: no plugin log directory (PLUGIN_LOG_DIR or HOME)")
	}
	raiseErr := raise(logs)
	mark := raisedMark
	if raiseErr != nil {
		mark = ""
	}
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return errors.Join(raiseErr, fmt.Errorf("create %s: %w", logs, err))
	}
	return errors.Join(raiseErr, pluginlog.AppendLine(MissedPath(logs), formatLine(mark, op, reason, ids, now)))
}

// formatLine is one missed.log line of this process.
func formatLine(mark, op, reason string, ids IDs, now time.Time) []byte {
	return fmt.Appendf(nil, "%s%d\t%s\t%s (pid %d)\t%s\t%s\t%s\n", mark, now.Unix(), strings.TrimPrefix(op, "hook."), reason, os.Getpid(),
		idField(ids.Session), idField(ids.Agent), idField(ids.Call))
}

// Raise counts in missed.count the loss of a held line about to be read.
func Raise(logs string) error { return raise(logs) }

// HandedInfix names a held line: {missed.log}.handed-{pid}-{unix ns}.
const HandedInfix = ".handed-"

// holdLine writes the line of a loss that has not happened yet, for a run about
// to start another: a file of its own beside missed.log, under an exclusive
// flock the returned file holds. The run given that file removes it once it
// counted the event; one that ends without doing so frees the lock, and the
// next ingest reads the line (callmeter.IngestMissed). The line is marked as
// every line of this binary is; missed.count is raised for it only then
// (Raise), since until then nothing is lost.
func holdLine(logs, op, reason string, ids IDs, now time.Time) (held *os.File, path string, err error) {
	if logs == "" {
		return nil, "", errors.New("no held line: no plugin log directory (PLUGIN_LOG_DIR or HOME)")
	}
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return nil, "", fmt.Errorf("create %s: %w", logs, err)
	}
	held, err = os.CreateTemp(logs, "handing-*") // no name an ingest reads until it is locked and whole
	if err != nil {
		return nil, "", fmt.Errorf("create a held line in %s: %w", logs, err)
	}
	path = fmt.Sprintf("%s%s%d-%d", MissedPath(logs), HandedInfix, os.Getpid(), now.UnixNano())
	err = syscall.Flock(int(held.Fd()), syscall.LOCK_EX)
	if err == nil {
		_, err = held.Write(pluginlog.Fit(path, formatLine(raisedMark, op, reason, ids, now)))
	}
	if err == nil {
		err = os.Rename(held.Name(), path)
	}
	if err != nil {
		return nil, "", errors.Join(fmt.Errorf("hold a line as %s: %w", path, err), held.Close(), os.Remove(held.Name()))
	}
	return held, path, nil
}

// idField is an id as a line carries it: empty when it is none.
func idField(id string) string {
	if !IsID(id) {
		return ""
	}
	return id
}

// IsID reports whether s can be an id field of a missed.log line: non-empty,
// only ASCII letters, digits, `.`, `_` and `-`, the alphabet the wrapper keeps
// too.
func IsID(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return s != ""
}

// lineFields is how many fields a whole line of this layout has.
const lineFields = 6

// ParseLine reads one line of missed.log, without its newline. ok is false for
// one that names no time, event and reason; a marked one is then Raised and
// Torn. An older line is `{unix seconds}\t{event}\t{reason}[\t{session}]`: its
// session is the last field only when it is an id, so a reason holding a tab
// keeps its text whole.
func ParseLine(text string) (line Line, ok bool) {
	text, line.Raised = strings.CutPrefix(text, raisedMark)
	fields := strings.Split(text, "\t")
	line.Torn = line.Raised && len(fields) < lineFields
	seconds, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || (line.Torn && len(fields) < 2) {
		line.Torn = line.Raised
		return line, false
	}
	line.TS = seconds * 1000
	if line.Raised {
		if len(fields) < 3 {
			return line, false
		}
		line.Event, line.Reason = fields[1], fields[2]
		// The last field of a torn line may be cut itself: only a whole one is an id.
		if len(fields) > 4 {
			line.IDs.Session = idField(fields[3])
		}
		if len(fields) >= lineFields {
			line.IDs.Agent, line.IDs.Call = idField(fields[4]), idField(fields[5])
		}
		return line, true
	}
	if len(fields) < 3 {
		return line, false
	}
	line.Event = fields[1]
	line.Reason = strings.Join(fields[2:], "\t")
	if cut := strings.LastIndexByte(line.Reason, '\t'); cut >= 0 && IsID(line.Reason[cut+1:]) {
		line.Reason, line.IDs.Session = line.Reason[:cut], line.Reason[cut+1:]
	}
	return line, true
}

// Verdict is how the line's run ended: a torn line's cause is unknown.
func (l Line) Verdict() (Word, Cause) {
	if l.Torn {
		return Failed, Unnamed
	}
	return Verdict(l.Reason)
}
