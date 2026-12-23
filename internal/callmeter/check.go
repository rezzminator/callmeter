package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// commandOrPathColumns are the column names, in any table, that hold a command
// or a path: stored as typed, so an email address in one is kept by design.
var commandOrPathColumns = map[string]bool{
	"input": true, "program": true, "args": true, "files": true,
	"file_path": true, "path": true, "cwd": true, "transcript_path": true,
	"seat_dir": true, "config_dir": true, "home_dir": true,
}

// Check reads every text column for a pluginlog.StoreSensitive value, and every
// column Redact rewrites for a value today's rules would change or cannot
// read. It writes nothing and returns counts, never a value.
func Check(ctx context.Context, db *sql.DB) ([]Finding, error) {
	var findings []Finding
	columns, err := textColumns(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("list the text columns: %w", err)
	}
	for _, c := range columns {
		counts, err := checkColumn(ctx, db, c[0], c[1])
		if err != nil {
			return nil, fmt.Errorf("check %s.%s: %w", c[0], c[1], err)
		}
		for _, kind := range []string{pluginlog.KindEmail, pluginlog.KindSecret} {
			if counts[kind] > 0 {
				findings = append(findings, Finding{Column: c[0] + "." + c[1], What: kind, N: counts[kind]})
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

func textColumns(ctx context.Context, db *sql.DB) (columns [][2]string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT m.name, p.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' AND upper(p.type) LIKE '%TEXT%' ORDER BY m.name, p.cid`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var c [2]string
		if err := rows.Scan(&c[0], &c[1]); err != nil {
			return nil, err
		}
		columns = append(columns, c)
	}
	return columns, rows.Err()
}

func checkColumn(ctx context.Context, db *sql.DB, table, column string) (map[string]int64, error) {
	marks := make([]string, len(pluginlog.Marks))
	for i, mark := range pluginlog.Marks {
		marks[i] = fmt.Sprintf(`"%s" LIKE '%%%s%%'`, column, mark)
	}
	query := fmt.Sprintf(`SELECT rowid, CAST("%s" AS TEXT) FROM "%s" WHERE rowid > ? AND (%s) ORDER BY rowid LIMIT %d`,
		column, table, strings.Join(marks, " OR "), checkBatch)
	counts := map[string]int64{}
	after := int64(-1 << 62)
	for {
		rows, err := db.QueryContext(ctx, query, after)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			var value string
			if err := rows.Scan(&after, &value); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			n++
			for _, kind := range pluginlog.StoreSensitive(value, commandOrPathColumns[column]) {
				counts[kind]++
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
		switch again, rewriteErr := r.rewrite(aux, value); {
		case rewriteErr != nil:
			unread++
		case again != value:
			older++
		}
	}
	return older, unread, rows.Err()
}
