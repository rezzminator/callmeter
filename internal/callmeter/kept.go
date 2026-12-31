package callmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// keptFile holds the meter readings of runs whose store was out of reach, one
// JSON line a run, in the plugin log directory: the status line cannot wait for
// a store, and the reading is what no later run sees again.
const keptFile = pluginlog.KeptFile

// keptReadings is one line of keptFile.
type keptReadings struct {
	TS       int64     `json:"ts"`
	Readings []Reading `json:"readings"`
}

// KeepReadings leaves readings, one meter run's, under logs for the next run
// that reaches the store (IngestKept). The line goes under the file's flock
// into the file its name still points at, so it is never written into one a
// reader has already taken.
func KeepReadings(logs string, readings []Reading) error {
	if logs == "" {
		return errors.New("keep meter readings: no plugin log directory (PLUGIN_LOG_DIR or HOME)")
	}
	if len(readings) == 0 {
		return nil
	}
	line, err := json.Marshal(keptReadings{TS: readings[0].TS, Readings: readings})
	if err != nil {
		return fmt.Errorf("keep meter readings: %w", err)
	}
	if err := os.MkdirAll(logs, 0o700); err != nil {
		return fmt.Errorf("keep meter readings: %w", err)
	}
	path := filepath.Join(logs, keptFile)
	for {
		done, err := underLock(path, func() error { return pluginlog.AppendLine(path, append(line, '\n')) })
		if err != nil {
			return fmt.Errorf("keep meter readings: %w", err)
		}
		if done {
			return nil
		}
	}
}

// underLock runs fn holding the flock of the file at path, made when absent;
// done is false when the file lost its name before the lock was had.
func underLock(path string, fn func() error) (done bool, err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return false, fmt.Errorf("lock %s: %w", path, err)
	}
	opened, err := file.Stat()
	if err != nil {
		return false, err
	}
	named, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !os.SameFile(opened, named)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, fn()
}

// IngestKept stores the readings KeepReadings left under logs and counts each
// run that left them as done, then removes them; it returns how many rows were
// new. A line that does not parse is a fault, its run failed.
func (s *Store) IngestKept(ctx context.Context, logs string) (added int, err error) {
	if logs == "" || !s.complete {
		return 0, nil
	}
	path := filepath.Join(logs, keptFile)
	if _, err := claimMissed(path, path); err != nil {
		return 0, err
	}
	claims, err := ingestFiles(path, ingestInfix)
	if err != nil {
		return 0, err
	}
	for _, claim := range claims {
		held, data, info, err := lockClaim(claim)
		if err != nil {
			return added, fmt.Errorf("callmeter store %s: %w", s.path, err)
		}
		if held == nil {
			continue
		}
		n := 0
		err = s.Batch(ctx, func(tx *Tx) (err error) {
			n, err = tx.addKept(ctx, data, info.ModTime().UnixMilli())
			return err
		})
		if err == nil {
			added += n
			err = os.Remove(claim)
		}
		if err = errors.Join(err, held.Close()); err != nil {
			return added, fmt.Errorf("callmeter store %s: store the kept readings of %s: %w", s.path, claim, err)
		}
	}
	return added, nil
}

func (t *Tx) addKept(ctx context.Context, data []byte, written int64) (added int, err error) {
	for _, raw := range bytes.Split(data, []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		var kept keptReadings
		if err := json.Unmarshal(raw, &kept); err != nil {
			if _, err := t.addMissedLine(ctx, missedLine{fault: Fault{TS: written, Stage: StageTerminated, Op: "meter",
				Error: "meter: a kept reading was cut short", Outcome: outcome.Failed, Cause: outcome.SourceUnreadable}}); err != nil {
				return added, err
			}
			continue
		}
		for _, reading := range kept.Readings {
			isNew, err := t.InsertReading(ctx, reading)
			if err != nil {
				return added, err
			}
			if isNew {
				added++
			}
		}
		if err := outcome.Count(ctx, t, "meter", outcome.Done, outcome.Stored, 1, kept.TS); err != nil {
			return added, err
		}
	}
	return added, nil
}
