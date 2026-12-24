package callmeter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// RedactCount is how many rows of one column a Redact pass changed, and the
// keys of the rows it could not read, which keep their stored text.
type RedactCount struct {
	Column     string
	Rows       int64
	Unreadable []string
}

// Redact rewrites the rows already stored the way they are written now: every
// calls.input through SanitizeInput (a Bash command's heredoc bodies cut out,
// free text sized), every calls.error through SanitizeError, every
// events.detail through SanitizeDetail for its event, every faults.error
// through sanitizeFault, every stop_hook_runs.name StopHookName could not store
// through redactHookName. A call whose input changed loses its command_parts
// rows in the same write, which the next report parses again from the redacted
// input. Rows are read and rewritten outside the write lock, and written in
// b's short writes: a row another writer changed since it was read is left to
// that writer. A row whose value cannot be read is left exactly as stored, its
// command_parts too, and named in Unreadable; the pass goes on. A failed write
// stops the pass: what was written stays, every row whole, and the next pass
// finishes. Redact is an explicit command, never a migration; a second pass
// changes nothing. It sets secure_delete on the store's connection, so the
// bytes it removes are zeroed where they were (TruncateWAL then drops them from
// the log); a copy SQLite left in a page's unused space when it moved rows can
// stay until a VACUUM, which would hold the write lock for the whole store. It
// returns the rows changed per column: calls.input, calls.error,
// events.detail, faults.error, stop_hook_runs.name, then the command_parts
// rows deleted; with an error, the columns it reached. A column the file does
// not have (the archive keeps no input, error or detail) holds nothing and is
// left out.
func (b *Backfiller) Redact(ctx context.Context) ([]RedactCount, error) {
	if _, err := b.Store.db.ExecContext(ctx, "PRAGMA secure_delete=ON"); err != nil {
		return nil, fmt.Errorf("callmeter store %s: redact: set secure_delete: %w", b.Store.path, err)
	}
	held, err := heldRedactions(ctx, b.Store.db)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: redact: %w", b.Store.path, err)
	}
	var counts []RedactCount
	var parts int64
	for _, r := range held {
		count, deleted, err := b.redactColumn(ctx, r)
		counts, parts = append(counts, count), parts+deleted
		if err != nil {
			return append(counts, RedactCount{Column: "command_parts", Rows: parts}),
				fmt.Errorf("callmeter store %s: redact %s: %w", b.Store.path, r.column, err)
		}
	}
	return append(counts, RedactCount{Column: "command_parts", Rows: parts}), nil
}

// rewritten is one value to write back: its row, and what it was read as.
type rewritten struct {
	rowid      int64
	old, value string
}

// redactColumn rewrites one column, a page of checkBatch rows at a time so no
// read pins the write-ahead log, and returns its count and the command_parts
// rows deleted with it. A row that cannot be redacted keeps its text, never
// loses it, and never stops the rows after it.
func (b *Backfiller) redactColumn(ctx context.Context, r redaction) (count RedactCount, parts int64, err error) {
	count.Column = r.column
	table, column := r.table(), r.value()
	update := fmt.Sprintf("UPDATE %s SET %s = ? WHERE rowid = ? AND CAST(%s AS TEXT) = ?", table, column, column)
	after := int64(-1 << 62)
	for tries := 0; ; {
		var todo []rewritten
		read, err := b.redactPage(ctx, r, &after, func(rowid int64, key any, aux, old string) {
			value, err := r.rewrite(aux, old)
			switch {
			case err != nil:
				if id := fmt.Sprint(key); !slices.Contains(count.Unreadable, id) { // a row read twice counts once
					count.Unreadable = append(count.Unreadable, id)
				}
			case value != old:
				todo = append(todo, rewritten{rowid, old, value})
			}
		})
		if err != nil {
			return count, parts, err
		}
		missed := int64(math.MaxInt64) // the first row changed under this pass
		rows, deleted, err := writeBatches(ctx, b, todo, backfillBatch, func(tx *Tx, w rewritten) (int64, int64, error) {
			n, err := tx.exec(ctx, "rewrite "+r.column, update, w.value, w.rowid, w.old)
			if err == nil && n == 0 {
				missed = min(missed, w.rowid)
			}
			if err != nil || n == 0 || r.column != "calls.input" {
				return n, 0, err
			}
			deleted, err := tx.exec(ctx, "delete a rewritten call's command_parts",
				"DELETE FROM command_parts WHERE tool_use_id = (SELECT tool_use_id FROM calls WHERE rowid = ?)", w.rowid)
			return n, deleted, err
		})
		count.Rows, parts = count.Rows+rows, parts+deleted
		// A hook rewrote a row between the read and the write: its new value
		// is read again, or the row keeps text the pass says it removed.
		if err == nil && missed != math.MaxInt64 && tries < truncateTries {
			tries++
			after = missed - 1
			continue
		}
		if err != nil || read < checkBatch {
			return count, parts, err
		}
	}
}

// redactPage hands each of the next checkBatch rows of r past after to each,
// moving after past them, and returns how many there were.
func (b *Backfiller) redactPage(ctx context.Context, r redaction, after *int64,
	each func(rowid int64, key any, aux, value string),
) (read int, err error) {
	type stored struct {
		key        any
		aux, value string
	}
	rows, err := b.Store.db.QueryContext(ctx, fmt.Sprintf("SELECT rowid, %s, %s, %s FROM %s WHERE rowid > ? AND %s IS NOT NULL ORDER BY rowid LIMIT %d",
		r.key, r.aux, r.value(), r.table(), r.value(), checkBatch), *after)
	if err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	var page []stored
	var rowids []int64
	for rows.Next() {
		var rowid int64
		var s stored
		if err := rows.Scan(&rowid, &s.key, &s.aux, &s.value); err != nil {
			return 0, errors.Join(fmt.Errorf("scan: %w", err), rows.Close())
		}
		page, rowids = append(page, s), append(rowids, rowid)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	// The connection is free again before the values are sanitized.
	for i, s := range page {
		*after = rowids[i]
		each(rowids[i], s.key, s.aux, s.value)
	}
	return len(page), nil
}

const (
	// truncateTries and truncateWait bound TruncateWAL: each try holds the
	// write lock while it waits for readers, truncateWait at most.
	truncateTries = 50
	truncateWait  = 100 * time.Millisecond
)

// TruncateWAL copies the write-ahead log into the store and empties it, so text
// a write removed does not stay in the log. The copy takes no write lock; the
// emptying does, in tries that count in LongestMS, b.Pause after each failed one. false
// means a reader or writer kept the log in use through every try.
func (b *Backfiller) TruncateWAL(ctx context.Context) (emptied bool, err error) {
	s := b.Store
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("callmeter store %s: take a connection to empty the log: %w", s.path, err)
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	restore, err := s.shortenBusyWait(ctx, conn, truncateWait.Milliseconds())
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, restore()) }()
	var busy, frames, copied int64
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied); err != nil {
		return false, fmt.Errorf("callmeter store %s: checkpoint the log: %w", s.path, err)
	}
	for range truncateTries {
		started := clock.Real.Now()
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied); err != nil {
			return false, fmt.Errorf("callmeter store %s: empty the log: %w", s.path, err)
		}
		b.LongestMS = max(b.LongestMS, clock.Real.Now().Sub(started).Milliseconds())
		if busy == 0 {
			return true, nil
		}
		if b.Pause != nil {
			b.Pause()
		}
	}
	return false, nil
}

// redaction is one column Redact rewrites ("table.column"): the key that names
// an unreadable row, what the rule needs beside the value, and today's rule for
// that value. Redact applies it and Check counts what it would change.
type redaction struct {
	column, key, aux string
	rewrite          func(aux, value string) (string, error)
}

func (r redaction) table() string { table, _, _ := strings.Cut(r.column, "."); return table }

func (r redaction) value() string { _, value, _ := strings.Cut(r.column, "."); return value }

// heldRedactions is the redactions whose column db has.
func heldRedactions(ctx context.Context, db *sql.DB) ([]redaction, error) {
	var held []redaction
	for _, r := range redactions {
		var has bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)",
			r.table(), r.value()).Scan(&has); err != nil {
			return nil, fmt.Errorf("look for %s: %w", r.column, err)
		}
		if has {
			held = append(held, r)
		}
	}
	return held, nil
}

// selectRows reads every (key, aux, value) row of the column.
func (r redaction) selectRows() string {
	return fmt.Sprintf("SELECT %s, %s, %s FROM %s WHERE %s IS NOT NULL", r.key, r.aux, r.value(), r.table(), r.value())
}

// redactions is every column Redact rewrites, in the order it reports them.
var redactions = []redaction{
	{"calls.input", "tool_use_id", "COALESCE(tool, '')",
		func(tool, input string) (string, error) { return SanitizeInput(tool, json.RawMessage(input)) }},
	{"calls.error", "tool_use_id", "''",
		func(_, text string) (string, error) { return SanitizeError(text), nil }},
	{"events.detail", "event_id", "COALESCE(event, '') || char(9) || COALESCE(tool_name, '')",
		func(eventTool, detail string) (string, error) {
			// The tool from its column, which omits it from the detail; a
			// PermissionDenied stored before it filled the column names it there.
			event, tool, _ := strings.Cut(eventTool, "\t")
			if tool == "" {
				_, tool = detailHead(json.RawMessage(detail))
			}
			return sanitizeEventDetail(event, tool, json.RawMessage(detail), nil)
		}},
	{"faults.error", "fault_id", "COALESCE(stage, '')",
		func(stage, text string) (string, error) { return sanitizeFault(stage, text), nil }},
	{"stop_hook_runs.name", "rowid", "entry_id || char(0) || seq",
		func(row, name string) (string, error) { return redactHookName(row, name), nil }},
}

// redactHookName is a stored Stop-hook name as StopHookName could store it.
// The command is gone, so the name's shape decides: one HookNameKept accepts
// stays; any other came from a prompt hook's prose under an older namer and
// becomes `prompt#` and 8 hex digits of the SHA-256 of the old name salted
// with its row (entry_id and seq), since a lone word's hash is reversed by
// trying a dictionary. The result is a kept shape, so a second pass keeps it.
func redactHookName(row, name string) string {
	if HookNameKept(name) {
		return name
	}
	return "prompt#" + shortSum(name+"\x00"+row)
}
