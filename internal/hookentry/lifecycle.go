package hookentry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// eventStop is the main chat's turn end.
const eventStop = "Stop"

// lifecycleEvents are the registered events that are neither a tool call nor
// a turn edge: each run writes one events row.
var lifecycleEvents = map[string]bool{
	callmeter.EventSessionStart: true,
	callmeter.EventSessionEnd:   true,
	"Setup":                     true,
	"UserPromptSubmit":          true,
	"UserPromptExpansion":       true,
	"InstructionsLoaded":        true,
	"PreCompact":                true,
	"PostCompact":               true,
	"StopFailure":               true,
	"PermissionRequest":         true,
	"PermissionDenied":          true,
	"Notification":              true,
	"TaskCreated":               true,
	"TaskCompleted":             true,
}

// detailCommon are the keys every payload carries or that have a column on
// every events row: never repeated in detail.
var detailCommon = []string{
	"session_id", "transcript_path", "cwd", "hook_event_name", "prompt_id",
	"agent_id", "agent_type", "permission_mode", "effort",
}

// detailNamed are, per event, the keys stored in a named column of the
// events or turns row: the rest of the payload goes to detail.
var detailNamed = map[string][]string{
	callmeter.EventSessionStart: {"source", "model"},
	callmeter.EventSessionEnd:   {"reason"},
	"Setup":                     {"trigger"},
	"PreCompact":                {"trigger"},
	"PostCompact":               {"trigger"},
	"StopFailure":               {"error"},
	"InstructionsLoaded":        {"load_reason", "memory_type", "file_path"},
	"PermissionRequest":         {"tool_name"},
	"PermissionDenied":          {"tool_name"},
	"UserPromptSubmit":          {"prompt"},
	"UserPromptExpansion":       {"command_name", "prompt"},
	"TaskCreated":               {"task_id"},
	"TaskCompleted":             {"task_id"},
	eventStop:                   {"background_tasks", "session_crons", "last_assistant_message", "stop_hook_active"},
	callmeter.EventSubagentStop: {"background_tasks", "session_crons", "last_assistant_message", "stop_hook_active"},
}

// taskNotification opens the prompt Claude Code submits when a background
// task reports back.
const taskNotification = "<task-notification>"

// eventOf is this run's events row: the common columns, the named ones its
// event carries, and every other payload key in sanitized detail.
func (run *callmeterRun) eventOf() *callmeter.Event {
	p := run.payload
	e := &callmeter.Event{
		EventID:        run.eventID,
		Event:          p.HookEventName,
		TS:             run.now,
		SessionID:      callmeter.Ptr(p.SessionID),
		AgentID:        presentString(p.AgentID),
		AgentType:      presentString(p.AgentType),
		PromptID:       presentString(p.PromptID),
		Effort:         run.effort,
		PermissionMode: presentString(p.PermissionMode),
		SeatDir:        run.seat.dir,
	}
	switch p.HookEventName {
	case callmeter.EventSessionStart:
		e.Source, e.Model = presentString(p.Source), presentString(p.Model)
	case callmeter.EventSessionEnd:
		e.Reason = presentString(p.Reason)
	case "Setup", "PreCompact", "PostCompact":
		e.Trigger = presentString(p.Trigger)
	case "StopFailure":
		if p.Error != nil {
			e.ErrorType = presentString(*p.Error)
		}
	case "InstructionsLoaded":
		e.LoadReason, e.MemoryType, e.FilePath = presentString(p.LoadReason), presentString(p.MemoryType), presentString(p.FilePath)
	case "PermissionRequest", "PermissionDenied":
		e.ToolName = presentString(p.ToolName)
	case "UserPromptSubmit":
		if run.fed != nil {
			e.PromptBytes, e.Origin = run.fed.PromptBytes, run.fed.Origin
			break
		}
		e.PromptBytes = run.stringBytes("prompt", p.Prompt)
		var prompt string
		if json.Unmarshal(p.Prompt, &prompt) == nil {
			e.Origin = callmeter.PromptOrigin(prompt, callmeter.Attended(run.getenv("CLAUDE_CODE_ENTRYPOINT")))
		}
	case "UserPromptExpansion":
		e.CommandName, e.PromptBytes = presentString(p.CommandName), run.stringBytes("prompt", p.Prompt)
		if run.fed != nil {
			e.PromptBytes = run.fed.PromptBytes
		}
	case "TaskCreated", "TaskCompleted":
		e.TaskID = presentString(p.TaskID)
	}
	omit := map[string]bool{}
	for _, key := range append(append([]string{}, detailCommon...), detailNamed[p.HookEventName]...) {
		omit[key] = true
	}
	detail, err := callmeter.SanitizeDetail(run.raw, omit)
	if err != nil {
		run.fault(callmeter.StagePayload, p.ToolUseID, fmt.Errorf("%s detail: %w", p.HookEventName, err))
		return e
	}
	if p.HookEventName == "UserPromptSubmit" && run.promptIsTaskNotification() {
		detail = withTrue(detail, "task_notification")
	}
	e.Detail = &detail
	return e
}

// promptIsTaskNotification reports whether the payload's prompt is a
// background task reporting back, read without keeping the text.
func (run *callmeterRun) promptIsTaskNotification() bool {
	var prompt string
	if json.Unmarshal(run.payload.Prompt, &prompt) != nil {
		return false
	}
	return strings.HasPrefix(prompt, taskNotification)
}

// withTrue adds `"key": true` at the end of the JSON object detail.
func withTrue(detail callmeter.Sanitized, key string) callmeter.Sanitized {
	encoded, _ := json.Marshal(key) // a Go string always encodes
	body := strings.TrimSuffix(string(detail), "}")
	if body != "{" {
		body += ","
	}
	return callmeter.Sanitized(body + string(encoded) + ":true}")
}

// turnOf is this run's turns row: a Stop or SubagentStop. The message text
// is only measured; the task and cron lists are sanitized.
func (run *callmeterRun) turnOf() *callmeter.Turn {
	p := run.payload
	turn := &callmeter.Turn{
		EventID:                   run.eventID,
		Event:                     p.HookEventName,
		SessionID:                 callmeter.Ptr(p.SessionID),
		AgentID:                   presentString(p.AgentID),
		AgentType:                 presentString(p.AgentType),
		PromptID:                  presentString(p.PromptID),
		TS:                        run.now,
		Effort:                    run.effort,
		PermissionMode:            presentString(p.PermissionMode),
		LastAssistantMessageBytes: run.stringBytes("last_assistant_message", p.LastAssistantMessage),
		StopHookActive:            p.StopHookActive,
		SeatDir:                   run.seat.dir,
	}
	turn.BackgroundTasks = run.sanitizedList("background_tasks", p.BackgroundTasks)
	turn.SessionCrons = run.sanitizedList("session_crons", p.SessionCrons)
	return turn
}

// recoverTurnEnd is SessionEnd's recovery of a lost turn-end hook: Claude
// Code cancels the hooks still running as a headless process exits, the sync
// StopFailure hook within milliseconds, sometimes before its first
// instruction, and the async Stop hook mid-run (a `Stop: terminated by
// SIGTERM` fault), so the turn's row never lands. When SessionEnd runs, the
// main transcript shows by then how the turn ended: the `<synthetic>` API-error
// entry a failed turn left, or the answer that ended it. Claude Code may end a
// session without running SessionEnd at all; report-time recovery rebuilds the
// turn end of that session once it is quiet (callmeter.RecoverQuiet). When the
// transcript shows a turn end and the session has no main-chat StopFailure or
// Stop since its latest prompt,
// that turn end is written from the entry (RecoverTurnEnd), its detail saying
// so. The hook's own run drops it when it lands later (DropRecoveredTurnEnd). A
// transcript that is not there, or not a regular file, is not a fault, as at
// sweepRequests.
func (run *callmeterRun) recoverTurnEnd() {
	p := run.payload
	if p.TranscriptPath == "" || run.overBudget() {
		return
	}
	if info, err := os.Stat(p.TranscriptPath); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return // as sweepRequests: no file to read is no fault
	}
	end, err := callmeter.TranscriptTurnEnd(p.TranscriptPath)
	run.transcriptRead("", "", err, nil)
	if err != nil && !callmeter.LinesSkipped(err) {
		return
	}
	if end.Event == "" {
		return
	}
	if end.TS == 0 {
		end.TS = run.now
	}
	e := callmeter.Event{Event: end.Event, SessionID: callmeter.Ptr(p.SessionID), TS: end.TS,
		ErrorType: presentString(end.ErrorType), SeatDir: run.seat.dir}
	run.write("", func(tx *callmeter.Tx) error {
		// The session touch is the transaction's first statement (runRows).
		if err := tx.TouchSession(run.ctx, run.sessionOf()); err != nil {
			return err
		}
		_, err := tx.RecoverTurnEnd(run.ctx, e)
		return err
	})
}

// readWithdrawn reads the prompts the user queued over a running turn and then
// pulled back: their UserPromptSubmit rows were written when they were typed,
// before the queue held them, and the transcript is the only record that they
// never reached the model. Each hook that settles or starts a turn drops them
// (callmeter.DropWithdrawnPrompts, in the run's first write). A transcript that
// is not there is no fault, as at recoverTurnEnd.
func (run *callmeterRun) readWithdrawn() {
	path := run.payload.TranscriptPath
	if path == "" {
		return
	}
	if info, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return
	}
	withdrawn, err := callmeter.ReadWithdrawnPrompts(path)
	if err != nil {
		run.fault(callmeter.StageTranscript, "", err)
		return
	}
	run.withdrawn = withdrawn
}

// sanitizedList is a payload list as stored; absent or null is NULL, and one
// that does not sanitize is a payload fault and NULL.
func (run *callmeterRun) sanitizedList(name string, raw json.RawMessage) *callmeter.Sanitized {
	if absent(raw) {
		return nil
	}
	list, err := callmeter.SanitizeDetail(raw, nil)
	if err != nil {
		run.fault(callmeter.StagePayload, "", fmt.Errorf("%s %s: %w", run.payload.HookEventName, name, err))
		return nil
	}
	return &list
}

// stringBytes is the UTF-8 byte length of a payload string; absent or null is
// NULL, and a value that is not a string is a payload fault and NULL.
func (run *callmeterRun) stringBytes(name string, raw json.RawMessage) *int64 {
	if absent(raw) {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		run.fault(callmeter.StagePayload, "", fmt.Errorf("%s %s is not a string: %w", run.payload.HookEventName, name, err))
		return nil
	}
	return callmeter.Ptr(int64(len(s)))
}

func absent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// effortOf keeps payload effort; events that never carry it may use the
// process's CLAUDE_EFFORT when their session model supports effort.
func effortOf(raw json.RawMessage, event string, getenv paths.Getenv, modelOf func() (string, error)) *string {
	var effort struct {
		Level string `json:"level"`
	}
	if !absent(raw) && json.Unmarshal(raw, &effort) == nil && effort.Level != "" {
		return &effort.Level
	}
	switch event {
	case "PreToolUse", "PostToolUse", "PostToolUseFailure", "PostToolBatch", eventStop, callmeter.EventSubagentStop, callmeter.EventStopFailure:
		return nil
	}
	fallback := presentString(getenv("CLAUDE_EFFORT"))
	if fallback == nil {
		return nil
	}
	model, err := modelOf()
	if err != nil || model == "" || strings.Contains(model, "haiku") {
		return nil
	}
	return fallback
}

// runRows writes the rows this run owns beside its event's own: the session
// touched first, the events and turns rows under one occurrence id, the
// agent's turns rebuilt from its events, and the session refreshed. The
// session touch is the transaction's first statement: store transactions are
// deferred, so a read before the first write fails SQLITE_BUSY under
// concurrent hooks, and the occurrence is claimed after it. The run's event
// and turn share the id ClaimOccurrence resolves for their payload's hash at
// the run's clock, so the same bytes a second apart are one occurrence and
// seconds apart two, each under an id its deliveries' ts fix whatever order
// they land in. Every write is idempotent, so each of the run's transactions
// carries them and the first to commit lands them.
func (run *callmeterRun) runRows(tx *callmeter.Tx) error {
	if err := tx.TouchSession(run.ctx, run.sessionOf()); err != nil {
		return err
	}
	if run.transcript != run.stored {
		if err := tx.ObserveTranscript(run.ctx, run.payload.SessionID, run.transcript, run.now); err != nil {
			return err
		}
	}
	if run.endsTurn {
		// This hook's own turn end, written in the same transaction, replaces
		// the one SessionEnd or a quiet-session recovery rebuilt from the
		// transcript when this hook was thought lost (recoverTurnEnd).
		if err := tx.DropRecoveredTurnEnd(run.ctx, run.payload.SessionID, run.now, run.payload.PromptID); err != nil {
			return err
		}
	}
	if run.event != nil || run.turn != nil {
		id, err := tx.ClaimOccurrence(run.ctx, run.eventID, run.now)
		if err != nil {
			return err
		}
		if run.event != nil {
			run.event.EventID = id
		}
		if run.turn != nil {
			run.turn.EventID = id
		}
	}
	if run.event != nil {
		if _, err := tx.InsertEvent(run.ctx, *run.event); err != nil {
			return err
		}
	}
	if run.turn != nil {
		if _, err := tx.InsertTurn(run.ctx, *run.turn); err != nil {
			return err
		}
	}
	// The turn and its prompt's event land in either order.
	if run.turn != nil || (run.event != nil && run.event.Event == "UserPromptSubmit") {
		if err := tx.StampTurnOrigin(run.ctx, run.payload.SessionID, run.payload.PromptID); err != nil {
			return err
		}
	}
	if run.agentTurns {
		if run.payload.HookEventName == callmeter.EventSubagentStop {
			// This hook's own SubagentStop replaces the one a quiet-session
			// recovery rebuilt from the agent's transcript when this hook's
			// event was thought lost (callmeter.RecoverAgentStop).
			if err := tx.DropRecoveredAgentStop(run.ctx, run.payload.AgentID, run.now); err != nil {
				return err
			}
		}
		if err := tx.RebuildAgentTurns(run.ctx, run.payload.AgentID); err != nil {
			return err
		}
	}
	if run.refresh {
		if err := tx.RefreshSession(run.ctx, run.payload.SessionID); err != nil {
			return err
		}
	}
	if run.transcript == callmeter.TranscriptStateAbsent {
		// The requests of a chat that ended without one are never read.
		_, err := tx.MarkUnknowable(run.ctx, run.payload.SessionID, false)
		return err
	}
	return nil
}

// sessionOf is what this run says about its session.
func (run *callmeterRun) sessionOf() callmeter.Session {
	p := run.payload
	s := callmeter.Session{
		SessionID:      p.SessionID,
		TS:             run.now,
		Cwd:            presentString(p.Cwd),
		TranscriptPath: presentString(p.TranscriptPath),
		SeatDir:        run.seat.dir,
		ConfigDir:      run.seat.configDir,
	}
	if run.feed != nil {
		s.Engine, s.Attended = run.feed.Engine, run.feed.Attended
	} else if p.HookEventName == callmeter.EventSessionStart {
		s.Attended = callmeter.Attended(run.getenv("CLAUDE_CODE_ENTRYPOINT"))
	}
	if run.feed != nil { // one machine for all of its events
		s.Host, s.TZName, s.TZOffsetMinutes = run.feed.place(time.UnixMilli(run.now))
		return s
	}
	host, err := os.Hostname()
	if err != nil {
		// The session row lands without its host; the gap is said, not hidden.
		run.say("host", "", fmt.Errorf("read the host name: %w", err), pluginlog.Row{Level: "warning", Event: "host-unreadable", Where: "internal/hookentry/lifecycle.go#sessionOf"})
	} else {
		s.Host = presentString(host)
	}
	zone, zoneErr := hostZone(run.getenv, time.UnixMilli(run.now))
	if zoneErr != nil {
		run.say("host", "", zoneErr, pluginlog.Row{Level: "warning", Event: "zone-unreadable", Where: "internal/hookentry/lifecycle.go#sessionOf"})
	}
	s.TZName, s.TZOffsetMinutes = zone.name, &zone.offsetMinutes
	return s
}

// localtimePath is the host's zone link; a variable so a test can point it
// at a copy.
var localtimePath = "/etc/localtime"

// zone is the host's time zone: its IANA name when one is known, and its
// offset from UTC at a given instant.
type zone struct {
	name          *string
	offsetMinutes int64
}

// hostZone names the host's zone: TZ when it loads as a location, else the
// /etc/localtime link's target after zoneinfo/, else nil — a localtime that
// is a copy, not a link, names no zone, so the name stays NULL rather than a
// guess. The offset is that zone's (the process's local zone without a name)
// at now.
func hostZone(getenv paths.Getenv, now time.Time) (zone, error) {
	location, name, err := hostLocation(getenv)
	_, offset := now.In(location).Zone()
	return zone{name: name, offsetMinutes: int64(offset / 60)}, err
}

// hostLocation is hostZone's zone and its name.
func hostLocation(getenv paths.Getenv) (location *time.Location, name *string, unread error) {
	location = time.Local // a zone that is named and does not load is replaced, and said
	if tz := strings.TrimPrefix(getenv("TZ"), ":"); tz != "" && tz != "Local" {
		if loaded, err := time.LoadLocation(tz); err == nil {
			location, name = loaded, &tz
		} else {
			unread = fmt.Errorf("load the time zone TZ names: %w", err)
		}
	}
	if name == nil {
		if target, err := os.Readlink(localtimePath); err == nil {
			if i := strings.LastIndex(target, "zoneinfo/"); i >= 0 {
				linked := target[i+len("zoneinfo/"):]
				if loaded, err := time.LoadLocation(linked); err == nil {
					location, name = loaded, &linked
				} else {
					unread = errors.Join(unread, fmt.Errorf("load the machine's time zone %s: %w", linked, err))
				}
			}
		}
	}
	return location, name, unread
}
