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
	OmpRuns      int64  `json:"omp_runs,omitempty"`         // how often omp chats were read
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
	var runs, last sql.NullInt64
	var ompRuns int64
	if err := store.DB().QueryRowContext(ctx, `SELECT
			(SELECT SUM(n) FROM run_counts WHERE op LIKE 'hook.%' AND last_ts >= ?1),
			COALESCE((SELECT SUM(n) FROM run_counts WHERE op = 'omp' AND last_ts >= ?1), 0),
			COALESCE((SELECT MAX(last_ts) FROM sessions), (SELECT MAX(last_ts) FROM run_counts WHERE op LIKE 'hook.%'))`, since).Scan(&runs, &ompRuns, &last); err != nil {
		return nil, fmt.Errorf(step, err)
	}
	switch {
	case !last.Valid:
		return nil, &NotLooked{Why: "no hook run was ever recorded here"}
	case !runs.Valid && last.Int64 < since:
		return nil, &NotLooked{Why: fmt.Sprintf("no hook run %s, the last event is %s old", span, age(now, last.Int64))}
	}
	losses, err := CountLosses(ctx, store, since)
	if err != nil {
		return nil, err
	}
	loss := "lost 0"
	if losses.Lost > 0 {
		loss = fmt.Sprintf("lost %d (%s)", losses.Lost, losses.CauseLabel())
	}
	reqWhere, reqArgs := requestFilter(f)
	var chats int64
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT r.session_id FROM requests r
		WHERE r.session_id IS NOT NULL AND `+reqWhere+` GROUP BY r.session_id HAVING MIN(COALESCE(r.pending, 0)) = 1)`, reqArgs...).Scan(&chats); err != nil {
		return nil, fmt.Errorf(step, err)
	}
	l := &Looked{Since: since, HookRuns: runs.Int64, OmpRuns: ompRuns, LastEvent: last.Int64, Lost: losses.Lost, Chats: chats,
		Compared: compared(store.Home(), now)}
	l.CountedSince = losses.CountedSince
	if len(losses.causes) > 0 {
		l.LostCause = losses.causes[0]
	}
	omp := ""
	if ompRuns > 0 {
		omp = fmt.Sprintf(", omp chats read %d times", ompRuns)
	}
	l.line = strings.Join([]string{
		fmt.Sprintf("looked at: %s, %d hook runs%s%s, last event %s ago", span, runs.Int64, losses.CountedNote(), omp, age(now, last.Int64)),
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

// Losses are the hook runs lost in a window and how far back runs are counted:
// what a report's first line and doctor's lost-events line both say.
type Losses struct {
	Lost         int64
	First        int64    // Unix ms of the earliest loss, 0 with none
	CountedSince int64    // runs are counted from here, when inside the window
	causes       []string // the most frequent first
	uncounted    bool     // no hook run was counted yet
}

// CauseLabel names the losses' cause, the most frequent when there are several;
// "" with no loss.
func (l Losses) CauseLabel() string {
	switch len(l.causes) {
	case 0:
		return ""
	case 1:
		return l.causes[0]
	}
	return "most: " + l.causes[0]
}

// CountedNote says since when runs were counted, when that is inside the window.
func (l Losses) CountedNote() string {
	switch {
	case l.uncounted:
		return " counted yet"
	case l.CountedSince > 0:
		return " (counted since " + time.UnixMilli(l.CountedSince).UTC().Format("2006-01-02 15:04") + " UTC)"
	}
	return ""
}

// CountLosses counts the hook runs lost since since (Unix ms, 0 for all time);
// one filled in from a transcript (`lost`) is no loss any more.
// Counted by the hour: the hour the window opens in counts whole. A loss from
// before runs were counted is its fault row, which names no op.
func CountLosses(ctx context.Context, store *callmeter.Store, since int64) (Losses, error) {
	var l Losses
	var first sql.NullInt64
	if err := store.DB().QueryRowContext(ctx, `SELECT MIN(first_ts) FROM run_counts WHERE op LIKE 'hook.%'`).Scan(&first); err != nil {
		return Losses{}, fmt.Errorf("callmeter report: read since when runs are counted: %w", err)
	}
	l.uncounted = !first.Valid
	if first.Valid && first.Int64 > since {
		l.CountedSince = first.Int64
	}
	err := query(ctx, store, "losses in the window", `SELECT cause, SUM(n), MIN(at) FROM (
			SELECT cause, n, first_ts AS at FROM run_counts WHERE op LIKE 'hook.%' AND outcome IN ('failed', 'cut') AND last_ts >= ?1
			UNION ALL SELECT `+callmeter.LossCause+`, 1, ts `+lossesWithoutOp+` AND ts >= ?1)
		GROUP BY cause ORDER BY SUM(n) DESC, cause`, []any{since}, func(r rowSource) error {
		var cause string
		var n, at int64
		if err := r.Scan(&cause, &n, &at); err != nil {
			return err
		}
		if l.Lost == 0 || at < l.First {
			l.First = at
		}
		l.Lost += n
		l.causes = append(l.causes, cause)
		return nil
	})
	if err != nil {
		return Losses{}, err
	}
	return l, nil
}
