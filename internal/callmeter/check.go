package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Finding is how many values of one column hold what the store may not.
type Finding struct {
	Column, What string
	N            int64
}

// checkBatch bounds one read, so a scan of a large store never pins the WAL.
const checkBatch = 2000

// Check reads every text column for a pluginlog.StoreSensitive value, and
// every column with a rule of its own for a value the rule would change or
// cannot read. The door (storedText) lets none of them in and Redact clears
// those stored before it, but for a value that cannot be read. It writes
// nothing and returns counts, never a value.
func Check(ctx context.Context, db *sql.DB) ([]Finding, error) {
	var findings []Finding
	sensitive, err := sensitiveColumns(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, c := range sensitive {
		for _, kind := range []string{pluginlog.KindEmail, pluginlog.KindSecret} {
			if c.kinds[kind] > 0 {
				findings = append(findings, Finding{Column: c.column, What: kind, N: c.kinds[kind]})
			}
		}
	}
	held, err := heldRedactions(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, r := range held {
		older, unread, err := checkRedaction(ctx, db, r)
		if err != nil {
			return nil, fmt.Errorf("check %s: %w", r.column, err)
		}
		if older > 0 {
			findings = append(findings, Finding{Column: r.column, What: "text the privacy rules now remove (`callmeter redact` rewrites it)", N: older})
		}
		if unread > 0 {
			findings = append(findings, Finding{Column: r.column, What: "a value that could not be read, so is unchecked", N: unread})
		}
	}
	return findings, nil
}

// sensitiveColumn is a text column ("table.column") that holds what
// pluginlog.StoreSensitive names, and how many values of each kind.
type sensitiveColumn struct {
	column string
	kinds  map[string]int64
}

// sensitiveColumns finds them in one pass over each table, whatever its number
// of columns: a pass reads the whole table from the disk.
func sensitiveColumns(ctx context.Context, db *sql.DB) (found []sensitiveColumn, err error) {
	tables, err := textColumns(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("list the text columns: %w", err)
	}
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		columns := tables[table]
		counts, err := checkTable(ctx, db, table, columns)
		if err != nil {
			return nil, fmt.Errorf("check %s: %w", table, err)
		}
		for i, kinds := range counts {
			if len(kinds) > 0 {
				found = append(found, sensitiveColumn{table + "." + columns[i], kinds})
			}
		}
	}
	return found, nil
}

// textColumns is the text columns of each table.
func textColumns(ctx context.Context, db *sql.DB) (columns map[string][]string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' AND upper(p.type) LIKE '%TEXT%' ORDER BY m.name, p.cid`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	columns = map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, err
		}
		columns[table] = append(columns[table], column)
	}
	return columns, rows.Err()
}

// marked is the SQL condition a value of column must meet to hold what
// StoreSensitive finds.
func marked(column string) string {
	marks := make([]string, len(pluginlog.Marks))
	for i, mark := range pluginlog.Marks {
		marks[i] = fmt.Sprintf(`instr("%s", '%s')`, column, mark)
	}
	return "(" + strings.Join(marks, " OR ") + ")"
}

// checkTable counts, for each of columns, its values of each kind.
func checkTable(ctx context.Context, db *sql.DB, table string, columns []string) ([]map[string]int64, error) {
	values, conditions := make([]string, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		values[i], conditions[i] = fmt.Sprintf(`CAST("%s" AS TEXT)`, column), marked(column)
	}
	query := fmt.Sprintf(`SELECT rowid, %s FROM "%s" WHERE rowid > ? AND (%s) ORDER BY rowid LIMIT %d`,
		strings.Join(values, ", "), table, strings.Join(conditions, " OR "), checkBatch)
	counts := make([]map[string]int64, len(columns))
	texts, after := make([]sql.NullString, len(columns)), int64(-1<<62)
	into := []any{&after}
	for i := range texts {
		counts[i] = map[string]int64{}
		into = append(into, &texts[i])
	}
	for {
		rows, err := db.QueryContext(ctx, query, after)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			if err := rows.Scan(into...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			n++
			for i, text := range texts {
				for _, kind := range pluginlog.StoreSensitive(text.String, commandOrPathColumns[columns[i]]) {
					counts[i][kind]++
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		if n < checkBatch {
			return counts, nil
		}
	}
}

func checkRedaction(ctx context.Context, db *sql.DB, r redaction) (older, unread int64, err error) {
	rows, err := db.QueryContext(ctx, r.selectRows())
	if err != nil {
		return 0, 0, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var key any
		var aux, value string
		if err := rows.Scan(&key, &aux, &value); err != nil {
			return 0, 0, err
		}
		switch again, rewriteErr := r.judge(aux, value); {
		case rewriteErr != nil:
			unread++
		case again != value:
			older++
		}
	}
	return older, unread, rows.Err()
}
