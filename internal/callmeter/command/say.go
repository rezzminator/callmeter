package command

import (
	"fmt"
	"io"

	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Say writes one line of the program's words to a person. It and sayFailed are
// the one way callmeter prints to one (scripts/facade-log.sh).
func Say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format+"\n", args...) // a closed terminal has no one to tell
}

// sayFailed says what failed with its cause and logs it as event, the cause
// redacted by the log's own rules.
func sayFailed(w io.Writer, getenv paths.Getenv, level, event, where string, err error, format string, args ...any) {
	Say(w, format+": %v", append(args, err)...)
	pluginlog.Open("", getenv, w).Bind("").Failed(pluginlog.Row{Level: level, Event: event, Where: where}, err, nil)
}
