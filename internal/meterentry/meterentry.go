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
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/faultlog"
	"github.com/rezzminator/callmeter/internal/paths"
)

// payloadLimit bounds the status line payload read: one is a few KiB.
const payloadLimit = 1 << 20

// storeWait bounds the wait on a busy store: the status line command does not
// exit before this one does, so a reading lost to a busy store is cheaper
// than a frozen status line; the next redraw brings the meters again.
const storeWait = time.Second

// stage names a meter run's failures in the plugin log.
const stage = "meter"

// CLI is `callmeter meter`: it copies stdin to stdout unchanged, closing
// stdout when it can so the next command of the pipe gets its whole input at
// once, then stores the payload's meters. It exits 0 on every path: a status
// line never breaks over a reading; every failure is a plugin log line.
func CLI(stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	raw, readErr := io.ReadAll(io.LimitReader(stdin, payloadLimit+1))
	_, writeErr := stdout.Write(raw)
	if len(raw) > payloadLimit && writeErr == nil && readErr == nil {
		_, writeErr = io.Copy(stdout, stdin) // never held, still passed on whole
	}
	if closer, ok := stdout.(io.Closer); ok {
		writeErr = errors.Join(writeErr, closer.Close())
	}
	sink := faultlog.ResolveSink(getenv)
	fail := func(session string, err error) { faultlog.Failure(stderr, sink, stage, session, "", err) }
	if writeErr != nil {
		fail("", fmt.Errorf("pass the status line payload through: %w", writeErr))
	}
	switch {
	case readErr != nil:
		fail("", fmt.Errorf("read the status line payload: %w", readErr))
		return 0
	case len(raw) > payloadLimit:
		fail("", fmt.Errorf("status line payload over %d bytes: meters not read", payloadLimit))
		return 0
	}
	readings, session, err := callmeter.ParseMeters(raw)
	if err != nil {
		fail(session, err)
	}
	if len(readings) == 0 {
		return 0
	}
	if err := record(context.Background(), readings, session, getenv); err != nil {
		fail(session, err)
	}
	return 0
}

// record stamps each reading with the time, seat, account, host and session
// and stores them in one transaction.
func record(ctx context.Context, readings []callmeter.Reading, session string, getenv paths.Getenv) error {
	home, err := paths.Home(getenv)
	if err != nil {
		return err
	}
	var errs []error
	var seat *string
	if dir, err := paths.SeatDir(getenv); err == nil {
		seat = &dir
	} else {
		errs = append(errs, err)
	}
	var account callmeter.Account
	if file, err := paths.AccountFile(getenv); err != nil {
		errs = append(errs, err)
	} else if account, err = callmeter.ReadAccount(file); err != nil {
		errs = append(errs, err) // the readings land keyed by their seat
	}
	var host *string
	if name, err := os.Hostname(); err == nil {
		host = &name
	}
	now := clock.Real.Now().UnixMilli()
	for i := range readings {
		readings[i].TS, readings[i].SeatDir, readings[i].Host, readings[i].Account = now, seat, host, account
		if session != "" {
			readings[i].SessionID = &session
		}
	}
	store, err := callmeter.OpenDBWaiting(ctx, paths.Store(home), storeWait)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	err = store.Batch(ctx, func(tx *callmeter.Tx) error {
		for _, reading := range readings {
			if _, err := tx.InsertReading(ctx, reading); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(append(errs, err, store.Close())...)
}
