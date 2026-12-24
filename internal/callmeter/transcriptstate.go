package callmeter

import (
	"context"
	"fmt"
)

// The states of a chat's main transcript, sessions.transcript_state: a lasting
// condition is one state with its count and times, never a fault per hook.
const (
	TranscriptStateRead       = "read"
	TranscriptStateAbsent     = "absent"     // no file: the chat keeps none
	TranscriptStatePartial    = "partial"    // read, lines of it skipped (LinesSkipped)
	TranscriptStateUnreadable = "unreadable" // there, and not read
)

// ObserveTranscript records that a run found the main transcript of sessionID
// in state at ts: the count and the first and last time are of the state the
// chat is in. A transcript that is there again gives the requests called
// unknowable back to the readers of pending ones. Another state seen before the
// stored one was last seen changes nothing: a slower run commits late.
func (t *Tx) ObserveTranscript(ctx context.Context, sessionID, state string, ts int64) error {
	if !t.complete || state == "" {
		return nil
	}
	if state != TranscriptStateAbsent {
		if _, err := t.tx.ExecContext(ctx, `UPDATE requests SET unknowable = NULL WHERE session_id = ?1 AND unknowable = 1
			AND EXISTS (SELECT 1 FROM sessions WHERE session_id = ?1 AND transcript_state = ?2)`, sessionID, TranscriptStateAbsent); err != nil {
			return fmt.Errorf("callmeter store %s: reopen the requests of session %q: %w", t.path, sessionID, err)
		}
	}
	if _, err := t.tx.ExecContext(ctx, `UPDATE sessions SET transcript_state = ?2,
			transcript_state_count = CASE WHEN transcript_state = ?2 THEN transcript_state_count + 1 ELSE 1 END,
			transcript_state_first_ts = CASE WHEN transcript_state = ?2 THEN min(transcript_state_first_ts, ?3) ELSE ?3 END,
			transcript_state_last_ts = CASE WHEN transcript_state = ?2 THEN max(transcript_state_last_ts, ?3) ELSE ?3 END
		WHERE session_id = ?1 AND (transcript_state IS ?2 OR COALESCE(transcript_state_last_ts, 0) <= ?3)`,
		sessionID, state, ts); err != nil {
		return fmt.Errorf("callmeter store %s: record the transcript state of session %q: %w", t.path, sessionID, err)
	}
	return nil
}

// MarkUnknowable says of the pending requests of an ended chat whose transcript
// is absent that their tokens can never be known, and returns how many. over is
// the caller's own word that the chat is over; else its SessionEnd tells.
func (t *Tx) MarkUnknowable(ctx context.Context, sessionID string, over bool) (int64, error) {
	if !t.complete {
		return 0, nil
	}
	result, err := t.tx.ExecContext(ctx, `UPDATE requests SET unknowable = 1 WHERE session_id = ?1 AND pending = 1 AND unknowable IS NULL
		AND EXISTS (SELECT 1 FROM sessions WHERE session_id = ?1 AND transcript_state = ?2 AND (?3 OR end_reason IS NOT NULL))`,
		sessionID, TranscriptStateAbsent, over)
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: mark the requests of session %q unknowable: %w", t.path, sessionID, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: count the unknowable requests of session %q: %w", t.path, sessionID, err)
	}
	return n, nil
}
