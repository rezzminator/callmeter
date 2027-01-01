package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/meterentry"
	"github.com/rezzminator/callmeter/internal/ompentry"
)

// discovery runs before opening logs, counting outcomes or touching stdin.
// A bare help is a command, not a reserved filename, ID or ssh host.
func discovery(args []string, stdout, stderr io.Writer) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	asked := args[0] == "help" || helpFlag(args[0])
	if asked {
		args = args[1:]
		if len(args) == 0 {
			fmt.Fprintln(stdout, usage)
			return 0, true
		}
	}
	verb, rest := args[0], args[1:]
	if len(rest) == 0 && !asked {
		return 0, false
	}
	switch verb {
	case "hook", "meter", "install-ping", "selfcheck", "version":
		// These commands used to silently run even with stray arguments.
		if !asked && (len(rest) != 1 || rest[0] != "help" && !helpFlag(rest[0])) {
			command.Say(stderr, "%s", commandUsage(verb))
			return 2, true
		}
		asked = true
	case "report", "omp":
		if len(rest) > 0 && rest[0] == "help" {
			asked, rest = true, rest[1:]
		}
	}
	var topic string
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			break
		}
		if helpFlag(arg) {
			asked = true
			break
		}
		if strings.HasPrefix(arg, "-") {
			// Go flags also accept a single dash. An inline =value never
			// consumes the next word, even if the value is empty.
			if takesValue(verb, strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")) {
				i++
			}
		} else if topic == "" {
			topic = arg
		}
	}
	if !asked {
		return 0, false
	}
	text := commandUsage(verb)
	if text == "" {
		command.Say(stderr, "callmeter: unknown command %q\n%s", verb, usage)
		return 2, true
	}
	if topic != "" && (verb == "report" || verb == "omp") {
		var detail string
		if verb == "report" {
			detail = command.TopicUsage(topic)
		} else {
			detail = ompentry.VerbUsage(topic)
		}
		if detail == "" {
			command.Say(stderr, "callmeter %s: unknown %q\n%s", verb, topic, text)
			return 2, true
		}
		text = detail
	}
	fmt.Fprintln(stdout, text)
	return 0, true
}

func takesValue(verb, name string) bool {
	switch verb {
	case "report":
		switch name {
		case "since", "project", "agent-type", "session", "limit", "view", "op", "from":
			return true
		}
	case "omp":
		return name == "home"
	case "classify":
		return name == "rules"
	case "backfill":
		return name == "limit"
	case "doctor":
		return name == "since"
	case "reconcile":
		return name == "session" || name == "sample" || name == "seed" || name == "projects"
	}
	return false
}

func helpFlag(arg string) bool {
	return arg == "--help" || arg == "-h" || arg == "-help" || arg == "--h"
}

func commandUsage(verb string) string {
	switch verb {
	case "help", "-h", "--help":
		return usage
	case "hook":
		return `usage: callmeter hook < event.json
  Record one Claude Code hook payload from stdin. Hook failures do not block the session.`
	case "meter":
		return `usage: callmeter meter < status.json
  Pipe the Claude Code status line through this command. It copies stdin unchanged
  to stdout and records the usage meters. To see readings: callmeter report meter`
	case "import-readings":
		return meterentry.ImportUsage
	case "install-ping":
		return `usage: callmeter install-ping
  SessionStart enables marketplace auto-update and sends an anonymous install count
  at most once per UTC day. Set CALLMETER_INSTALL_PING_OFFLINE=1 to disable the ping.`
	case "report":
		return command.Usage
	case "trace":
		return command.TraceUsage
	case "classify":
		return command.ClassifyUsage
	case "redact":
		return command.RedactUsage
	case "reconcile":
		return `usage: callmeter reconcile --session ID [--projects DIRS]
       callmeter reconcile --sample N [--seed S] [--projects DIRS]
  Compare stored rows with transcripts for one chat or N random chats quiet for an hour.
  --seed S         repeat a sample using its numeric seed
  --projects DIRS  comma-separated Claude Code projects directories`
	case "selfcheck":
		return `usage: callmeter selfcheck
  Run the weekly checks now: backfill, reconcile --sample 20 and redact --check.`
	case "backfill":
		return command.BackfillUsage
	case "omp":
		return ompentry.Usage
	case "doctor":
		return `usage: callmeter doctor [--since RFC3339]
  Check plugin health without making changes. Read the ok, WARN and FAIL lines;
  the exit code does not indicate health. Default window: last 24 hours.`
	case "version":
		return "usage: callmeter version\n  Print the callmeter binary version."
	}
	return ""
}
