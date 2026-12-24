package report

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// UnknownID is an id the store holds no chat, agent, call or request of.
type UnknownID struct{ ID string }

func (e *UnknownID) Error() string { return "no chat, agent, call or request has the id " + e.ID }

// AmbiguousID is a prefix more than one id starts with.
type AmbiguousID struct {
	ID      string
	Matches []string // "{kind} {id}", the first few
}

func (e *AmbiguousID) Error() string {
	return fmt.Sprintf("%s starts more than one id: %s", e.ID, strings.Join(e.Matches, ", "))
}

const (
	kindChat    = "chat"
	kindAgent   = "agent"
	kindCall    = "call"
	kindRequest = "request"
)

// idColumns are where each kind of id is looked up, each column indexed or in a
// small table.
var idColumns = []struct{ kind, table, column string }{
	{kindChat, "sessions", "session_id"}, {kindChat, "calls", "session_id"}, {kindChat, "events", "session_id"}, {kindChat, "faults", "session_id"},
	{kindAgent, "agents", "agent_id"}, {kindAgent, "events", "agent_id"}, {kindAgent, "faults", "agent_id"},
	{kindCall, "calls", "tool_use_id"}, {kindCall, "faults", "tool_use_id"},
	{kindRequest, "requests", "request_id"},
}

type tracedID struct{ kind, id string }

// resolveID is the one id given names: itself when the store holds it, else the
// only id it starts.
func resolveID(ctx context.Context, store *callmeter.Store, given string) (tracedID, error) {
	var exact, prefixed []tracedID
	for _, at := range idColumns {
		err := query(ctx, store, "ids of "+at.table, "SELECT DISTINCT "+at.column+" FROM "+at.table+
			" WHERE "+at.column+" >= ?1 AND "+at.column+" < ?2 ORDER BY "+at.column+" LIMIT 4",
			[]any{given, given + "\U0010FFFF"}, func(r rowSource) error {
				found := tracedID{kind: at.kind}
				if err := r.Scan(&found.id); err != nil {
					return err
				}
				if found.id == given {
					exact = append(exact, found)
				} else if !slices.Contains(prefixed, found) {
					prefixed = append(prefixed, found)
				}
				return nil
			})
		if err != nil {
			return tracedID{}, err
		}
	}
	switch {
	case len(exact) > 0:
		return exact[0], nil
	case len(prefixed) == 1:
		return prefixed[0], nil
	case len(prefixed) == 0:
		return tracedID{}, &UnknownID{ID: given}
	}
	matches := make([]string, 0, len(prefixed))
	for _, m := range prefixed {
		matches = append(matches, m.kind+" "+m.id)
	}
	return tracedID{}, &AmbiguousID{ID: given, Matches: matches}
}

type traced struct {
	ts                               int64
	source, what, agent, id, details string
}

// traceRows is one query of a trace: its rows are (ts, what, agent, id,
// details) and hold ids, sizes, labels and outcomes, never a command's text, a
// path, an error's text or a message.
type traceRows struct {
	source, query string
	args          []any
}

// outcomeLabels are the calls.error values a trace prints: the fixed labels,
// never a stored error's own text.
var outcomeLabels = []any{
	callmeter.OutcomeDeniedByHook, callmeter.OutcomeDeniedByPermission, callmeter.OutcomeRejectedByUser,
	callmeter.OutcomeRefused, callmeter.OutcomeAgentLimit, callmeter.OutcomeMCPError,
}

// field is the SQL of " name=value", nothing for a NULL value.
func field(name, column string) string { return "|| COALESCE(' " + name + "=' || " + column + ", '') " }

// traceQueries are the queries of one id; where gives the condition and its
// arguments for a table.
func traceQueries(id tracedID, session string) []traceRows {
	var out []traceRows
	add := func(source, sel, table, condition string, args ...any) {
		out = append(out, traceRows{source, "SELECT " + sel + " FROM " + table + " WHERE " + condition, args})
	}
	// of is the condition of one party's rows in a table keyed by chat and agent.
	of := func() (string, []any) {
		switch {
		case id.kind == kindChat:
			return "session_id = ?", []any{id.id}
		case session != "":
			return "session_id = ? AND agent_id = ?", []any{session, id.id}
		}
		return "agent_id = ?", []any{id.id}
	}
	labels := make([]any, 0, len(outcomeLabels))
	labels = append(labels, outcomeLabels...)
	callSelect := "COALESCE(ts, 0), 'call', agent_id, tool_use_id, 'tool=' || COALESCE(tool, '?') " +
		"|| CASE failed WHEN 1 THEN ' failed' WHEN 0 THEN ' ok' ELSE ' no-outcome' END " +
		"|| CASE is_interrupt WHEN 1 THEN ' interrupted' ELSE '' END " +
		"|| CASE WHEN error IN (?" + strings.Repeat(", ?", len(outcomeLabels)-1) + ") THEN ' (' || error || ')' ELSE '' END " +
		field("ms", "duration_ms") + field("bytes", "bytes_delivered") + field("lines_added", "lines_added") +
		field("lines_removed", "lines_removed") + field("request", "request_id")
	requestSelect := "COALESCE(ts, 0), 'request', agent_id, request_id, " +
		"CASE WHEN unknowable = 1 THEN 'unknowable' WHEN pending = 1 THEN 'pending' ELSE 'settled' END " +
		field("model", "model") + field("stop", "stop_reason") + field("input", "input_tokens") + field("cache_read", "cache_read_tokens") +
		field("cache_write", "cache_creation_tokens") + field("output", "output_tokens") + field("cost_usd_micros", "cost_usd_micros")
	agentStart := "COALESCE(started, 0), 'agent-start', agent_id, agent_id, 'agent' " + field("type", "agent_type") +
		field("model", "model") + field("parent_call", "parent_tool_use_id")
	agentStop := "stopped, 'agent-stop', agent_id, agent_id, 'agent' " + field("verdict", "verdict") + field("stop_source", "stop_source") +
		field("tokens", "total_tokens") + field("tool_uses", "tool_uses")
	eventSelect := "COALESCE(ts, 0), event, agent_id, '', 'event' " + field("source", "source") +
		field("reason", "CASE WHEN event = 'SessionEnd' THEN reason END") + field("error_type", "error_type") +
		field("tool", "tool_name") + field("trigger", "trigger") + field("prompt_bytes", "prompt_bytes")
	faultSelect := "COALESCE(ts, 0), 'fault', agent_id, tool_use_id, 'stage=' || COALESCE(stage, '?') " +
		field("op", "op") + field("outcome", "outcome") + field("cause", "cause")
	calls := func(condition string, args ...any) {
		add("row", callSelect, "calls", condition, append(append([]any{}, labels...), args...)...)
	}
	agents := func(condition string, args ...any) {
		add("row", agentStart, "agents", condition, args...)
		add("row", agentStop, "agents", "stopped IS NOT NULL AND "+condition, args...)
	}
	switch id.kind {
	case kindCall:
		calls("tool_use_id = ?", id.id)
		add("row", requestSelect, "requests", "request_id = (SELECT request_id FROM calls WHERE tool_use_id = ?)", id.id)
		agents("parent_tool_use_id = ?", id.id)
		add("fault", faultSelect, "faults", "tool_use_id = ?", id.id)
	case kindRequest:
		add("row", requestSelect, "requests", "request_id = ?", id.id)
		calls("request_id = ?", id.id)
	default:
		where, args := of()
		if id.kind == kindChat {
			add("row", "COALESCE(first_ts, 0), 'chat-first-seen', NULL, session_id, 'chat' "+field("model", "model")+field("start", "start_source"),
				"sessions", where, args...)
			add("row", "COALESCE(last_ts, 0), 'chat-last-seen', NULL, session_id, 'chat' "+field("end", "end_reason"), "sessions", where, args...)
			agents(where, args...)
			add("fault", faultSelect, "faults", where, args...)
		} else {
			agents("agent_id = ?", id.id)
			add("fault", faultSelect, "faults", "agent_id = ?", id.id)
		}
		calls(where, args...)
		add("row", requestSelect, "requests", where, args...)
		if id.kind == kindChat {
			add("row", eventSelect, "events", where, args...)
		} else {
			add("row", eventSelect, "events", "agent_id = ?", id.id)
		}
		add("row", "COALESCE(ts, 0), event, agent_id, '', 'turn' "+field("last_message_bytes", "last_assistant_message_bytes"), "turns", where, args...)
		add("row", "COALESCE(ts, 0), 'compaction', agent_id, '', 'compaction' "+field("trigger", "trigger")+field("pre_tokens", "pre_tokens")+
			field("post_tokens", "post_tokens"), "compactions", where, args...)
	}
	return out
}

// Trace is one id's whole path: the chat, agent, call or request given names,
// or the only one it starts, as its stored rows, its faults and its rows of the
// plugin log under logs (empty: logging is off), in time order.
func Trace(ctx context.Context, store *callmeter.Store, logs, given string) (*Table, error) {
	id, err := resolveID(ctx, store, given)
	if err != nil {
		return nil, err
	}
	session := ""
	if id.kind == kindAgent {
		var found sql.NullString
		if err := store.DB().QueryRowContext(ctx, `SELECT COALESCE((SELECT session_id FROM agents WHERE agent_id = ?1),
			(SELECT session_id FROM events WHERE agent_id = ?1 LIMIT 1))`, id.id).Scan(&found); err != nil {
			return nil, fmt.Errorf("callmeter trace: the chat of agent %s: %w", id.id, err)
		}
		session = found.String
	}
	var all []traced
	for _, q := range traceQueries(id, session) {
		err := query(ctx, store, "trace "+id.kind, q.query, q.args, func(r rowSource) error {
			e := traced{source: q.source}
			var agent, row sql.NullString
			if err := r.Scan(&e.ts, &e.what, &agent, &row, &e.details); err != nil {
				return err
			}
			e.agent, e.id = agent.String, row.String
			all = append(all, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	t := &Table{
		Title:  "callmeter trace · " + id.kind + " " + id.id,
		Header: []string{"TIME (UTC)", "SOURCE", "WHAT", "AGENT", "ID", "DETAILS"},
		Empty:  "callmeter: nothing is stored under this id",
	}
	if session != "" {
		t.Title += " · chat " + session
	}
	all = append(all, traceLogs(t, logs, id)...)
	slices.SortStableFunc(all, func(a, b traced) int { return int(min(max(a.ts-b.ts, -1), 1)) })
	for _, e := range all {
		when := "-"
		if e.ts > 0 {
			when = time.UnixMilli(e.ts).UTC().Format("2006-01-02 15:04:05.000")
		}
		t.Rows = append(t.Rows, []string{when, e.source, e.what, textCell(&e.agent), textCell(&e.id), e.details})
	}
	return t, nil
}

// traceLogs are the plugin log's rows of id, naming in t's notes what could not
// be read. A row's message and error stay in the log.
func traceLogs(t *Table, logs string, id tracedID) []traced {
	key := map[string]pluginlog.Field{kindAgent: pluginlog.FieldAgent, kindCall: pluginlog.FieldCall}[id.kind]
	if logs == "" || (key == "" && id.kind != kindChat) {
		t.Notes = append(t.Notes, "the plugin log was not read: it is off, or names no "+id.kind)
		return nil
	}
	rows, unread, err := pluginlog.Read(logs, id.id)
	if err != nil {
		t.Notes = append(t.Notes, "the plugin log could not all be read: rows of it may be missing")
	}
	if unread > 0 {
		t.Notes = append(t.Notes, fmt.Sprintf("%d lines of the plugin log naming this id did not decode", unread))
	}
	var out []traced
	for _, row := range rows {
		if id.kind == kindChat && row.Session != id.id {
			continue
		}
		if key != "" && row.Detail[key] != id.id {
			continue
		}
		e := traced{source: "log", what: row.Event, details: row.Level}
		if at, err := time.Parse(time.RFC3339Nano, row.TS); err == nil {
			e.ts = at.UnixMilli()
		}
		e.agent, _ = row.Detail[pluginlog.FieldAgent].(string)
		e.id, _ = row.Detail[pluginlog.FieldCall].(string)
		for _, name := range []pluginlog.Field{pluginlog.FieldOp, pluginlog.FieldOutcome, pluginlog.FieldCause, pluginlog.FieldDurMS} {
			if value, ok := row.Detail[name]; ok {
				e.details += fmt.Sprintf(" %s=%v", name, value)
			}
		}
		out = append(out, e)
	}
	return out
}
