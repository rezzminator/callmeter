package hookentry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Feed records the chats of a program that runs no hooks but keeps a file of
// everything it did (omp): its reader makes of each entry the event Claude Code
// would have fired and hands it here, in order, at the entry's own time. An
// event runs through the same code as a hook's, in process, over one open
// store. What a hook reads out of the transcript its reader has read already
// and gives with the event (Fed), so no fed event opens a file.
type Feed struct {
	Store  *callmeter.Store
	Engine string // sessions.engine
	Seat   string // the program's home, both seat_dir and config_dir
	// Attended is whether a person sits at the chat, nil unknown.
	Attended *bool
	// NoTranscript: the chat keeps no file.
	NoTranscript bool
	Getenv       paths.Getenv
	Files        outcome.Files

	located  bool // host, zone and location are read
	host     *string
	zone     *string
	location *time.Location
}

// place is the machine's name, its zone and the zone's offset at now.
func (f *Feed) place(now time.Time) (host, zone *string, offsetMinutes *int64) {
	if !f.located {
		f.located = true
		if name, err := os.Hostname(); err == nil {
			f.host = &name
		}
		f.location, f.zone, _ = hostLocation(f.Getenv) // unnamed: the machine's own offset stands
	}
	_, offset := now.In(f.location).Zone()
	return f.host, f.zone, callmeter.Ptr(int64(offset / 60))
}

// Fed is one event.
type Fed struct {
	Payload []byte // as Claude Code writes it to a hook's stdin
	// ID says which event this is where Payload may read otherwise when it is
	// given again; "" is Payload.
	ID      string
	At      int64  // Unix ms
	Account string // the account that paid Usage, "" unknown
	// Usage is the request that issued the calls of a PostToolBatch.
	Usage *callmeter.RequestUsage
	// Totals is what the agent of a SubagentStop used so far.
	Totals callmeter.AgentTotals
	// PromptBytes and Origin are a prompt's size and origin; the payload holds no
	// prompt.
	PromptBytes *int64
	Origin      *string
	// Amend completes the row of a PostToolUse or PostToolUseFailure with what
	// its payload has no field for.
	Amend func(*callmeter.Call)
	// With writes more rows in each of the event's transactions; it must be
	// idempotent.
	With func(context.Context, *callmeter.Tx) error
}

func (f *Fed) usageOf(ids []string) map[string]callmeter.RequestUsage {
	found := map[string]callmeter.RequestUsage{}
	if f.Usage != nil {
		for _, id := range ids {
			found[id] = *f.Usage
		}
	}
	return found
}

// Record runs one event. An error is a store that did not take it: the event is
// not counted, and its reader gives it again later. An event given twice is
// stored once.
func (f *Feed) Record(ctx context.Context, event Fed) (err error) {
	digest := sha256.Sum256(event.Payload)
	if event.ID != "" {
		digest = sha256.Sum256([]byte(event.ID))
	}
	run := &callmeterRun{
		ctx: ctx, getenv: f.Getenv, now: event.At, store: f.Store, raw: event.Payload, eventID: hex.EncodeToString(digest[:]),
		seat: callmeterSeat{dir: &f.Seat, configDir: &f.Seat}, account: presentString(event.Account), feed: f, fed: &event,
	}
	run.state = &terminationState{run: outcome.Start(ctx, outcome.UnknownHook, outcome.IDs{}, f.Files)}
	run.out = run.state.run
	defer func() {
		if recovered := recover(); recovered != nil {
			run.state.panicked(ctx, "feed.go#Record", recovered, debug.Stack())
			err = fmt.Errorf("record a %s event: panic: %v", run.payload.HookEventName, recovered)
		}
		run.out.Close()
	}()
	mistyped, err := decodeKnown(event.Payload, &run.payload)
	if err != nil {
		return fmt.Errorf("decode a fed event (%d bytes): %w", len(event.Payload), err)
	}
	log := pluginlog.From(ctx)
	if log.Logger != nil {
		log = log.Bind(run.payload.SessionID)
		run.ctx = pluginlog.With(ctx, log)
	}
	run.out.Name(outcome.OpOf(run.payload.HookEventName),
		outcome.IDs{Session: run.payload.SessionID, Agent: run.payload.AgentID, Call: run.payload.callIDs()[0]}, log)
	if len(mistyped) > 0 {
		return fmt.Errorf("a fed %s event has fields of the wrong type: %s", run.payload.HookEventName, strings.Join(mistyped, ", "))
	}
	if f.NoTranscript {
		run.observe(fs.ErrNotExist)
	} else {
		run.observe(nil)
	}
	run.begin(nil)
	return run.lost
}

// handBack ends a fed run whose store failed: the event goes back to its reader
// (Record's error), which gives it again, so nothing is lost or counted here.
func (run *callmeterRun) handBack(cause error) {
	run.lost = errors.Join(run.lost, cause)
	run.gaveUp = true
	run.out.Kept()
}
