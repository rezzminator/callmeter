package command

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/config"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// BackfillUsage is the backfill action's usage text.
const BackfillUsage = `usage: callmeter backfill [--limit N] [--json]
  settle the quiet chats from their transcripts, fill, in the rows stored
  before them, the columns a hook now writes, and read all of the cost ledger
  no report has read yet, in small writes with a pause between them; --limit
  changes N rows of each kind at most (transcript: N chats, compaction: N
  loops, ledger: N files); running it again goes on where it stopped`

type backfillResult struct {
	Kinds          []callmeter.BackfillCount `json:"kinds"`
	LongestWriteMS int64                     `json:"longest_write_ms"`
	MS             int64                     `json:"ms"`
	skipped        []error                   // the transcript reads recovery skipped
}

// Backfill is `callmeter backfill` over the store under CALLMETER_HOME; args
// starts with "backfill". It returns 0 done (or no store), 1 a store error, 2
// usage.
func Backfill(args []string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/callmeter/command/backfill.go#Backfill"
	flags := flag.NewFlagSet("backfill", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	limit := flags.Int("limit", 0, "")
	asJSON := flags.Bool("json", false, "")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() > 0 || *limit < 0 {
		Say(stderr, "%v", BackfillUsage)
		pluginLog(stderr, getenv, "info", "usage-refused", where, "invalid backfill arguments")
		return 2
	}
	fail := func(err error) int {
		Say(stderr, "callmeter backfill: %v", err)
		pluginLog(stderr, getenv, "error", "backfill-failed", where, err.Error())
		return 1
	}
	home, err := paths.Home(getenv)
	if err != nil {
		return fail(err)
	}
	path := paths.Store(home)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		if *asJSON {
			if err := json.NewEncoder(stdout).Encode(backfillResult{}); err != nil {
				return fail(err)
			}
			return 0
		}
		fmt.Fprintf(stdout, "callmeter backfill: no store at %s, nothing to fill\n", path)
		return 0
	} else if err != nil {
		return fail(fmt.Errorf("store %s: %w", path, err))
	}
	cfg, envErr, err := config.Resolve(paths.Config(home), getenv)
	if err != nil {
		return fail(err)
	}
	if envErr != nil { // the default, keep every row, stands
		sayFailed(stderr, getenv, "error", "config-env-invalid", where, envErr, "callmeter backfill")
	}
	ctx := pluginlog.With(context.Background(), pluginlog.Open("", getenv, stderr).Bind(""))
	result, err := backfill(ctx, path, getenv("HOME"), paths.CostLedger(getenv), cfg.Retention(), *limit)
	for _, skipped := range result.skipped {
		row := skippedRow(skipped)
		row.Where = where
		pluginLogRow(stderr, getenv, row)
	}
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(result); err != nil {
			return fail(err)
		}
		return 0
	}
	fmt.Fprintf(stdout, "callmeter backfill: %s\n", path)
	for _, k := range result.Kinds {
		fmt.Fprintf(stdout, "%-13s done %d, left %d, could not %d\n", k.Kind, k.Done, k.Left, k.CouldNot)
	}
	fmt.Fprintf(stdout, "%d ms, longest write %d ms\n", result.MS, result.LongestWriteMS)
	return 0
}

func backfill(ctx context.Context, path, userHome, ledger string, retention time.Duration, limit int) (result backfillResult, err error) {
	started := clock.Real.Now()
	store, err := callmeter.OpenDB(ctx, path)
	if err != nil {
		return result, err
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store %s: %w", path, closeErr))
		}
	}()
	if !store.SchemaComplete() {
		return result, fmt.Errorf("store %s has not gained its new columns yet: run it again", path)
	}
	store.SetRetention(retention)
	b, pauseErr := pausingBackfiller(ctx, store, limit)
	parts := func(ctx context.Context) (callmeter.BackfillCount, error) {
		count := callmeter.BackfillCount{Kind: callmeter.BackfillCommandParts}
		summary, left, err := report.ParseOld(ctx, store, userHome, limit, b.Write)
		count.Done, count.Left = int64(summary.Parsed), int64(left)
		count.CouldNot = int64(summary.SkippedNoInput + summary.SkippedRelative)
		return count, err
	}
	transcripts := func(ctx context.Context) (count callmeter.BackfillCount, err error) {
		count, result.skipped, err = b.Transcripts(ctx)
		return count, err
	}
	// The transcripts first: a call or request they give back is a row the
	// other steps fill.
	steps := []func(context.Context) (callmeter.BackfillCount, error){transcripts, b.Interrupts, b.RunStops, b.Accounts, parts, b.Compactions,
		func(ctx context.Context) (callmeter.BackfillCount, error) { return b.Ledger(ctx, ledger) }}
	for _, step := range steps {
		count, err := step(ctx)
		if err != nil {
			return result, errors.Join(err, *pauseErr)
		}
		result.Kinds = append(result.Kinds, count)
	}
	result.LongestWriteMS = max(b.LongestMS, outcome.LongestHold().Milliseconds()) // recovery writes past b
	result.MS = clock.Real.Now().Sub(started).Milliseconds()
	return result, *pauseErr
}

// pausingBackfiller is a Backfiller that pauses between two writes, and where
// a failed pause is kept.
func pausingBackfiller(ctx context.Context, store *callmeter.Store, limit int) (*callmeter.Backfiller, *error) {
	b := &callmeter.Backfiller{Store: store, Limit: limit}
	pauseErr := new(error)
	b.Pause = func() { *pauseErr = errors.Join(*pauseErr, clock.Real.Sleep(ctx, callmeter.WritePause)) }
	return b, pauseErr
}
