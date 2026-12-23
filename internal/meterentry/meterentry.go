// Package meterentry is the `callmeter meter` handler: it sits in a seat's
// status line command, passes the status line payload through unchanged, and
// records the usage meters in it (rate_limits: every window's percentage and
// reset time) into the store's meter_readings, each stamped with the seat's
// signed-in account. Claude Code hands those meters to the status line alone,
// never to a hook. Entry point: CLI.
package meterentry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// payloadLimit bounds the status line payload read: one is a few KiB.
const payloadLimit = 1 << 20

// storeWait bounds the wait on a busy store: the status line command does not
// exit before this one does, so past it the readings are kept for the next run
// (keep) rather than the status line frozen.
const storeWait = time.Second

// CLI is `callmeter meter`: it copies stdin to stdout unchanged, closing
// stdout when it can so the next command of the pipe gets its whole input at
// once, then stores the payload's meters. It exits 0 on every path, a panic
// too: a status line never breaks over a reading; every failure is a plugin log
// row, and the run is counted (internal/outcome).
func CLI(stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	log := pluginlog.Open("", getenv, stderr)
	m := &meterRun{ctx: pluginlog.With(context.Background(), log.Bind("")), getenv: getenv, logs: paths.LogDir(getenv)}
	m.home, m.homeErr = paths.Home(getenv)
	m.out = outcome.Start(m.ctx, "meter", outcome.IDs{}, outcome.Files{Home: m.home, Logs: m.logs})
	defer m.out.Close()
	defer func() {
		if recovered := recover(); recovered != nil {
			pluginlog.From(m.ctx).Failed(pluginlog.Row{Event: "meter-panic", Where: "internal/meterentry/meterentry.go#CLI"},
				fmt.Errorf("%v", recovered), debug.Stack())
			_ = m.out.Missed(outcome.Failed, outcome.Panic) // said by Missed
		}
	}()
	m.run(stdin, stdout)
	return 0
}

// meterRun is one `callmeter meter`.
type meterRun struct {
	ctx     context.Context
	getenv  paths.Getenv
	out     *outcome.Run
	logs    string
	home    string
	homeErr error // why no home resolves, and so no store
}

func (m *meterRun) say(level, event string, err error) {
	pluginlog.From(m.ctx).Failed(pluginlog.Row{Level: level, Event: event, Where: "internal/meterentry/meterentry.go#run"}, err, nil)
}

// end counts a run with no reading to store.
func (m *meterRun) end(word outcome.Word, cause outcome.Cause) {
	callmeter.CountRun(m.ctx, paths.Store(m.home), m.out, word, cause)
}

func (m *meterRun) run(stdin io.Reader, stdout io.Writer) {
	raw, readErr := io.ReadAll(io.LimitReader(stdin, payloadLimit+1))
	_, writeErr := stdout.Write(raw)
	if len(raw) > payloadLimit && writeErr == nil && readErr == nil {
		_, writeErr = io.Copy(stdout, stdin) // never held, still passed on whole
	}
	if closer, ok := stdout.(io.Closer); ok {
		writeErr = errors.Join(writeErr, closer.Close())
	}
	if writeErr != nil {
		m.say("error", "meter-failed", fmt.Errorf("pass the status line payload through: %w", writeErr))
	}
	switch {
	case readErr != nil:
		m.say("error", "meter-failed", fmt.Errorf("read the status line payload: %w", readErr))
		m.end(outcome.Failed, outcome.PayloadUnreadable)
		return
	case len(raw) > payloadLimit:
		m.say("error", "meter-failed", fmt.Errorf("status line payload over %d bytes: meters not read", payloadLimit))
		m.end(outcome.Failed, outcome.PayloadUnreadable)
		return
	}
	readings, session, err := callmeter.ParseMeters(raw)
	if session != "" {
		log := pluginlog.From(m.ctx).Bind(session)
		m.ctx = pluginlog.With(m.ctx, log)
	}
	if err != nil {
		m.say("error", "meter-failed", err)
	}
	if len(readings) == 0 {
		if err != nil {
			m.end(outcome.Failed, outcome.PayloadUnreadable)
		} else {
			m.end(outcome.Done, outcome.NothingOwed)
		}
		return
	}
	m.stamp(readings, session)
	if err := m.record(readings); err != nil {
		m.keep(readings, err)
	}
}

// stamp gives each reading the time, seat, account, host and session.
func (m *meterRun) stamp(readings []callmeter.Reading, session string) {
	var errs []error
	var seat *string
	if dir, err := paths.SeatDir(m.getenv); err == nil {
		seat = &dir
	} else {
		errs = append(errs, err)
	}
	var account callmeter.Account
	if file, err := paths.AccountFile(m.getenv); err != nil {
		errs = append(errs, err)
	} else if account, err = callmeter.ReadAccount(file); err != nil {
		errs = append(errs, err) // the readings land keyed by their seat
	}
	if err := errors.Join(errs...); err != nil {
		m.say("error", "meter-failed", err)
	}
	var host *string
	if name, err := os.Hostname(); err == nil {
		host = &name
	} else {
		m.say("warning", "host-unreadable", fmt.Errorf("read the host name: %w", err))
	}
	now := clock.Real.Now().UnixMilli()
	for i := range readings {
		readings[i].TS, readings[i].SeatDir, readings[i].Host, readings[i].Account = now, seat, host, account
		if session != "" {
			readings[i].SessionID = &session
		}
	}
}

// record stores the readings and the run's outcome in one transaction, then
// those earlier runs kept.
func (m *meterRun) record(readings []callmeter.Reading) error {
	if m.homeErr != nil {
		return m.homeErr
	}
	store, err := callmeter.OpenDBWaiting(m.ctx, paths.Store(m.home), storeWait)
	if err != nil {
		return err
	}
	err = store.Batch(m.ctx, func(tx *callmeter.Tx) error {
		for _, reading := range readings {
			if _, err := tx.InsertReading(m.ctx, reading); err != nil {
				return err
			}
		}
		return m.out.End(m.ctx, tx, outcome.Done, outcome.Stored)
	})
	if err != nil {
		return errors.Join(err, store.Close())
	}
	m.out.Committed()
	if _, err := store.IngestKept(m.ctx, m.logs); err != nil {
		m.say("warning", "meter-kept", err) // they stay for the next run
	}
	if err := store.Close(); err != nil {
		m.say("error", "meter-failed", err)
	}
	return nil
}

// keep leaves the readings a store failing with cause did not take for the next
// run that reaches it: the status line waits storeWait at most.
func (m *meterRun) keep(readings []callmeter.Reading, cause error) {
	if err := callmeter.KeepReadings(m.logs, readings); err != nil {
		m.say("error", "meter-failed", errors.Join(cause, err))
		_ = m.out.Missed(outcome.Failed, callmeter.StoreFailureCause(cause)) // said by Missed
		return
	}
	m.out.Kept()
	level := "warning"
	if callmeter.IsBusy(cause) {
		level = "info"
	}
	m.say(level, "meter-kept", cause)
}
