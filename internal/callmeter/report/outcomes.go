package report

import (
	"context"
	"slices"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// Outcomes lists what the chats did, latest first, in one table: `edit` per
// session and file (lines added and removed), `commit` per session and sha
// (its branch), `test` per session and runner (runs that passed and failed). A
// cell a kind has no value for is "-". A test call with no result recorded is
// neither passed nor failed.
func Outcomes(ctx context.Context, store *callmeter.Store, f Filter, nameOf NameOf) (*Table, error) {
	n := newNames(nameOf)
	t := &Table{
		Title:  f.title("outcomes", n),
		Header: []string{"KIND", "CHAT", "SUBJECT", "BRANCH", "ADDED", "REMOVED", "PASSED", "FAILED", "LAST"},
	}
	where, args := f.where()
	// The lines of every file a call changed and every commit it made: its own
	// row's, then the further ones of an omp call.
	edits := `SELECT c.session_id, c.file_path, c.lines_added, c.lines_removed, c.ts FROM calls c
		WHERE (c.lines_added IS NOT NULL OR c.lines_removed IS NOT NULL) AND ` + where
	editArgs := slices.Clone(args)
	commits := `SELECT c.session_id, c.commit_sha, c.commit_branch, c.ts FROM calls c WHERE c.commit_sha IS NOT NULL AND ` + where
	commitArgs := slices.Clone(args)
	if store.SchemaComplete() {
		commits += ` UNION ALL SELECT c.session_id, w.commit_sha, w.commit_branch, c.ts
			FROM calls c CROSS JOIN call_commits w ON w.tool_use_id = c.tool_use_id WHERE w.commit_sha IS NOT NULL AND ` + where
		commitArgs = append(commitArgs, args...)
		edits += ` UNION ALL SELECT c.session_id, w.file_path, w.lines_added, w.lines_removed, c.ts
			FROM calls c CROSS JOIN call_files w ON w.tool_use_id = c.tool_use_id
			WHERE (w.lines_added IS NOT NULL OR w.lines_removed IS NOT NULL) AND ` + where
		editArgs = append(editArgs, args...)
	}
	// The rows are read in full before any chat name is: a name lookup reads
	// the store, and the store has one connection.
	type outcomeRow struct {
		kind                                 string
		session, subject, branch             *string
		added, removed, passed, failed, last *int64
	}
	var found []outcomeRow
	err := query(ctx, store, "outcomes",
		`SELECT kind, session_id, subject, branch, added, removed, passed, failed, last FROM (
			SELECT 'edit' AS kind, session_id, file_path AS subject, NULL AS branch,
				SUM(lines_added) AS added, SUM(lines_removed) AS removed, NULL AS passed, NULL AS failed,
				MAX(ts) AS last
			FROM (`+edits+`) GROUP BY session_id, file_path
			UNION ALL
			SELECT 'commit', session_id, commit_sha, MAX(commit_branch), NULL, NULL, NULL, NULL, MAX(ts)
			FROM (`+commits+`) GROUP BY session_id, commit_sha
			UNION ALL
			SELECT 'test', c.session_id, c.test_runner, NULL, NULL, NULL,
				SUM(CASE WHEN c.failed = 0 THEN 1 ELSE 0 END), SUM(CASE WHEN c.failed = 1 THEN 1 ELSE 0 END), MAX(c.ts)
			FROM calls c WHERE c.test_runner IS NOT NULL AND `+where+`
			GROUP BY c.session_id, c.test_runner
		) ORDER BY last DESC, kind, subject, session_id LIMIT ?`,
		append(append(append(editArgs, commitArgs...), args...), f.limit()),
		func(r rowSource) error {
			var row outcomeRow
			if err := r.Scan(
				&row.kind, &row.session, &row.subject, &row.branch, &row.added, &row.removed, &row.passed, &row.failed, &row.last,
			); err != nil {
				return err
			}
			found = append(found, row)
			return nil
		})
	if err != nil {
		return nil, err
	}
	for _, row := range found {
		chat := "-"
		if row.session != nil && *row.session != "" {
			chat = n.of(*row.session)
		}
		t.Rows = append(t.Rows, []string{
			row.kind, chat, textCell(row.subject), textCell(row.branch), intCell(row.added), intCell(row.removed),
			intCell(row.passed), intCell(row.failed), stampCell(row.last),
		})
	}
	if t.Notes, err = topicNotes(ctx, store, f, n, false); err != nil {
		return nil, err
	}
	return t, nil
}
