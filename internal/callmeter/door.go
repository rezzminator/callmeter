package callmeter

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"

	"modernc.org/sqlite"

	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// The door of the store. Every value a Tx binds passes it, so nothing Check
// finds is ever written, whoever writes: it is storedText that says what a
// column may hold, for the door, for the copy to the archive, for Check and for
// Redact alike.

// commandOrPathColumns are the column names, in any table, that hold a command
// or a path: stored as typed, so an email address in one is kept by design.
var commandOrPathColumns = map[string]bool{
	"input": true, "program": true, "args": true, "files": true,
	"file_path": true, "path": true, "cwd": true, "transcript_path": true, "persisted_path": true,
	"seat_dir": true, "config_dir": true, "home_dir": true,
	"reading_id": true, // names its seat's directory where no account is known
	"detail":     true, // holds paths: SanitizeDetail tells them from its other strings
}

// storedText is text as column ("table.column", "" when not said) may hold it:
// under the column's own rule, aux being what that needs beside the text, then
// without what pluginlog.StoreSensitive names. Its own output comes back
// unchanged. An error means the rule could not read the text, which is then
// returned with only the second step done.
func storedText(column, aux, text string) (string, error) {
	var err error
	if rule, ok := rules[column]; ok {
		var ruled string
		if ruled, err = rule.rewrite(aux, text); err == nil {
			text = ruled
		}
	}
	_, name, _ := strings.Cut(column, ".")
	return pluginlog.CutStored(text, commandOrPathColumns[name], joins(name)), err
}

// joins reports whether rows are told apart or joined by the column name; "" is
// a value bound without its column, a key as a rule.
func joins(name string) bool {
	return name == "" || name == "path" || strings.HasSuffix(name, "_id") || strings.HasSuffix(name, "_uuid")
}

// Sanitized is JSON that SanitizeInput or SanitizeDetail made: what calls.input,
// events.detail and a turn's lists take, so no writer can pass them anything
// else. The door lets it through unread: a command is parsed once.
type Sanitized string

// bound is a value with the column it is written to and what the column's rule
// needs beside it. A value bound without one is held to the strictest rule: a
// path must say its column.
type bound struct {
	column, aux string
	value       any
}

// asStored is a value read from the store, bound to find its row again.
type asStored string

func (b bound) stored() any {
	var text string
	switch v := b.value.(type) {
	case nil, int64, int, bool, float64, []byte:
		return v
	case Sanitized:
		return string(v)
	case asStored:
		return string(v)
	case string:
		text = v
	case *string:
		if v == nil {
			return nil
		}
		text = *v
	case sql.Null[asStored]: // its Value is a plain string
		if !v.Valid {
			return nil
		}
		return string(v.V)
	case driver.Valuer: // a sql.Null
		value, err := v.Value()
		if err != nil {
			return v // the driver says so
		}
		b.value = value
		return b.stored()
	default:
		value := reflect.ValueOf(v)
		if value.Kind() == reflect.Pointer && !value.IsNil() {
			b.value = value.Elem().Interface()
			return b.stored()
		}
		if value.Kind() != reflect.String {
			return v
		}
		text = value.String()
	}
	text, _ = storedText(b.column, b.aux, text) // a text its rule cannot read is stored cut
	return text
}

// through is args as the door lets them in.
func through(args []any) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		b, ok := arg.(bound)
		if !ok {
			b.value = arg
		}
		out[i] = b.stored()
	}
	return out
}

// door is the only way a Tx reaches its transaction.
type door struct{ tx *sql.Tx }

func (d door) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.tx.ExecContext(ctx, query, through(args)...)
}

func (d door) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.tx.QueryContext(ctx, query, through(args)...)
}

func (d door) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.tx.QueryRowContext(ctx, query, through(args)...)
}

func (d door) PrepareContext(ctx context.Context, query string) (*doorStmt, error) {
	stmt, err := d.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &doorStmt{stmt}, nil
}

type doorStmt struct{ stmt *sql.Stmt }

func (d *doorStmt) ExecContext(ctx context.Context, args ...any) (sql.Result, error) {
	return d.stmt.ExecContext(ctx, through(args)...)
}

func (d *doorStmt) Close() error { return d.stmt.Close() }

// storedFunction is storedText in SQL, for rows SQL itself copies.
const storedFunction = "callmeter_stored"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(storedFunction, 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		column, _ := args[0].(string)
		aux, _ := args[1].(string)
		text, ok := args[2].(string)
		if !ok {
			return args[2], nil
		}
		text, _ = storedText(column, aux, text)
		return text, nil
	})
}

// storedSQL is the SQL of a column of table as the archive may hold it.
func storedSQL(table, column string) string {
	name, aux := table+"."+column, "''"
	if rule, ok := rules[name]; ok {
		aux = rule.aux
	}
	return fmt.Sprintf("%s('%s', %s, %s)", storedFunction, name, aux, name)
}
