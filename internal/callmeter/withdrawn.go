package callmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// A prompt typed over a running turn fires its UserPromptSubmit hook at once,
// before Claude Code queues it; the user may pull it back into the prompt bar
// (a `queue-operation` `popAll` record of the same words) before it is
// delivered. Nothing tells a hook so, and the transcript is the only witness:
// the store holds a prompt row for a prompt the model never saw.

// withdrawnTail is the transcript tail ReadWithdrawnPrompts reads: a withdrawal
// is read at the hook that follows it (Stop, the next prompt, SessionEnd).
// shortcut: a withdrawal further back than this stays stored; widen the window
// when a turn can outlast 8 MiB of transcript.
const withdrawnTail = 8 << 20

// withdrawnSkew is how long before its enqueue record a prompt's hook row may
// be stamped: the hook runs, then Claude Code writes the record.
const withdrawnSkew = 5 * time.Second

// WithdrawnPrompt is one queued prompt the user pulled back, known by its
// UTF-8 byte length (the store never keeps prompt text) and the time span in
// which its hook row was written.
type WithdrawnPrompt struct {
	Bytes     int64
	EnqueueTS int64 // Unix ms of the enqueue record
	PopTS     int64 // Unix ms of the popAll record
}

type queueRecord struct {
	Type      string  `json:"type"`
	Operation string  `json:"operation"`
	Timestamp string  `json:"timestamp"`
	Content   *string `json:"content"`
}

// ReadWithdrawnPrompts reads the queue records of the transcript tail at path
// and returns each prompt a popAll took back, in order: a popAll of words whose
// enqueue it follows and no `remove` of the same words came between. A line
// that does not decode is skipped; a file that cannot be read is an error.
func ReadWithdrawnPrompts(path string) (withdrawn []WithdrawnPrompt, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read transcript: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close transcript %s: %w", path, closeErr)
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat transcript %s: %w", path, err)
	}
	start := max(0, info.Size()-withdrawnTail)
	queued := map[string]int64{} // words -> the latest enqueue's ts
	_, err = readLines(io.NewSectionReader(file, start, info.Size()-start), path, start, start > 0, func(raw []byte) error {
		if !bytes.Contains(raw, []byte(`"queue-operation"`)) {
			return nil
		}
		var record queueRecord
		if json.Unmarshal(raw, &record) != nil || record.Type != "queue-operation" || record.Content == nil {
			return nil // a dequeue carries no words; a partial line is a writer mid-append
		}
		at, parseErr := time.Parse(time.RFC3339, record.Timestamp)
		if parseErr != nil {
			return nil
		}
		switch record.Operation {
		case "enqueue":
			queued[*record.Content] = at.UnixMilli()
		case "remove":
			delete(queued, *record.Content)
		case "popAll":
			if enqueued, ok := queued[*record.Content]; ok {
				withdrawn = append(withdrawn, WithdrawnPrompt{Bytes: int64(len(*record.Content)), EnqueueTS: enqueued, PopTS: at.UnixMilli()})
				delete(queued, *record.Content)
			}
		}
		return nil
	})
	return withdrawn, err
}

// DropWithdrawnPrompts deletes the session's main-chat UserPromptSubmit row of
// each withdrawn prompt: the latest row of its byte length stamped from just
// before its enqueue to its popAll. The prompt then neither counts as
// delivered nor ends a wait, as if it had never been submitted; a re-sent copy
// is stamped after the popAll and stays. A second call finds nothing.
func (t *Tx) DropWithdrawnPrompts(ctx context.Context, sessionID string, withdrawn []WithdrawnPrompt) error {
	const statement = `DELETE FROM events WHERE event_id = (SELECT event_id FROM events WHERE session_id = ?1 AND ` +
		`+event = 'UserPromptSubmit' AND COALESCE(agent_id, '') = '' AND prompt_bytes = ?2 AND ts >= ?3 AND ts <= ?4 ` +
		`ORDER BY ts DESC, event_id DESC LIMIT 1)`
	for _, w := range withdrawn {
		if _, err := t.tx.ExecContext(ctx, statement, sessionID, w.Bytes, w.EnqueueTS-withdrawnSkew.Milliseconds(), w.PopTS); err != nil {
			return fmt.Errorf("drop withdrawn prompt of %d bytes: %w", w.Bytes, err)
		}
	}
	return nil
}
