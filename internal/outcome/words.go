package outcome

import "strings"

// Word is how a run ended.
type Word string

// The words. A run that ended Failed, Cut or Lost has a faults row of its own.
const (
	Done    Word = "done"    // stored, answered, or nothing owed
	Refused Word = "refused" // the program said no by design
	Failed  Word = "failed"  // the event or the command is lost
	Cut     Word = "cut"     // stopped by a signal, or by SessionEnd's budget
	Lost    Word = "lost"    // a transcript shows work whose hook left nothing; recovery alone sets it
)

// Loss reports whether a run that ended w lost something.
func (w Word) Loss() bool { return w == Failed || w == Cut || w == Lost }

// Cause is why a run ended as it did, one of the constants below.
type Cause string

const (
	Stored            Cause = "stored"             // done: the event is in the store
	NothingOwed       Cause = "nothing-owed"       // done: the event owes the store no row
	WithoutTranscript Cause = "without-transcript" // done: the event is in the store, its tokens nowhere
	Answered          Cause = "answered"           // done: a command gave its answer

	Usage        Cause = "usage" // refused
	UnknownTopic Cause = "unknown-topic"
	Duplicate    Cause = "duplicate"    // refused: done already (the install count, once a day)
	SwitchedOff  Cause = "switched-off" // refused: the user or CI turned it off

	StoreBusy         Cause = "store-busy" // failed
	StoreFull         Cause = "store-full"
	StoreIO           Cause = "store-io" // not readable or writable, the disk or its permissions
	StoreCorrupt      Cause = "store-corrupt"
	Schema            Cause = "schema"
	PayloadUnreadable Cause = "payload-unreadable"
	Panic             Cause = "panic"
	BinaryMissing     Cause = "binary-missing"
	SourceUnreadable  Cause = "source-unreadable"
	CommandFailed     Cause = "command-failed" // a command exited 1; its error row names why
	Unnamed           Cause = "unnamed"        // announced in missed.count, its line never read

	Signal      Cause = "signal" // cut
	BudgetSpent Cause = "budget-spent"

	Recovered Cause = "recovered" // lost: filled in from the transcript
)

// The reasons a missed.log line opens with when the binary wrote it itself.
const (
	TerminatedReason = "terminated by "
	// BeforeStoring ends the signal reason of a turn's or chat's end stopped
	// before any of its rows were written: recovery never settles it.
	BeforeStoring          = " before storing"
	TerminatedByStoreBusy  = TerminatedReason + "store busy"
	StoreUnavailableReason = "store unavailable: "
	PanicReason            = "panic"
	killedBySignal         = "killed by signal" // the wrapper's, before its binary ran
)

// Verdict reads the word and cause out of a missed.log line's reason: one of
// the reasons above, `{word}: {cause}` for any other run the binary counts by
// a line (reasonOf), else the wrapper's own words for a binary it could not run.
func Verdict(reason string) (Word, Cause) {
	if cut := strings.LastIndex(reason, " (pid "); cut >= 0 {
		reason = reason[:cut]
	}
	switch {
	case reason == TerminatedByStoreBusy:
		return Failed, StoreBusy
	case strings.HasPrefix(reason, TerminatedReason), reason == killedBySignal:
		return Cut, Signal
	case reason == PanicReason:
		return Failed, Panic
	case strings.HasPrefix(reason, StoreUnavailableReason):
		switch strings.TrimPrefix(reason, StoreUnavailableReason) {
		case "newer schema":
			return Failed, Schema
		case "full":
			return Failed, StoreFull
		case "corrupt":
			return Failed, StoreCorrupt
		}
		return Failed, StoreIO
	}
	if word, cause, ok := strings.Cut(reason, ": "); ok && !strings.Contains(cause, " ") {
		switch Word(word) {
		case Done, Refused, Failed, Cut, Lost:
			return Word(word), Cause(cause)
		}
	}
	return Failed, BinaryMissing
}

// reasonOf is the reason of a run that names none: Verdict reads the same word
// and cause back from it.
func reasonOf(word Word, cause Cause) string {
	switch {
	case word == Failed && cause == StoreBusy:
		return TerminatedByStoreBusy
	case word == Failed && cause == Panic:
		return PanicReason
	}
	return string(word) + ": " + string(cause)
}

// The watch rows of the design an operation serves.
const (
	watchEvents   = "events-lost"
	watchMeter    = "meter-readings-lost"
	watchReport   = "report-not-finished"
	watchCommands = "events-lost"
	watchShape    = "input-shape-unknown"
)

// UnknownHook is the operation of a hook run whose event never decoded or is
// not one callmeter registers.
const UnknownHook = "hook.unknown"

// Ops is every operation, with the watch row it serves: an entry of the binary
// that is not here has no outcome, which TestEveryEntryHasAnOutcome refuses.
var Ops = func() map[string]string {
	ops := map[string]string{
		UnknownHook: watchShape, "meter": watchMeter, "report.unknown": watchReport,
		"import-readings": watchCommands, "install-ping": watchCommands, "classify": watchCommands, "redact": watchCommands, "backfill": watchCommands, "trace": watchCommands,
		"reconcile": watchCommands, "selfcheck": watchCommands, "omp": watchEvents,
	}
	for _, event := range []string{
		"PreToolUse", "PostToolUse", "PostToolUseFailure", "PostToolBatch", "Stop", "SubagentStop", "SubagentStart",
		"SessionStart", "SessionEnd", "StopFailure", "Setup", "UserPromptSubmit", "UserPromptExpansion", "InstructionsLoaded",
		"PreCompact", "PostCompact", "PermissionRequest", "Notification", "PermissionDenied", "TaskCreated", "TaskCompleted",
	} {
		ops["hook."+event] = watchEvents
	}
	for _, topic := range []string{
		"files", "writes", "commands", "context", "sequences", "faults", "sessions", "prompts", "effort", "tokens", "agents",
		"outcomes", "coverage", "events", "compactions", "cost", "hooks", "turns", "resumes", "waiting", "cache", "meter", "recording", "weekly-limit",
	} {
		ops["report."+topic] = watchReport
	}
	return ops
}()

// Uncounted are the commands of the binary that end in no outcome, each with
// why.
var Uncounted = map[string]string{
	"doctor":  "it reads the outcomes and prints its own answer",
	"version": "it prints one constant",
	"help":    "it prints usage without running the command",
}

// OpOf is the operation a missed.log line's second field names: a hook event,
// or an operation as it stands; UnknownHook for anything else.
func OpOf(field string) string {
	if _, ok := Ops["hook."+field]; ok {
		return "hook." + field
	}
	if _, ok := Ops[field]; ok {
		return field
	}
	return UnknownHook
}
