package callmeter

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// countWait bounds the wait of a run whose only write is its own outcome.
const countWait = time.Second

// CountRun counts a run that ended word and cause in a transaction of its own,
// in the store at path: the end of a run that has no write to put it in. With
// no store there, or one it cannot write, the run leaves its missed.log line.
func CountRun(ctx context.Context, path string, run *outcome.Run, word outcome.Word, cause outcome.Cause) {
	if run.Counted() {
		return
	}
	err := func() error {
		// No home leaves a relative path: never a store in the working directory.
		if !filepath.IsAbs(path) {
			return fs.ErrNotExist
		}
		if _, err := os.Stat(path); err != nil {
			return err
		}
		store, err := OpenDBWaiting(ctx, path, clock.Bound(countWait))
		if err != nil {
			return err
		}
		if err := store.Batch(ctx, func(tx *Tx) error { return run.End(ctx, tx, word, cause) }); err != nil {
			return errors.Join(err, store.Close())
		}
		run.Committed()
		return store.Close()
	}()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "run-count-failed", Msg: "the run's outcome waits in missed.log",
			Where: "internal/callmeter/countrun.go#CountRun"}, err, nil)
	}
	_ = run.Missed(word, cause) // nothing for a run counted above, else said by Missed
}
