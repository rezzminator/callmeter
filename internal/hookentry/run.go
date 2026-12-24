package hookentry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"syscall"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// How a hook run ends and what it says on the way: the state it shares with the
// signal handler, its verdict, its log rows.

// terminationState is what a `callmeter hook` run shares with the goroutine
// that handles its termination signal: the run's outcome. mu is held, from the
// moment a write that can account for the run holds the store's write lock
// until that write's outcome is known, so a signal landing mid-commit waits for
// the outcome; never across a wait for a busy store, so a signal landing there
// is decided at once, well inside the 1.5 s Claude Code gives a cancelled hook
// before its SIGKILL.
type terminationState struct {
	mu  sync.Mutex
	run *outcome.Run
}

// terminationKey carries the terminationState in the ctx runCallmeter gets;
// without it (tests, the fuzz target) a run has a state of its own and no
// handler.
type terminationKey struct{}

func withTerminationState(ctx context.Context, state *terminationState) context.Context {
	return context.WithValue(ctx, terminationKey{}, state)
}

func terminationStateOf(ctx context.Context) *terminationState {
	state, _ := ctx.Value(terminationKey{}).(*terminationState)
	return state
}

// termHold is a write's hold on the terminationState: locked is false when the
// run was already accounted for and needs none.
type termHold struct {
	state  *terminationState
	locked bool
}

// hold takes the state's lock for one write unless the run's outcome is counted
// already; the caller releases it once the write's outcome is known.
func (state *terminationState) hold() termHold {
	state.mu.Lock()
	if state.run.Counted() {
		state.mu.Unlock()
		return termHold{}
	}
	return termHold{state: state, locked: true}
}

func (hold termHold) release() {
	if hold.locked {
		hold.state.mu.Unlock()
	}
}

// panicked says a recovered panic and counts the run it ended, unless its
// outcome was counted before.
func (state *terminationState) panicked(ctx context.Context, where string, recovered any, stack []byte) {
	state.mu.Lock()
	defer state.mu.Unlock()
	pluginlog.From(ctx).Failed(pluginlog.Row{Event: "hook-panic", Where: "internal/hookentry/" + where,
		Detail: pluginlog.Fields{pluginlog.FieldOp: state.run.Op()}}, fmt.Errorf("%v", recovered), stack)
	_ = state.run.Missed(outcome.Failed, outcome.Panic) // said by Missed
}

// signalName is the conventional name of a signal callmeter handles.
func signalName(sig os.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGHUP:
		return "SIGHUP"
	}
	return sig.String()
}

// verdict is how the run ends; the zero verdict is not decided yet.
type verdict struct {
	word  outcome.Word
	cause outcome.Cause
}

var (
	payloadUnreadable = verdict{outcome.Failed, outcome.PayloadUnreadable}
	nothingOwed       = verdict{outcome.Done, outcome.NothingOwed}
)

// end counts the run in tx: as what it lost when it lost something, else as
// done, with or without a transcript to read its tokens from. Call
// run.out.Committed once tx committed.
func (run *callmeterRun) end(tx *callmeter.Tx) error {
	v := run.verdict
	if v.word == "" {
		v = verdict{outcome.Done, outcome.Stored}
		if run.transcript == callmeter.TranscriptStateAbsent {
			v.cause = outcome.WithoutTranscript
		}
	}
	return run.out.End(run.ctx, tx, v.word, v.cause)
}

// transcriptRank orders what the reads of one run found of the main transcript:
// the worst stands.
var transcriptRank = map[string]int{"": 0, callmeter.TranscriptStateRead: 1, callmeter.TranscriptStatePartial: 2,
	callmeter.TranscriptStateUnreadable: 3, callmeter.TranscriptStateAbsent: 4}

// observe keeps what a read of the main transcript ended with, err its error:
// the run's next write stores it as the chat's state (runRows).
func (run *callmeterRun) observe(err error) {
	state := callmeter.TranscriptStateUnreadable
	switch {
	case err == nil:
		state = callmeter.TranscriptStateRead
	case errors.Is(err, fs.ErrNotExist):
		state = callmeter.TranscriptStateAbsent
	case callmeter.LinesSkipped(err):
		state = callmeter.TranscriptStatePartial
	}
	if transcriptRank[state] > transcriptRank[run.transcript] {
		run.transcript = state
	}
}

// transcriptRead takes the end of one read of a transcript, agentID's or, "",
// the main chat's: the main one's state, and a fault for a read that failed. A
// main transcript that is absent is that state alone, never a fault, and so is
// a sub-agent's beside it; a sub-agent's missing beside a main one that is
// there is one fault per chat.
func (run *callmeterRun) transcriptRead(agentID, toolUseID string, err, said error) {
	if agentID == "" {
		run.observe(err)
	}
	if err == nil {
		return
	}
	if said == nil {
		said = err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		run.fault(callmeter.StageTranscript, toolUseID, said)
		return
	}
	if agentID == "" {
		return
	}
	// A payload naming no main transcript says nothing of it.
	if path := run.payload.TranscriptPath; path != "" {
		if _, mainErr := os.Stat(path); errors.Is(mainErr, fs.ErrNotExist) {
			run.observe(mainErr)
			return
		}
	}
	run.faultOnce(callmeter.StageTranscript, toolUseID, said)
}

// say writes the plugin log row of a failure at stage on the call toolUseID;
// row's level, event and place replace the stage's own. A transcript that does
// not exist is no row: it is a state of the chat, or one fault row of it.
func (run *callmeterRun) say(stage, toolUseID string, cause error, row pluginlog.Row) {
	level, event := "error", stage+"-failed"
	switch stage {
	case callmeter.StageStore, "seat":
		event = "store-failed"
	case callmeter.StageParse, callmeter.StagePayload:
		event = "payload-unparsable"
		if errors.As(cause, new(*callmeter.MistypedInput)) {
			level, event = "info", "tool-input-mistyped"
		}
	case callmeter.StageTranscript:
		if errors.Is(cause, fs.ErrNotExist) {
			return
		}
		level, event = "warning", "transcript-unreadable"
	}
	if row.Event == "" {
		row.Event = event
	}
	if row.Level == "" {
		row.Level = level
	}
	if row.Where == "" {
		row.Where = "internal/hookentry/callmeter.go#" + stage
	}
	row.Detail = pluginlog.Fields{pluginlog.FieldStage: stage, pluginlog.FieldOp: run.out.Op()}
	if toolUseID != "" {
		row.Detail[pluginlog.FieldCall] = toolUseID
	}
	if run.payload.AgentID != "" {
		row.Detail[pluginlog.FieldAgent] = run.payload.AgentID
	}
	pluginlog.From(run.ctx).Failed(row, cause, nil)
}
