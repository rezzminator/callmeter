package omp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Prompt is what set a turn going: a prompt a person typed or another agent
// sent, or a message of omp's own (a finished job, a watch that fired) that a
// reply followed.
type Prompt struct {
	ID      string `json:"id"` // the prompt id of the store
	Entry   string `json:"entry"`
	At      Time   `json:"at"`
	Bytes   int64  `json:"bytes"`
	Text    string `json:"-"`
	Origin  string `json:"origin,omitempty"`  // one of the Origin constants, "" where the entry cannot tell
	Command string `json:"command,omitempty"` // the slash command that wrote it, "" for none
}

func promptOf(session string, e *Entry, content json.RawMessage) Prompt {
	text := TextOf(content)
	return Prompt{ID: key(session, e.ID), Entry: e.ID, At: e.Timestamp, Bytes: int64(len(text)), Text: text}
}

// The origins of a prompt an entry tells by itself, in the words of
// events.origin.
const (
	OriginPerson  = "person"
	OriginTask    = "task"
	OriginCommand = "command"
)

// Turns follows a session file entry by entry and says which of them set a turn
// going. Its fields are its whole state, so a reader that stops goes on from
// them.
type Turns struct {
	Open bool `json:"open,omitempty"` // an answer is still to come, or its calls run
	// Waiting are the messages omp put in while no turn ran: they are prompts
	// once a reply follows.
	Waiting []Prompt `json:"waiting,omitempty"`
}

// Step takes the next entry and returns the prompts it settles: itself, or the
// messages before it that its reply answers. session keys the prompt ids.
func (t *Turns) Step(session string, e *Entry) []Prompt {
	switch {
	case e.Reply():
		prompts := t.Waiting
		t.Waiting = nil
		t.Open = !EndsTurn(e.Message.StopReason)
		return prompts
	case e.Type == typeMessage && (e.Message.Role == "user" && !e.Message.Synthetic || e.Message.Role == "developer" && e.Message.Operator):
		t.Open, t.Waiting = true, nil
		prompt := promptOf(session, e, e.Message.Content)
		switch {
		case e.Message.Attribution == "agent":
			prompt.Origin = OriginTask
		case e.Message.Operator, len(e.Message.RichText) > 0, e.Message.Steering:
			prompt.Origin = OriginPerson // written in the composer
		}
		return []Prompt{prompt}
	case e.Type == typeCustomMsg && !t.Open && !e.PromptPrelude && !e.OutsideOfPrompt && !companion[e.CustomType]:
		prompt := promptOf(session, e, e.Content)
		prompt.Origin = OriginTask
		if e.CustomType == "skill-prompt" {
			var skill struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(e.Details, &skill) // no name: the command is unnamed
			prompt.Origin, prompt.Command = OriginCommand, skill.Name
		}
		t.Waiting = append(t.Waiting, prompt)
	case e.Type == typeReset:
		t.Open, t.Waiting = false, nil
	}
	return nil
}

// companion are the messages omp sends along with a prompt, or shows beside
// it: none sets a turn going.
var companion = map[string]bool{"image-attachment": true, "skill-notice": true, "eval-state-context": true}

// Translator turns the lines of one session file into the transcript lines
// Claude Code would have written, in order. A read that starts inside the file
// starts it there too.
type Translator struct {
	header Header
	chat   string // the main transcript
	id     string // the chat's session id
	copied int64  // where the chat's own entries begin (InheritedEnd)
	turns  Turns
}

// NewTranslator is the translator of the session file at path, nil for a file
// that is no omp session.
func NewTranslator(path string) *Translator {
	if !IsSession(path) {
		return nil
	}
	header, err := ReadHeader(path)
	if err != nil {
		return nil
	}
	t := &Translator{header: header, chat: MainOf(path), id: header.ID}
	main := header
	if t.chat != path {
		if main, err = ReadHeader(t.chat); err == nil {
			t.id = main.ID
		}
	}
	if t.copied, err = inheritedIn(path, header, main.CopiedBefore()); err != nil {
		return nil
	}
	return t
}

// MainOf is the main transcript of the chat the file at path belongs to: a
// sub-agent's file lies in the folder named like its parent's.
func MainOf(path string) string {
	for {
		parent := filepath.Dir(path) + transcriptExt
		if _, err := os.Stat(parent); err != nil {
			return path
		}
		path = parent
	}
}

// CopiedBefore is the time before which the entries of the chat's files are
// history it copied from its parent, whose own file holds them; 0 for a chat
// that copied none.
func (h Header) CopiedBefore() int64 {
	switch {
	case h.ParentSession == "", h.ForkTrigger == "task", h.ForkTrigger == "linked":
		return 0
	}
	return int64(h.Timestamp)
}

// line is one transcript line of Claude Code.
type line struct {
	Type          string          `json:"type"`
	Subtype       string          `json:"subtype,omitempty"`
	UUID          string          `json:"uuid"`
	Timestamp     string          `json:"timestamp"`
	SessionID     string          `json:"sessionId"`
	Cwd           string          `json:"cwd,omitempty"`
	RequestID     string          `json:"requestId,omitempty"`
	PromptID      string          `json:"promptId,omitempty"`
	IsAPIError    bool            `json:"isApiErrorMessage,omitempty"`
	Error         string          `json:"error,omitempty"`
	Message       any             `json:"message,omitempty"`
	ToolUseResult json.RawMessage `json:"toolUseResult,omitempty"`
	Origin        *origin         `json:"origin,omitempty"`
	Compact       *compactMeta    `json:"compactMetadata,omitempty"`
}

type origin struct {
	Kind string `json:"kind"`
}

type compactMeta struct {
	Trigger    string `json:"trigger,omitempty"`
	PreTokens  *int64 `json:"preTokens,omitempty"`
	PostTokens *int64 `json:"postTokens,omitempty"`
}

type message struct {
	ID         string `json:"id,omitempty"`
	Role       string `json:"role"`
	Model      string `json:"model,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Content    any    `json:"content"`
	Usage      *usage `json:"usage,omitempty"`
}

// usage is a message's usage in Claude Code's names, with omp's own price
// beside it, which Claude Code's transcripts do not hold.
type usage struct {
	Input         int64 `json:"input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	Output        int64 `json:"output_tokens"`
	OutputDetails *struct {
		Thinking *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details,omitempty"`
	Split *struct {
		FiveMinutes *int64 `json:"ephemeral_5m_input_tokens"`
		Hour        *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation,omitempty"`
	Iterations []iteration `json:"iterations,omitempty"`
	CostMicros *int64      `json:"cost_usd_micros,omitempty"`
}

// iteration is one attempt of a request that is not its answer: here one the
// provider refused before it answered, which used nothing.
type iteration struct {
	Type string `json:"type"`
}

// iterationRetry is the type of such an attempt.
const iterationRetry = "provider_retry"

func usageOf(m *Message) *usage {
	u := m.Usage
	if u == nil {
		return nil
	}
	out := &usage{Input: u.Input, CacheRead: u.CacheRead, CacheCreation: u.CacheWrite, Output: u.Output, CostMicros: u.CostMicros()}
	if u.Reasoning != nil {
		out.OutputDetails = &struct {
			Thinking *int64 `json:"thinking_tokens"`
		}{u.Reasoning}
	}
	if five, hour := u.CacheSplit(); hour != nil {
		out.Split = &struct {
			FiveMinutes *int64 `json:"ephemeral_5m_input_tokens"`
			Hour        *int64 `json:"ephemeral_1h_input_tokens"`
		}{five, hour}
	}
	for range m.ProviderRetries {
		out.Iterations = append(out.Iterations, iteration{Type: iterationRetry})
	}
	return out
}

// RequestID is the store's key of the request an answer came from: the
// provider's response id, else the entry's own.
func RequestID(session string, e *Entry) string {
	if e.Message.ResponseID != "" {
		return e.Message.ResponseID
	}
	return key(session, e.ID)
}

// Lines are the transcript lines the entry of raw, a line at offset at of the
// file, stands for, none for most types; an entry that does not decode is the
// error.
func (t *Translator) Lines(raw []byte, at int64) ([][]byte, error) {
	if at < t.copied {
		return nil, nil
	}
	e, err := ParseEntry(raw)
	if e == nil || err != nil {
		return nil, err
	}
	var lines []line
	add := func(kind, uuid string) *line {
		lines = append(lines, line{Type: kind, UUID: uuid, Timestamp: e.Timestamp.String(), SessionID: t.id, Cwd: t.header.Cwd})
		return &lines[len(lines)-1]
	}
	for _, prompt := range t.turns.Step(t.header.ID, e) {
		l := add("user", prompt.Entry)
		l.Timestamp, l.PromptID = prompt.At.String(), prompt.ID
		l.Message = message{Role: "user", Content: prompt.Text}
	}
	switch {
	case e.Reply():
		t.reply(e, add)
	case e.Type == typeMessage || e.Type == typeCustom && e.CustomType == customJob:
		if result := ResultOf(e); result != nil {
			t.result(e, result, add)
		}
	case e.Type == typeCustomMsg && e.CustomType == "async-result":
		t.notices(e, add)
	case e.Type == typeCompaction, e.Type == typeCustom && e.CustomType == customShake:
		c := CompactionOf(e)
		l := add("system", key(t.header.ID, e.ID))
		l.Subtype, l.Compact = "compact_boundary", &compactMeta{Trigger: c.Trigger, PreTokens: c.Before, PostTokens: c.After}
	}
	encoded := make([][]byte, 0, len(lines))
	for _, l := range lines {
		out, err := json.Marshal(l)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, out)
	}
	return encoded, nil
}

// reply adds an answer's line: its text, its calls under Claude Code's names
// and its usage; one that failed is followed by the entry Claude Code writes in
// place of an answer the API refused.
func (t *Translator) reply(e *Entry, add func(kind, uuid string) *line) {
	m := e.Message
	content := []map[string]any{}
	for _, block := range m.Blocks() {
		switch block.Type {
		case "text":
			content = append(content, map[string]any{"type": "text", "text": block.Text})
		case "toolCall":
			call := Call{ID: block.ID, Name: block.Name, Args: block.Arguments}
			content = append(content, map[string]any{"type": "tool_use", "id": call.ID, "name": ToolName(call.Name), "input": call.Input(t.header.Cwd, nil)})
		}
	}
	l := add("assistant", e.ID)
	l.RequestID = m.RequestID
	l.Message = message{ID: RequestID(t.header.ID, e), Role: "assistant", Model: m.Model, StopReason: stopReason(m.StopReason), Content: content, Usage: usageOf(m)}
	if m.StopReason == "error" {
		failed := add("assistant", e.ID+":error")
		failed.IsAPIError, failed.Error = true, m.ErrorKind()
		failed.Message = message{ID: e.ID + ":error", Role: "assistant", Model: "<synthetic>", Content: []any{}}
	}
}

// result adds the line of a call's result. A job's result is its real output,
// not what the model was given when the call went to the background.
func (t *Translator) result(e *Entry, r *Result, add func(kind, uuid string) *line) {
	if e.Type == typeCustom {
		return
	}
	block := map[string]any{"type": "tool_result", "tool_use_id": r.CallID, "content": r.Content}
	if r.IsError {
		block["is_error"] = true
		block["failure"] = r.Failure()
	}
	l := add("user", e.ID)
	l.Message = message{Role: "user", Content: []any{block}}
	if !r.IsError {
		l.ToolUseResult = r.Response(t.chat)
	}
}

// notices adds the task notification of each sub-agent whose job reports back.
func (t *Translator) notices(e *Entry, add func(kind, uuid string) *line) {
	var details struct {
		Jobs []struct {
			AgentID string `json:"agentId"`
			Status  string `json:"status"`
		} `json:"jobs"`
	}
	if json.Unmarshal(e.Details, &details) != nil {
		return
	}
	for _, job := range details.Jobs {
		if job.AgentID == "" {
			continue
		}
		l := add("user", e.ID+":"+job.AgentID)
		l.Origin = &origin{Kind: "task-notification"}
		l.Message = message{Role: "user", Content: "<task-notification><task-id>" + AgentIDOf(t.id, job.AgentID) + "</task-id><status>" + job.Status + "</status></task-notification>"}
	}
}

// Compaction is one time omp made the context smaller: a summary in place of
// the history, or a shake, which cuts old results out of it.
type Compaction struct {
	Trigger       string // auto, or what set an idle one going (idle_timer, cold_resume, model_switch); "" where the entry does not say
	Before, After *int64 // context tokens
}

// CompactionOf reads the compaction or shake e is.
func CompactionOf(e *Entry) Compaction {
	c := Compaction{Before: e.TokensBefore, After: e.TokensAfter}
	if e.Idle != nil {
		c.Trigger = e.Idle.Trigger
	}
	if e.CustomType == customShake {
		var data struct {
			Marker struct {
				Trigger string `json:"trigger"`
				Before  *int64 `json:"tokensBefore"`
				After   *int64 `json:"tokensAfter"`
			} `json:"marker"`
		}
		_ = json.Unmarshal(e.Data, &data) // of another shape: its counts are unknown
		c = Compaction{Trigger: data.Marker.Trigger, Before: data.Marker.Before, After: data.Marker.After}
	}
	c.Trigger = strings.ReplaceAll(c.Trigger, "-", "_")
	return c
}
