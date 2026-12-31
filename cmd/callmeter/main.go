// Command callmeter records Claude Code hook events into a local call store
// and reports on it: `callmeter hook` is the hook entry, `callmeter report`
// the reports over what it recorded.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/doctor"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/installping"
	"github.com/rezzminator/callmeter/internal/meterentry"
	"github.com/rezzminator/callmeter/internal/ompentry"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/reconcile"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// version is set at build time: -ldflags "-X main.version={v}".
var version = "dev"

const usage = `usage: callmeter {hook|meter|import-readings|install-ping|report|trace|classify|redact|reconcile|selfcheck|backfill|omp|doctor|version|help}
  hook      record the hook payload on stdin into the call store
  meter     pass the status line payload on stdin through to stdout and record its usage meters; always exits 0
  import-readings  store past usage-meter readings from a JSON-lines file or stdin; a repeat adds nothing
  install-ping  send the anonymous install count, at most once a UTC day; always exits 0
  report    print a report over the call store
  trace     print one chat, agent, call or request: its rows, faults and log rows in time order
  classify  label the tool calls on stdin by what they did (edit, test, git, ...), optionally with a rules file; only its own run is counted in the store
  redact    rewrite the rows already stored under the privacy rules (never automatic)
  reconcile  compare one chat (--session) or a random sample (--sample) with the transcripts
  selfcheck  the weekly self check: backfill, reconcile --sample 20, redact --check (the hooks start it)
  backfill  fill the columns of rows stored before them, in small writes; safe to run again
  omp       record omp (Oh My Pi) chats: ingest their session files, install or uninstall the extension that does it live
  doctor    check the plugin's health: one ok|WARN|FAIL line per check, read-only
  version   print the version
  help      print this text

` + command.Usage

// hook is the hook entry; a variable so a test can make it panic.
var hook = hookentry.Callmeter

// report is the report entry; a variable so a test can make it panic.
var report = command.CLI

func main() {
	// Only the real process speaks to the person, starts the self check and
	// hands an event over: a test of run does none.
	hookentry.Person = os.Stdout
	hookentry.StartSelfCheck = func(home string, now time.Time) error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		_, err = selfcheck.Start(home, exe, now)
		return err
	}
	if os.Getenv(hookentry.HandedOverEnv) == "" {
		hookentry.HandOver = func(payload []byte, nowMS int64, loss *os.File, lossPath string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			return hookentry.StartHandedOver(exe, payload, nowMS, loss, lossPath)
		}
	} else if os.Getenv(hookentry.HandedOverLossEnv) != "" {
		syscall.CloseOnExec(3) // the held line's lock is this run's alone, not its children's
	}
	if len(os.Args) > 1 && os.Args[1] == "redact" { // it reads the whole store beside busy chats
		selfcheck.LowestPriority(pluginlog.With(context.Background(), pluginlog.Open(version, os.Getenv, os.Stderr).Bind("")))
	}
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

// run is the binary without the process around it: args are the arguments
// after the program name. It returns the exit code: `hook` always 0, `report`
// 0, 1 (a failure or a panic) or 2 (a usage error). Other usage errors return 2.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	log := pluginlog.Open(version, getenv, stderr)
	if len(args) > 0 {
		switch args[0] {
		case "hook":
			return runHook(stdin, stderr, getenv, log)
		case "meter":
			signal.Ignore(syscall.SIGPIPE) // a pipe closed after it is a write error, never the end of the run
			return meterentry.CLI(stdin, stdout, stderr, getenv)
		case "import-readings":
			return counted(args[0], log, stderr, getenv, func() int { return meterentry.Import(args[1:], stdin, stdout, stderr, getenv) })
		case "install-ping":
			return installping.CLI(stderr, getenv) // counts itself: its exit is always 0
		case "report":
			op := "report.unknown"
			if topic := command.Topic(args); topic != "" {
				op = "report." + topic
			}
			return counted(op, log, stderr, getenv, func() int { return report(args, stdout, stderr, getenv) })
		case "trace":
			return counted(args[0], log, stderr, getenv, func() int { return command.Trace(args, stdout, stderr, getenv) })
		case "classify":
			return counted(args[0], log, stderr, getenv, func() int { return command.Classify(args, stdin, stdout, stderr, getenv) })
		case "backfill":
			return counted(args[0], log, stderr, getenv, func() int { return command.Backfill(args, stdout, stderr, getenv) })
		case "omp":
			return counted(args[0], log, stderr, getenv, func() int { return ompentry.CLI(args, stdin, stdout, stderr, getenv) })
		case "reconcile":
			return counted(args[0], log, stderr, getenv, func() int {
				return reconcileCommand(pluginlog.With(context.Background(), log.Bind("")), args[1:], stdout, stderr, getenv)
			})
		case "selfcheck":
			return counted(args[0], log, stderr, getenv, func() int {
				exe, err := os.Executable()
				if err != nil {
					command.Say(stderr, "callmeter selfcheck: resolve this binary: %v", err)
					return 1
				}
				return selfcheck.Run(pluginlog.With(context.Background(), log.Bind("")), exe)
			})
		case "redact":
			return counted(args[0], log, stderr, getenv, func() int { return command.Redact(args, stdout, stderr, getenv) })
		case "doctor":
			return doctor.CLI(args[1:], stdout, stderr, getenv, clock.Real.Now(), version)
		case "version":
			fmt.Fprintf(stdout, "callmeter %s\n", version)
			return 0
		case "help", "-h", "--help":
			fmt.Fprintln(stdout, usage)
			return 0
		}
		command.Say(stderr, "callmeter: unknown command %q", args[0])
	}
	command.Say(stderr, "%v", usage)
	log.Record(pluginlog.Row{Level: "info", Event: "usage-refused", Msg: "unknown or missing command", Where: "cmd/callmeter/main.go#run"})
	return 2
}

// reconcileCommand is `callmeter reconcile` over the store under CALLMETER_HOME.
func reconcileCommand(ctx context.Context, args []string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	home, err := paths.Home(getenv)
	if err != nil {
		command.Say(stderr, "callmeter reconcile: %v", err)
		return 1
	}
	return reconcile.Command(ctx, args, paths.Store(home), home, clock.Real.Now(), stdout, stderr)
}

// counted runs a command and counts how it ended (internal/outcome): exit 0 is
// done, 2 a refused usage, 1 failed, a panic, said and logged as
// {command}-panic, failed too and exit 1.
func counted(op string, log *pluginlog.Logger, stderr io.Writer, getenv paths.Getenv, fn func() int) (code int) {
	ctx := pluginlog.With(context.Background(), log.Bind(""))
	home, _ := paths.Home(getenv) // none: no store to count in, and fn says why
	run := outcome.Start(ctx, op, outcome.IDs{}, outcome.Files{Home: home, Logs: paths.LogDir(getenv)})
	defer run.Close()
	word, cause := outcome.Failed, outcome.Panic
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			name, _, _ := strings.Cut(op, ".")
			fmt.Fprintf(stderr, "callmeter: %s panicked: %v\n%s", name, recovered, stack)
			log.Bind("").Failed(pluginlog.Row{Event: name + "-panic", Where: "cmd/callmeter/main.go#counted",
				Detail: pluginlog.Fields{pluginlog.FieldOp: op}}, fmt.Errorf("%v", recovered), stack)
			code = 1
		}
		callmeter.CountRun(ctx, paths.Store(home), run, word, cause)
	}()
	code = fn()
	switch code {
	case 0:
		word, cause = outcome.Done, outcome.Answered
	case 2:
		word, cause = outcome.Refused, outcome.Usage
		if op == "report.unknown" {
			cause = outcome.UnknownTopic
		}
	default:
		cause = outcome.CommandFailed
	}
	return code
}

// runHook is the hook entry with a net under it: a hook exits 0 on every path,
// and a panic would exit 2, which Claude Code reads as a blocking error. The
// entry counts its own panics; this net holds what happens before its own.
func runHook(stdin io.Reader, stderr io.Writer, getenv paths.Getenv, log *pluginlog.Logger) (code int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			ctx := pluginlog.With(context.Background(), log.Bind(""))
			log.Bind("").Failed(pluginlog.Row{Event: "hook-panic", Where: "cmd/callmeter/main.go#runHook"}, fmt.Errorf("%v", recovered), debug.Stack())
			_ = outcome.Start(ctx, outcome.UnknownHook, outcome.IDs{}, outcome.Files{Logs: paths.LogDir(getenv)}).Missed(outcome.Failed, outcome.Panic) // said by Missed
			code = 0
		}
	}()
	return hook(stdin, stderr, getenv)
}
