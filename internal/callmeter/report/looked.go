package report

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// NotLooked is a window a report cannot answer for: nothing was recorded in it,
// so an empty answer would read as "nothing happened".
type NotLooked struct{ Why string }

func (e *NotLooked) Error() string { return "could not look: " + e.Why }

// Looked is what a report looked at and what it misses: its first line (Line)
// and, in --json, its fields.
type Looked struct {
	Since        int64  `json:"since_ms"` // 0 is all time
	HookRuns     int64  `json:"hook_runs"`
	CountedSince int64  `json:"counted_since_ms,omitempty"` // runs are counted from here, when inside the window
	LastEvent    int64  `json:"last_event_ms"`
	Lost         int64  `json:"lost"`
	LostCause    string `json:"lost_cause,omitempty"` // the most frequent
	Chats        int64  `json:"chats_without_cost"`
	Compared     string `json:"compared"`
	line         string
}

// Line is the first line of a report.
func (l *Looked) Line() string { return l.line }

// LookedAt is Look's line alone.
func LookedAt(ctx context.Context, store *callmeter.Store, f Filter, now time.Time) (string, error) {
	looked, err := Look(ctx, store, f, now)
	if err != nil {
		return "", err
	}
	return looked.Line(), nil
}

// Look reads the window, the hook runs counted in
// it, the last event, what was lost and why, the chats whose cost is not known,
// and whether the numbers were compared with the transcripts. A window with no
// hook run in it is a *NotLooked.
//
// Runs and losses are the window's alone: a loss often names no chat, so
// f.Session narrows neither.
func Look(ctx context.Context, store *callmeter.Store, f Filter, now time.Time) (*Looked, error) {
	const step = "callmeter report: read what was looked at: %w"
	since := int64(0)
	span := "all time"
	if !f.Since.IsZero() {
		since = f.Since.UnixMilli()
		span = "since " + f.Since.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	if !store.SchemaComplete() {
		return &Looked{Since: since, Compared: compared(store.Home(), now),
			line: "looked at: " + span + "; " + notGained("loss counts") + ": hook runs, losses and chats without cost not read"}, nil
	}
	// Counted by the hour: the hour the window opens in counts whole.
	var runs, first, last sql.NullInt64
	if err := store.DB().QueryRowContext(ctx, `SELECT
			(SELECT SUM(n) FROM run_counts WHERE op LIKE 'hook.%' AND last_ts >= ?1),
			(SELECT MIN(first_ts) FROM run_counts WHERE op LIKE 'hook.%'),
			COALESCE((SELECT MAX(last_ts) FROM sessions), (SELECT MAX(last_ts) FROM run_counts WHERE op LIKE 'hook.%'))`, since).Scan(&runs, &first, &last); err != nil {
		return nil, fmt.Errorf(step, err)
	}
	switch {
	case !last.Valid:
		return nil, &NotLooked{Why: "no hook run was ever recorded here"}
	case !runs.Valid && last.Int64 < since:
		return nil, &NotLooked{Why: fmt.Sprintf("no hook run %s, the last event is %s old", span, age(now, last.Int64))}
	}
	counted := ""
	if !first.Valid {
		counted = " counted yet"
	} else if first.Int64 > since {
		counted = " (counted since " + time.UnixMilli(first.Int64).UTC().Format("2006-01-02 15:04") + " UTC)"
	}
	// A loss from before runs were counted is its fault row, which names no op.
	var lost int64
	var causes []string
	if err := query(ctx, store, "losses in the window", `SELECT cause, SUM(n) FROM (
			SELECT cause, n FROM run_counts WHERE op LIKE 'hook.%' AND outcome IN ('failed', 'cut', 'lost') AND last_ts >= ?1
			UNION ALL SELECT CASE stage WHEN 'binary' THEN 'binary-missing' ELSE 'signal' END, 1
			FROM faults WHERE op IS NULL AND stage IN ('binary', 'terminated') AND ts >= ?1)
		GROUP BY cause ORDER BY SUM(n) DESC, cause`, []any{since}, func(r rowSource) error {
		var cause string
		var n int64
		if err := r.Scan(&cause, &n); err != nil {
			return err
		}
		lost += n
		causes = append(causes, cause)
		return nil
	}); err != nil {
		return nil, err
	}
	loss := "lost 0"
	if lost > 0 {
		loss = fmt.Sprintf("lost %d (%s)", lost, causes[0])
		if len(causes) > 1 {
			loss = fmt.Sprintf("lost %d (most: %s)", lost, causes[0])
		}
	}
	reqWhere, reqArgs := requestFilter(f)
	var chats int64
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT r.session_id FROM requests r
		WHERE r.session_id IS NOT NULL AND `+reqWhere+` GROUP BY r.session_id HAVING MIN(COALESCE(r.pending, 0)) = 1)`, reqArgs...).Scan(&chats); err != nil {
		return nil, fmt.Errorf(step, err)
	}
	l := &Looked{Since: since, HookRuns: runs.Int64, LastEvent: last.Int64, Lost: lost, Chats: chats,
		Compared: compared(store.Home(), now)}
	if first.Valid && first.Int64 > since {
		l.CountedSince = first.Int64
	}
	if len(causes) > 0 {
		l.LostCause = causes[0]
	}
	l.line = strings.Join([]string{
		fmt.Sprintf("looked at: %s, %d hook runs%s, last event %s ago", span, runs.Int64, counted, age(now, last.Int64)),
		loss, fmt.Sprintf("%d chats without cost", chats), l.Compared}, "; ")
	return l, nil
}

// compared says what the last sampled reconcile found, and how old it is.
func compared(home string, now time.Time) string {
	var result selfcheck.Reconcile
	found, err := selfcheck.Read(selfcheck.ReconcilePath(home), &result)
	switch {
	case err != nil:
		return "could not look at the comparison with transcripts"
	case !found:
		return "not yet compared with transcripts"
	}
	text := fmt.Sprintf("compared with transcripts %s ago, %d of %d differ", age(now, result.TS), result.Differ, result.Compared)
	if now.Sub(time.UnixMilli(result.TS)) > selfcheck.Every {
		text += " (over 7 days old)"
	}
	return text
}

// age is how long before now ts was, in one whole unit: days from two days on.
func age(now time.Time, ts int64) string {
	d := max(now.Sub(time.UnixMilli(ts)), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}
