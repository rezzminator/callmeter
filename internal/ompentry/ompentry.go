// Package ompentry is the `callmeter omp` command: it records the chats of omp
// (Oh My Pi) from their session files, and installs or removes the extension
// that starts it as a chat runs.
package ompentry

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/omp/extension"
	"github.com/rezzminator/callmeter/internal/omp/ingest"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

const (
	ingestUsage = `usage: callmeter omp ingest [--home DIR] [FILE | --all]
  Record new entries in an omp session FILE and its sub-agents; without FILE, read
  extension events alone. Unless --all is set, piped stdin supplies JSON lines of events.
  --all       read every chat; a repeat resumes where it stopped
  --home DIR  limit to one omp home (default: FILE's home, or all homes for --all)`
	installUsage = `usage: callmeter omp install [--home DIR]
  Install live recording into one omp home or, by default, every detected omp home.`
	uninstallUsage = `usage: callmeter omp uninstall [--home DIR]
  Remove the callmeter extension from one omp home or, by default, every detected omp home.`
	// Usage is the command's usage text.
	Usage = ingestUsage + "\n" + installUsage + "\n" + uninstallUsage
)

// VerbUsage returns the named omp command's help, or "" for an unknown command.
func VerbUsage(verb string) string {
	switch verb {
	case "ingest":
		return ingestUsage
	case "install":
		return installUsage
	case "uninstall":
		return uninstallUsage
	}
	return ""
}

// CLI is `callmeter omp`; args starts with "omp". It returns 0 done, 1 a
// failure, 2 usage.
func CLI(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/ompentry/ompentry.go#CLI"
	refuse := func() int {
		command.Say(stderr, "%v", Usage)
		pluginlog.Open("", getenv, stderr).Bind("").Record(pluginlog.Row{Level: "info", Event: "usage-refused", Msg: "invalid omp arguments", Where: where})
		return 2
	}
	if len(args) < 2 {
		return refuse()
	}
	flags := flag.NewFlagSet("omp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	home := flags.String("home", "", "")
	all := flags.Bool("all", false, "")
	if err := flags.Parse(args[2:]); err != nil {
		return refuse()
	}
	if *home != "" {
		absolute, err := filepath.Abs(*home)
		if err != nil {
			failed(stderr, getenv, "omp-failed", where, err, "callmeter omp %s", args[1])
			return 1
		}
		*home = absolute
	}
	switch args[1] {
	case "ingest":
		if flags.NArg() > 1 || *all && flags.NArg() > 0 {
			return refuse()
		}
		return ompIngest(ingest.Request{Home: *home, File: flags.Arg(0), All: *all, Getenv: getenv}, stdin, stdout, stderr, getenv)
	case "install", "uninstall":
		if flags.NArg() > 0 || *all {
			return refuse()
		}
		return ompExtension(args[1], *home, stdout, stderr, getenv)
	}
	return refuse()
}

// failed says what failed with its cause and logs it as event.
func failed(stderr io.Writer, getenv paths.Getenv, event, where string, err error, format string, args ...any) {
	command.Say(stderr, format+": %v", append(args, err)...)
	pluginlog.Open("", getenv, stderr).Bind("").Failed(pluginlog.Row{Level: "error", Event: event, Where: where}, err, nil)
}

// interactive reports whether input is a terminal: nobody types events, and
// waiting for its end would hang the command.
func interactive(input io.Reader) bool {
	file, ok := input.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func ompIngest(request ingest.Request, stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/ompentry/ompentry.go#ompIngest"
	if !request.All && !interactive(stdin) {
		request.Events = stdin
	}
	ctx := pluginlog.With(context.Background(), pluginlog.Open("", getenv, stderr).Bind(""))
	started := clock.Real.Now()
	summary, err := ingest.Run(ctx, request)
	summary.Log(ctx)
	for _, warning := range summary.Warnings {
		command.Say(stderr, "callmeter omp ingest: %v", warning)
	}
	fmt.Fprintf(stdout, "callmeter omp ingest: %d chats read, %d unchanged, %d entries, %d meter readings, %d ms\n",
		summary.Chats, summary.Unchanged, summary.Entries, summary.Readings, clock.Real.Now().Sub(started).Milliseconds())
	if err != nil {
		failed(stderr, getenv, "omp-ingest-failed", where, err, "callmeter omp ingest")
		return 1
	}
	return 0
}

// ompExtension writes or removes the extension in home, or in every omp home;
// homes that share one extensions folder are one.
func ompExtension(verb, home string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	const where = "internal/ompentry/ompentry.go#ompExtension"
	homes := []string{home}
	if home == "" {
		homes = nil
		for _, h := range omp.Homes(getenv) {
			homes = append(homes, h.Dirs()...)
		}
		if len(homes) == 0 {
			fmt.Fprintln(stdout, "callmeter omp: no omp home on this machine, nothing to do")
			return 0
		}
	}
	code := 0
	done := map[string]bool{}
	for _, home := range homes {
		folder := filepath.Dir(extension.Path(home))
		if resolved, err := filepath.EvalSymlinks(folder); err == nil {
			folder = resolved
		}
		if done[folder] {
			continue
		}
		done[folder] = true
		path := extension.Path(home)
		var err error
		if verb == "install" {
			err = extension.Install(home)
		} else {
			err = extension.Uninstall(home)
		}
		switch {
		case err == nil:
			fmt.Fprintf(stdout, "callmeter omp %s: %s\n", verb, path)
		case verb == "uninstall" && errors.Is(err, extension.ErrForeign):
			fmt.Fprintf(stdout, "callmeter omp uninstall: %s is not callmeter's, left as it is\n", path)
		default:
			failed(stderr, getenv, "omp-extension-failed", where, err, "callmeter omp %s", verb)
			code = 1
		}
	}
	return code
}
