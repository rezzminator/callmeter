package command

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// TraceUsage is the trace action's usage text.
const TraceUsage = `usage: callmeter trace {id} [--json]
  one chat, agent, call or request, by its id or a prefix only it has: its stored
  rows, faults and log rows in time order; ids, sizes and outcomes, never a
  command's text`

// Trace is `callmeter trace` over the store under CALLMETER_HOME; args starts
// with "trace". The lines waiting in missed.log are ingested first, as before a
// report. It returns 0 printed, 1 could not look, an unknown or ambiguous id or
// a store error, 2 usage.
func Trace(args []string, stdout, stderr io.Writer, getenv paths.Getenv) (code int) {
	const where = "internal/callmeter/command/trace.go#Trace"
	asJSON := false
	var ids []string
	for _, arg := range args[1:] {
		if arg == "--json" || arg == "-json" {
			asJSON = true
			continue
		}
		ids = append(ids, arg)
	}
	if len(ids) != 1 || ids[0] == "" || ids[0][0] == '-' {
		Say(stderr, "%s", TraceUsage)
		pluginLog(stderr, getenv, "info", "usage-refused", where, "invalid trace arguments")
		return 2
	}
	fail := func(err error) int {
		sayFailed(stderr, getenv, "error", "trace-failed", where, err, "callmeter trace")
		return 1
	}
	home, err := paths.Home(getenv)
	if err != nil {
		return fail(err)
	}
	path := paths.Store(home)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		if err := printNoStore(stdout, asJSON, "trace", path, []string{}); err != nil {
			return fail(err)
		}
		return 1
	} else if err != nil {
		return fail(err)
	}
	ctx := pluginlog.With(context.Background(), pluginlog.Open("", getenv, stderr).Bind(""))
	db, err := callmeter.OpenDB(ctx, path)
	if err != nil {
		return fail(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			code = fail(err)
		}
	}()
	logs := paths.LogDir(getenv)
	var notes []string
	if missed := paths.Missed(logs); missed != "" {
		if _, err := db.IngestMissed(ctx, missed); err != nil {
			sayFailed(stderr, getenv, "error", "missed-ingest-failed", where, err, "callmeter trace: ingest missed.log")
			notes = append(notes, noteMissedNotIngested)
		}
	}
	table, err := report.Trace(ctx, db, logs, ids[0])
	var unknown *report.UnknownID
	var ambiguous *report.AmbiguousID
	if errors.As(err, &unknown) || errors.As(err, &ambiguous) {
		Say(stderr, "callmeter trace: %v", err)
		pluginLog(stderr, getenv, "info", "trace-id-unknown", where, "no one id answers to the one given")
		return 1
	}
	if err != nil {
		return fail(err)
	}
	table.Notes = append(table.Notes, notes...)
	if asJSON {
		err = table.RenderJSON(stdout, "trace")
	} else {
		err = table.Render(stdout)
	}
	if err != nil {
		return fail(err)
	}
	return 0
}
