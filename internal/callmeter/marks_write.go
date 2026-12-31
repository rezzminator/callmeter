package callmeter

import (
	"context"
	"fmt"
)

// The writes of what a run says about a row beyond its payload's columns. Each
// does nothing over a store whose schema has not gained its column.

// stopSourceChatEnd marks a stop time a chat's end gave a sub-agent run that
// sent none: no run length is taken from it.
const stopSourceChatEnd = "chat_end"

func (t *Tx) exec(ctx context.Context, what, query string, args ...any) (int64, error) {
	result, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: %s: %w", t.path, what, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: %s: %w", t.path, what, err)
	}
	return n, nil
}

// DropChatEndStop forgets a stop a chat's end gave the run of agentID, ahead of
// the agent's own stop, whose time replaces it in either landing order.
func (t *Tx) DropChatEndStop(ctx context.Context, agentID string) error {
	if !t.complete {
		return nil
	}
	_, err := t.exec(ctx, "drop the chat-end stop of agent "+agentID,
		"UPDATE agents SET stopped = NULL, stop_source = NULL WHERE agent_id = ? AND stop_source = '"+stopSourceChatEnd+"'", agentID)
	return err
}

// SetAgentStop records the verdict of the message of the agent's latest stop.
func (t *Tx) SetAgentStop(ctx context.Context, agentID string, verdict *string) error {
	if !t.complete {
		return nil
	}
	_, err := t.exec(ctx, "set the verdict of agent "+agentID,
		"UPDATE agents SET verdict = ? WHERE agent_id = ?", verdict, agentID)
	return err
}

// runEnd is the SQL time a run without a stop ended: its last request's, else
// its last call's.
const runEnd = `COALESCE(
	(SELECT MAX(r.ts) FROM requests r WHERE r.session_id = agents.session_id AND r.agent_id = agents.agent_id),
	(SELECT MAX(c.ts) FROM calls c WHERE c.session_id = agents.session_id AND c.agent_id = agents.agent_id))`

// CloseRun gives the open run of agentID, its chat over, the time it ended; a
// run with no request and no call stays open.
func (t *Tx) CloseRun(ctx context.Context, agentID string) (bool, error) {
	if !t.complete {
		return false, nil
	}
	n, err := t.exec(ctx, "close the run of agent "+agentID,
		"UPDATE agents SET stopped = "+runEnd+", stop_source = '"+stopSourceChatEnd+
			"' WHERE agent_id = ? AND stopped IS NULL AND "+runEnd+" IS NOT NULL", agentID)
	return n > 0, err
}

// StampTurnOrigin gives the Stop turns of the prompt the origin its
// UserPromptSubmit event holds, whichever of the two landed first.
func (t *Tx) StampTurnOrigin(ctx context.Context, sessionID, promptID string) error {
	if !t.complete || sessionID == "" || promptID == "" {
		return nil
	}
	_, err := t.exec(ctx, "set the origin of the turns of session "+sessionID, `UPDATE turns SET origin =
		COALESCE((SELECT p.origin FROM events p WHERE p.session_id = ?1 AND p.prompt_id = ?2 AND `+
		SessionEventIs("p.event", "'UserPromptSubmit'")+` AND p.origin IS NOT NULL LIMIT 1), origin)
		WHERE event_id IN (SELECT e.event_id FROM events e WHERE e.session_id = ?1 AND e.prompt_id = ?2 AND `+
		SessionEventIs("e.event", "'Stop'")+`)`,
		sessionID, promptID)
	return err
}

// loopSQL opens a statement over the requests of one loop (?1 the session, ?2
// the agent), each with its predecessor's context (pre) and time (previous).
const loopSQL = `WITH loop AS (
		SELECT request_id, ts, context_tokens, LAG(context_tokens) OVER w AS pre, LAG(ts) OVER w AS previous
		FROM requests WHERE session_id = ?1 AND agent_id IS ?2 AND source IS NOT 'ledger' AND pending IS NOT 1
			AND context_tokens > 0 AND ts IS NOT NULL
		WINDOW w AS (ORDER BY ts, request_id))
	`

// recordedBetween holds for a loop row with a recorded compaction since its
// predecessor.
const recordedBetween = `EXISTS (SELECT 1 FROM compactions c WHERE c.session_id = ?1 AND c.agent_id IS ?2
		AND c.source IS NOT 'inferred' AND c.ts > loop.previous AND c.ts <= loop.ts)`

// dropSupersededSQL removes the inferred rows of one loop that no longer stand:
// the compaction's own record landed, or a request settled since took the
// halving away.
const dropSupersededSQL = loopSQL + `DELETE FROM compactions WHERE session_id = ?1 AND agent_id IS ?2 AND source = 'inferred'
		AND entry_id IN (SELECT 'inferred:' || request_id FROM loop
			WHERE pre IS NOT NULL AND (context_tokens * 2 > pre OR ` + recordedBetween + `))`

// inferCompactionsSQL selects the requests of one loop whose context is half its
// predecessor's or less with no compaction recorded between the two. An omp chat
// records every one, and its context falls without one where the person cleared
// it, so none is inferred there.
const inferCompactionsSQL = loopSQL + `INSERT OR IGNORE INTO compactions (entry_id, session_id, agent_id, ts, pre_tokens, post_tokens, source, seat_dir)
	SELECT 'inferred:' || request_id, ?1, ?2, ts, pre, context_tokens, 'inferred', ?3 FROM loop
	WHERE context_tokens * 2 <= pre AND NOT ` + recordedBetween + `
		AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = ?1 AND s.engine = '` + EngineOmp + `')
	LIMIT ?4`

func (t *Tx) dropSupersededCompactions(ctx context.Context, sessionID, agentID string) error {
	_, err := t.exec(ctx, "drop the superseded inferred compactions of session "+sessionID,
		dropSupersededSQL, sessionID, nullable(agentID))
	return err
}

// InferCompactions adds a compactions row, source `inferred`, for each
// unrecorded halving of the context in one loop (agentID "" is the main chat),
// at most limit of them (-1 for all), drops those that no longer stand, and
// returns how many it added.
func (t *Tx) InferCompactions(ctx context.Context, sessionID, agentID, seatDir string, limit int) (int64, error) {
	if !t.complete || sessionID == "" {
		return 0, nil
	}
	if err := t.dropSupersededCompactions(ctx, sessionID, agentID); err != nil {
		return 0, err
	}
	return t.exec(ctx, "infer the compactions of session "+sessionID, inferCompactionsSQL,
		sessionID, nullable(agentID), nullable(seatDir), limit)
}
