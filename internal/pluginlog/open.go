package pluginlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// EnvLevel names the variable setting the lowest level written: debug, info, warning or error.
const EnvLevel = "CALLMETER_LOG_LEVEL"

// EnvDir names the variable every plugin's logs go under, as {dir}/callmeter.
const EnvDir = "PLUGIN_LOG_DIR"

const plugin = "callmeter"

var ranks = map[string]int{"debug": 0, "info": 1, "warning": 2, "error": 3}

// opened is the version the process opened its log with, and the id that ties the rows of one run together.
var opened = struct {
	version, run string
	refused      bool // an EnvLevel no rank answers to was said
}{run: fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixMilli())}

// Open is the process's Logger. cmd/callmeter/main.go opens it first, with the binary's version, before any other
// goroutine; an entry point opens it again with "" for that same version. getenv places the files (Dir), sets the
// level (EnvLevel: unset or unknown is info, debug under go test and on a pre-release) and names the home the door
// writes as ~.
func Open(version string, getenv func(string) string, screen io.Writer) *Logger {
	if version != "" {
		opened.version = version
	}
	version = opened.version
	l := For(plugin, version, Dir(getenv(EnvDir), getenv("HOME"), plugin), screen)
	given := getenv(EnvLevel)
	level, known := ranks[given]
	if !known {
		level = ranks["info"]
		if testing.Testing() || version == "dev" || strings.Contains(version, "-") {
			level = ranks["debug"]
		}
	}
	l.mu.Lock()
	if version != "" {
		l.version = version
	}
	l.floor, l.home = level, getenv("HOME")
	l.mu.Unlock()
	if given != "" && !known && !opened.refused {
		opened.refused = true
		l.Record(Row{Level: "warning", Event: "log-level-invalid", Msg: EnvLevel + " is not debug, info, warning or error",
			Where: "internal/pluginlog/open.go#Open"})
	}
	return l
}

// Bound is a Logger with one chat on every row. Its zero value writes nothing.
type Bound struct {
	*Logger
	session string
}

// Bind hands session to every row the result writes; an entry calls it once, when its payload is decoded.
func (l *Logger) Bind(session string) Bound { return Bound{l, session} }

// Record writes row under the bound session, when it names none, and the run's id.
func (b Bound) Record(row Row) {
	if b.Logger == nil {
		return
	}
	if row.Session == "" {
		row.Session = b.session
	}
	fields := Fields{FieldRun: opened.run}
	for name, value := range row.Detail {
		fields[name] = value
	}
	row.Detail = fields
	b.Logger.Record(row)
}

// Failed writes row with err's text, its innermost type and, for a panic, its stack; called once, where err is
// handled. The msg is row's, or its event in words, then the cause; a row with no level is an error.
func (b Bound) Failed(row Row, err error, stack []byte) {
	if row.Level == "" {
		row.Level = "error"
	}
	if row.Msg == "" {
		row.Msg = strings.ReplaceAll(row.Event, "-", " ")
	}
	row.Msg += ": " + err.Error()
	fields := Fields{FieldError: err.Error(), FieldErrorType: fmt.Sprintf("%T", innermost(err))}
	if len(stack) > 0 {
		fields[FieldStack] = string(stack)
	}
	for name, value := range row.Detail {
		fields[name] = value
	}
	row.Detail = fields
	b.Record(row)
}

func innermost(err error) error {
	for {
		if joined, ok := err.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 0 {
			err = joined.Unwrap()[0]
			continue
		}
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

type contextKey struct{}

// With carries log to everything called under the result: the store's own rows need no logger parameter.
func With(ctx context.Context, log Bound) context.Context {
	return context.WithValue(ctx, contextKey{}, log)
}

// From is the log ctx carries, or one that writes nothing.
func From(ctx context.Context) Bound {
	log, _ := ctx.Value(contextKey{}).(Bound)
	return log
}
