package report

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// listedRuns is how many of the latest runs that did not end done are listed.
const listedRuns = 10

// lossesWithoutOp are the losses from before runs were counted: fault rows that
// name no operation, counted as LookedAt counts them.
const lossesWithoutOp = `FROM faults WHERE op IS NULL AND stage IN ('binary', 'terminated')`

const causeOfStage = `CASE stage WHEN 'binary' THEN 'binary-missing' ELSE 'signal' END`

// Recording is what was lost and why: the runs of the window by operation,
// outcome and cause, then the latest that did not end done, with the ids
// `callmeter trace` takes. --session narrows the listed runs alone: the counts
// name no chat.
func Recording(ctx context.Context, store *callmeter.Store, f Filter, nameOf NameOf) (*Table, error) {
	t := &Table{
		Empty:  "callmeter: no runs counted in window",
		Title:  f.title("recording", newNames(nameOf)),
		Header: []string{"KIND", "OP", "OUTCOME", "CAUSE", "RUNS", "WHEN", "CHAT", "AGENT", "CALL"},
	}
	if f.Op != "" {
		t.Title += " · op=" + f.Op
	}
	if !store.SchemaComplete() {
		t.Notes = []string{notGained("loss counts")}
		return t, nil
	}
	since := int64(0)
	if !f.Since.IsZero() {
		since = f.Since.UnixMilli()
	}
	stamp := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05") }
	var notDone int64
	err := query(ctx, store, "runs by outcome", `SELECT op, outcome, cause, SUM(n), MAX(last_ts) FROM (
			SELECT op, outcome, cause, n, last_ts FROM run_counts WHERE last_ts >= ?1
			UNION ALL SELECT '-', 'failed', `+causeOfStage+`, 1, COALESCE(ts, 0) `+lossesWithoutOp+` AND COALESCE(ts, 0) >= ?1)
		WHERE ?2 = '' OR op = ?2 GROUP BY op, outcome, cause ORDER BY op, outcome, cause`, []any{since, f.Op}, func(r rowSource) error {
		var op, word, cause string
		var n, last int64
		if err := r.Scan(&op, &word, &cause, &n, &last); err != nil {
			return err
		}
		if word != "done" {
			notDone += n
		}
		t.Rows = append(t.Rows, []string{"runs", op, word, cause, itoa(n), stamp(last), "", "", ""})
		return nil
	})
	if err != nil {
		return nil, err
	}
	var listed int64
	err = query(ctx, store, "latest runs not done", `SELECT ts, op, outcome, cause, session_id, agent_id, tool_use_id FROM (
			SELECT fault_id, COALESCE(ts, 0) AS ts, op, outcome, COALESCE(cause, '-') AS cause, session_id, agent_id, tool_use_id
				FROM faults WHERE op IS NOT NULL AND outcome IS NOT NULL AND outcome <> 'done'
			UNION ALL SELECT fault_id, COALESCE(ts, 0), '-', 'failed', `+causeOfStage+`, session_id, agent_id, tool_use_id `+lossesWithoutOp+`)
		WHERE ts >= ?1 AND (?2 = '' OR op = ?2) AND (?3 = '' OR session_id = ?3)
		ORDER BY ts DESC, fault_id DESC LIMIT ?4`, []any{since, f.Op, f.Session, min(listedRuns, f.limit())}, func(r rowSource) error {
		var ts int64
		var op, word, cause string
		var session, agent, call sql.NullString
		if err := r.Scan(&ts, &op, &word, &cause, &session, &agent, &call); err != nil {
			return err
		}
		listed++
		t.Rows = append(t.Rows, []string{"run", op, word, cause, "1", stamp(ts),
			textCell(&session.String), textCell(&agent.String), textCell(&call.String)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if f.Session != "" {
		t.Notes = append(t.Notes, "--session narrows the listed runs alone: the counts are the window's")
	}
	if notDone > listed {
		t.Notes = append(t.Notes, fmt.Sprintf("%d runs did not end done and %d of them are listed: the latest %d with a row of their own", notDone, listed, min(listedRuns, f.limit())))
	}
	gaps, err := recordingNotes(ctx, store, f)
	if err != nil {
		return nil, err
	}
	t.Notes = append(t.Notes, gaps...)
	return t, nil
}
