package callmeter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// The kinds a backfill reports: transcript counts the chats settled from their
// transcripts, ledger the cost-ledger files read, each other one the old-row
// side of a column a hook now writes.
const (
	BackfillTranscript   = "transcript"
	BackfillInterrupt    = "is_interrupt"
	BackfillRunStop      = "run_stop"
	BackfillAccount      = "account"
	BackfillCommandParts = "command_parts" // counted by the command, which owns the parser
	BackfillCompaction   = "compaction"
	BackfillLedger       = "ledger"
)

// backfillBatch is how many rows one write of a backfill changes at most, and
// ShortWrite how long it takes rows for, so a hook waits for one short
// transaction at most, on a busy disk too.
const backfillBatch = 500

var ShortWrite = 100 * time.Millisecond

// BackfillCount is one kind's rows: changed by this run, still to change, and
// never to be changed (nothing stored says what they held) or, for transcript
// and ledger, not read by this run.
type BackfillCount struct {
	Kind     string `json:"kind"`
	Done     int64  `json:"done"`
	Left     int64  `json:"left"`
	CouldNot int64  `json:"could_not"`
}

// Backfiller runs one backfill: Limit rows of each kind at most (0 for all),
// Pause called between two writes; LongestMS is its longest write. Home is what
// `~` means in a command Redact rewrites.
type Backfiller struct {
	Store     *Store
	Home      string
	Limit     int
	Pause     func()
	LongestMS int64
}

// Write runs fn in one short transaction, times how long it held the write
// lock, its commit included, and pauses.
func (b *Backfiller) Write(ctx context.Context, fn func(*Tx) error) error {
	var locked time.Time
	err := b.Store.BatchHeld(ctx, func() { locked = clock.Real.Now() }, fn)
	if !locked.IsZero() {
		b.LongestMS = max(b.LongestMS, clock.Real.Now().Sub(locked).Milliseconds())
	}
	if err == nil && b.Pause != nil {
		b.Pause()
	}
	return err
}

// keys reads the first column, then any others, of every row of query.
func (b *Backfiller) keys(ctx context.Context, what, query string, args ...any) (found [][]string, err error) {
	rows, err := b.Store.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list %s: %w", b.Store.path, what, err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list %s: %w", b.Store.path, what, err)
	}
	for rows.Next() {
		row := make([]string, len(columns))
		into := make([]any, len(columns))
		for i := range row {
			into[i] = &row[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, fmt.Errorf("callmeter store %s: list %s: %w", b.Store.path, what, err)
		}
		found = append(found, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("callmeter store %s: list %s: %w", b.Store.path, what, err)
	}
	return found, nil
}

// each runs one over the rows, Limit of them at most, in short writes, adding
// what it changed to count.
func (b *Backfiller) each(ctx context.Context, count *BackfillCount, rows [][]string,
	one func(*Tx, []string) (int64, error),
) error {
	todo := rows
	if b.Limit > 0 && len(todo) > b.Limit {
		todo = todo[:b.Limit]
	}
	count.Left = int64(len(rows) - len(todo))
	done, _, err := WriteBatches(ctx, b.Write, todo, func(tx *Tx, row []string) (int64, int64, error) {
		n, err := one(tx, row)
		return n, 0, err
	})
	count.Done += done
	if err != nil {
		return fmt.Errorf("backfill %s: %w", count.Kind, err)
	}
	return nil
}

// WriteBatches runs one over rows in short writes made by write, each
// backfillBatch rows at most and no row begun past ShortWrite (the first
// always is taken), and returns the two sums one reported over the writes that
// committed; it stops at the first write that fails.
func WriteBatches[T any](ctx context.Context,
	write func(context.Context, func(*Tx) error) error, rows []T,
	one func(*Tx, T) (changed, also int64, err error),
) (changed, also int64, err error) {
	for len(rows) > 0 {
		var n, m int64
		taken := 0
		if err := write(ctx, func(tx *Tx) error {
			started := clock.Real.Now()
			for _, row := range rows[:min(len(rows), backfillBatch)] {
				if taken > 0 && clock.Real.Now().Sub(started) >= ShortWrite {
					return nil
				}
				rowN, rowM, err := one(tx, row)
				if err != nil {
					return err
				}
				n, m = n+rowN, m+rowM
				taken++
			}
			return nil
		}); err != nil {
			return changed, also, err
		}
		changed, also = changed+n, also+m
		rows = rows[taken:]
	}
	return changed, also, nil
}

// Transcripts settles the quiet chats from their transcripts (RecoverScoped),
// those with a lost call included, and returns why each unread one was skipped.
// The limit counts the chats it changed, CouldNot the chats with a skipped read.
func (b *Backfiller) Transcripts(ctx context.Context) (BackfillCount, []error, error) {
	summary, err := b.Store.RecoverScoped(ctx, clock.Real.Now(), QuietAfter, RecoverScope{LostCalls: true, Chats: b.Limit})
	unread := map[string]bool{}
	for _, skipped := range summary.Skipped {
		var read *SkippedRead
		if errors.As(skipped, &read) {
			unread[read.Session] = true
		}
	}
	return BackfillCount{Kind: BackfillTranscript, Done: int64(summary.Sessions), Left: int64(summary.Left), CouldNot: int64(len(unread))}, summary.Skipped, err
}

// Interrupts sets is_interrupt on the stored calls the user rejected.
func (b *Backfiller) Interrupts(ctx context.Context) (BackfillCount, error) {
	count := BackfillCount{Kind: BackfillInterrupt}
	rows, err := b.keys(ctx, "rejected calls",
		"SELECT tool_use_id FROM calls WHERE error = ? AND is_interrupt IS NOT 1", OutcomeRejectedByUser)
	if err != nil {
		return count, err
	}
	return count, b.each(ctx, &count, rows, func(tx *Tx, row []string) (int64, error) {
		return tx.exec(ctx, "flag an interrupted call", "UPDATE calls SET is_interrupt = 1 WHERE tool_use_id = ?", row[0])
	})
}

// RunStops closes the runs without a stop of the chats that are over: a
// SessionEnd, or quiet past QuietAfter.
func (b *Backfiller) RunStops(ctx context.Context) (BackfillCount, error) {
	count := BackfillCount{Kind: BackfillRunStop}
	over := `agents.stopped IS NULL AND (EXISTS (SELECT 1 FROM events e WHERE e.session_id = agents.session_id AND e.event = 'SessionEnd')
		OR EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = agents.session_id AND s.last_ts < ?))`
	quiet := clock.Real.Now().Add(-QuietAfter).UnixMilli()
	rows, err := b.keys(ctx, "open runs", "SELECT agent_id FROM agents WHERE "+over+" AND "+runEnd+" IS NOT NULL", quiet)
	if err != nil {
		return count, err
	}
	untimed, err := b.keys(ctx, "open runs with no time", "SELECT agent_id FROM agents WHERE "+over+" AND "+runEnd+" IS NULL", quiet)
	if err != nil {
		return count, err
	}
	count.CouldNot = int64(len(untimed))
	return count, b.each(ctx, &count, rows, func(tx *Tx, row []string) (int64, error) {
		closed, err := tx.CloseRun(ctx, row[0])
		if closed {
			return 1, err
		}
		return 0, err
	})
}

// Accounts fills account_uuid only where every request of the config folder
// (seat_dir) that names an account names the same one. omp's are left alone: its
// home holds logins and API keys side by side, and its reader says which paid
// (internal/omp).
func (b *Backfiller) Accounts(ctx context.Context) (BackfillCount, error) {
	count := BackfillCount{Kind: BackfillAccount}
	const claudes = "NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = requests.session_id AND s.engine = '" + EngineOmp + "')"
	const one = `SELECT seat_dir, MIN(account_uuid) AS account FROM requests
		WHERE account_uuid IS NOT NULL AND seat_dir IS NOT NULL AND ` + claudes + ` GROUP BY seat_dir HAVING COUNT(DISTINCT account_uuid) = 1`
	rows, err := b.keys(ctx, "requests without an account",
		"SELECT request_id, one.account FROM requests JOIN ("+one+") one ON one.seat_dir = requests.seat_dir WHERE account_uuid IS NULL AND "+claudes)
	if err != nil {
		return count, err
	}
	var without int64
	if err := b.Store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests WHERE account_uuid IS NULL AND "+claudes).Scan(&without); err != nil {
		return count, fmt.Errorf("callmeter store %s: count requests without an account: %w", b.Store.path, err)
	}
	count.CouldNot = without - int64(len(rows))
	return count, b.each(ctx, &count, rows, func(tx *Tx, row []string) (int64, error) {
		return tx.exec(ctx, "set a request's account",
			"UPDATE requests SET account_uuid = ? WHERE request_id = ? AND account_uuid IS NULL", row[1], row[0])
	})
}

// Compactions infers the unrecorded ones of every loop (InferCompactions). The
// limit counts loops.
func (b *Backfiller) Compactions(ctx context.Context) (BackfillCount, error) {
	count := BackfillCount{Kind: BackfillCompaction}
	rows, err := b.keys(ctx, "loops with a halved context", `WITH loops AS (
			SELECT session_id, agent_id, request_id, ts, context_tokens,
				LAG(context_tokens) OVER w AS pre, LAG(ts) OVER w AS previous
			FROM requests WHERE session_id IS NOT NULL AND source IS NOT 'ledger' AND pending IS NOT 1
				AND context_tokens > 0 AND ts IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = requests.session_id AND s.engine = '`+EngineOmp+`')
			WINDOW w AS (PARTITION BY session_id, agent_id ORDER BY ts, request_id))
		SELECT DISTINCT session_id, COALESCE(agent_id, '') FROM loops WHERE context_tokens * 2 <= pre
			AND NOT EXISTS (SELECT 1 FROM compactions i WHERE i.entry_id = 'inferred:' || loops.request_id)
			AND NOT EXISTS (SELECT 1 FROM compactions c WHERE c.session_id = loops.session_id AND c.agent_id IS loops.agent_id
				AND c.source IS NOT 'inferred' AND c.ts > loops.previous AND c.ts <= loops.ts)`)
	if err != nil {
		return count, err
	}
	// each's Limit and Left count loops; Done counts the rows added.
	return count, b.each(ctx, &count, rows, func(tx *Tx, row []string) (int64, error) {
		return tx.InferCompactions(ctx, row[0], row[1], "", -1)
	})
}

// Ledger reads all of the cost ledger in dir that no report has read yet, and
// the transcripts it waits on (IngestLedgerScoped); "" is no ledger. The limit
// and the counts are ledger files.
func (b *Backfiller) Ledger(ctx context.Context, dir string) (BackfillCount, error) {
	count := BackfillCount{Kind: BackfillLedger}
	sum, err := b.Store.IngestLedgerScoped(ctx, dir, clock.Real.Now(), LedgerScope{Files: b.Limit, Write: b.Write})
	count.Done, count.Left, count.CouldNot = int64(sum.FilesRead), int64(sum.FilesLeft), int64(sum.FilesSkipped)
	if err != nil {
		return count, fmt.Errorf("backfill %s: %w", count.Kind, err)
	}
	return count, nil
}
