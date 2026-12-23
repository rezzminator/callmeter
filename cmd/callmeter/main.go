// Command callmeter records Claude Code hook events into a local call store
// and reports on it: `callmeter hook` is the hook entry, `callmeter report`
// the reports over what it recorded.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/doctor"
	"github.com/rezzminator/callmeter/internal/faultlog"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/installping"
	"github.com/rezzminator/callmeter/internal/meterentry"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// version is set at build time: -ldflags "-X main.version={v}".
var version = "dev"

const usage = `usage: callmeter {hook|meter|import-readings|install-ping|report|classify|redact|doctor|version|help}
  hook      record the hook payload on stdin into the call store
  meter     pass the status line payload on stdin through to stdout and record its usage meters; always exits 0
  import-readings  store past usage-meter readings from a JSON-lines file or stdin; a repeat adds nothing
  install-ping  send the anonymous install count, at most once a UTC day; always exits 0
  report    print a report over the call store
  classify  label the tool calls on stdin by what they did (edit, test, git, ...), optionally with a rules file; touches no store
  redact    rewrite the rows already stored under the privacy rules (never automatic)
  doctor    check the plugin's health: one ok|WARN|FAIL line per check, read-only
  version   print the version
  help      print this text

` + command.Usage

// hook is the hook entry; a variable so a test can make it panic.
var hook = hookentry.Callmeter

// report is the report entry; a variable so a test can make it panic.
var report = command.CLI

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

// run is the binary without the process around it: args are the arguments
// after the program name. It returns the exit code: `hook` always 0, `report`
// 0, 1 (a failure or a panic) or 2 (a usage error). Other usage errors return 2.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) int {
	faultlog.SetVersion(version)
	if len(args) > 0 {
		switch args[0] {
		case "hook":
			return runHook(stdin, stderr, getenv)
		case "meter":
			return runMeter(stdin, stdout, stderr, getenv)
		case "import-readings":
			return meterentry.Import(args[1:], stdin, stdout, stderr, getenv)
		case "install-ping":
			return installping.CLI(stderr, getenv)
		case "report":
			return runReport(args, stdout, stderr, getenv)
		case "classify":
			return command.Classify(args, stdin, stdout, stderr, getenv)
		case "redact":
			return command.Redact(args, stdout, stderr, getenv)
		case "doctor":
			return doctor.CLI(args[1:], stdout, stderr, getenv, clock.Real.Now(), version)
		case "version":
			fmt.Fprintf(stdout, "callmeter %s\n", version)
			return 0
		case "help", "-h", "--help":
			fmt.Fprintln(stdout, usage)
			return 0
		}
		fmt.Fprintf(stderr, "callmeter: unknown command %q\n", args[0])
	}
	fmt.Fprintln(stderr, usage)
	faultlog.Level(stderr, faultlog.ResolveSink(getenv), pluginlog.Row{Level: "info", Event: "usage-refused", Msg: "unknown or missing command", Where: "cmd/callmeter/main.go#run"})
	return 2
}

// runReport recovers a report panic as a failure, preserving usage exit 2.
func runReport(args []string, stdout, stderr io.Writer, getenv paths.Getenv) (code int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			fmt.Fprintf(stderr, "callmeter: report panicked: %v\n%s", recovered, stack)
			faultlog.FailureAt(stderr, faultlog.ResolveSink(getenv), "report", "", "",
				fmt.Errorf("report panicked: %v\n%s", recovered, stack), pluginlog.Row{Event: "hook-panic", Where: "cmd/callmeter/main.go#runReport"})
			code = 1
		}
	}()
	return report(args, stdout, stderr, getenv)
}

// runMeter is the meter entry with a net under it: a status line command
// exits 0 on every path, a recovered panic leaving its stack on stderr and one
// log line.
func runMeter(stdin io.Reader, stdout, stderr io.Writer, getenv paths.Getenv) (code int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			fmt.Fprintf(stderr, "callmeter: meter panicked: %v\n%s", recovered, stack)
			faultlog.FailureAt(stderr, faultlog.ResolveSink(getenv), "meter", "", "",
				fmt.Errorf("meter panicked: %v\n%s", recovered, stack), pluginlog.Row{Event: "meter-panic", Where: "cmd/callmeter/main.go#runMeter"})
			code = 0
		}
	}()
	signal.Ignore(syscall.SIGPIPE) // a pipe closed after it is a write error, never the end of the run
	return meterentry.CLI(stdin, stdout, stderr, getenv)
}

// runHook is the hook entry with a net under it: a hook exits 0 on every path,
// and a panic would exit 2, which Claude Code reads as a blocking error. A
// recovered panic still prints its stack and leaves one log line; an event not
// yet accounted for also leaves one missed.log line with callmeter.PanicReason,
// so the next run counts the lost event as a `terminated` fault.
func runHook(stdin io.Reader, stderr io.Writer, getenv paths.Getenv) (code int) {
	read := &payloadPrefix{}
	defer func() {
		if recovered := recover(); recovered != nil {
			stack := debug.Stack()
			accounted, ok := recovered.(hookentry.AccountedPanic)
			if ok {
				recovered = accounted.Value
			}
			fmt.Fprintf(stderr, "callmeter: hook panicked: %v\n%s", recovered, stack)
			leavePanicLine(read.data, recovered, stack, ok, stderr, getenv)
			code = 0
		}
	}()
	return hook(io.TeeReader(stdin, read), stderr, getenv)
}

// leavePanicLine appends the missed.log line, unless the run's event was
// accounted for, and the log line of a recovered hook panic; with no plugin
// log directory resolvable, stderr is all there is.
func leavePanicLine(prefix []byte, recovered any, stack []byte, accounted bool, stderr io.Writer, getenv paths.Getenv) {
	sink := faultlog.ResolveSink(getenv)
	event, session := panicIDs(prefix)
	if !accounted {
		if err := hookentry.AppendMissed(
			paths.Missed(sink.Levels), event, session, callmeter.PanicReason, clock.Real.Now()); err != nil {
			faultlog.FailureAt(stderr, sink, callmeter.StageTerminated, session, "", err, pluginlog.Row{Event: "append-missed", Where: "cmd/callmeter/main.go#leavePanicLine"})
		}
	}
	faultlog.FailureAt(stderr, sink, callmeter.StageTerminated, session, "",
		fmt.Errorf("hook panicked: %v\n%s", recovered, stack), pluginlog.Row{Event: "hook-panic", Where: "cmd/callmeter/main.go#leavePanicLine"})
}

// payloadPrefixLimit bounds what runHook keeps of the payload for panicIDs:
// Claude Code writes session_id and hook_event_name among the first fields,
// before any tool input or response.
const payloadPrefixLimit = 64 << 10

// payloadPrefix keeps the first payloadPrefixLimit bytes written to it and
// drops the rest, never failing the write, so the tee under the hook never
// changes what the hook reads.
type payloadPrefix struct{ data []byte }

func (p *payloadPrefix) Write(b []byte) (int, error) {
	if room := payloadPrefixLimit - len(p.data); room > 0 {
		p.data = append(p.data, b[:min(room, len(b))]...)
	}
	return len(b), nil
}

// panicIDs reads hook_event_name and session_id from the top-level object of a
// payload prefix, as far as it decodes: a truncated or broken payload yields
// what came before the break, and an empty name for what never came.
func panicIDs(prefix []byte) (event, session string) {
	decoder := json.NewDecoder(bytes.NewReader(prefix))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return "", ""
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return event, session
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return event, session
		}
		var text string
		switch key {
		case "hook_event_name":
			if json.Unmarshal(value, &text) == nil {
				event = text
			}
		case "session_id":
			if json.Unmarshal(value, &text) == nil {
				session = text
			}
		}
	}
	return event, session
}
