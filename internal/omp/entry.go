package omp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
)

// The entry types of a session file read here, and the custom types of its
// `custom` entries.
const (
	typeTitle      = "title"
	typeSession    = "session"
	typeInit       = "session_init"
	typeMessage    = "message"
	typeUsage      = "model_usage"
	typeCustom     = "custom"
	typeCustomMsg  = "custom_message"
	typeCompaction = "compaction"
	typeReset      = "reset_boundary"
	typeThinking   = "thinking_level_change"
	typeModel      = "model_change"
	typeMode       = "mode_change"
	typePin        = "credential_pin"
	typeRules      = "ttsr_injection"

	customStart    = "tool_execution_start"
	customJob      = "job_result"
	customExit     = "session_exit"
	customActivate = "session_activation"
	customShake    = "shake-delta-v1"
)

// Time is an instant in Unix ms, written in a session file as RFC 3339 text or
// as a number; 0 where it is neither.
type Time int64

func (t *Time) UnmarshalJSON(raw []byte) error {
	var number float64
	if json.Unmarshal(raw, &number) == nil {
		*t = Time(number)
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return fmt.Errorf("a time of %d bytes: %w", len(raw), err)
	}
	*t = 0
	if at, err := time.Parse(time.RFC3339Nano, text); err == nil {
		*t = Time(at.UnixMilli())
	}
	return nil
}

// String is t as Claude Code writes an entry's timestamp.
func (t Time) String() string {
	return time.UnixMilli(int64(t)).UTC().Format("2006-01-02T15:04:05.000Z")
}

// Entry is one line of a session file: the fields of every type callmeter
// reads. The free text in it (Message, Content, Data) is only measured or
// handed on in memory.
type Entry struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Timestamp  Time   `json:"timestamp"`
	CustomType string `json:"customType"`

	Message *Message `json:"message"`

	// custom and custom_message
	Data            json.RawMessage `json:"data"`
	Details         json.RawMessage `json:"details"`
	Content         json.RawMessage `json:"content"`
	Attribution     string          `json:"attribution"`
	PromptPrelude   bool            `json:"promptPrelude"`
	OutsideOfPrompt bool            `json:"excludeFromContext"`

	// model_usage
	Purpose      string  `json:"purpose"`
	Provider     string  `json:"provider"` // credential_pin too
	Model        string  `json:"model"`    // model_change too: provider/model
	Usage        *Usage  `json:"usage"`
	StopReason   string  `json:"stopReason"`
	Duration     float64 `json:"duration"`
	ErrorMessage string  `json:"errorMessage"`

	// credential_pin
	Hash string `json:"hash"`

	// thinking_level_change, mode_change, ttsr_injection
	ThinkingLevel string   `json:"thinkingLevel"`
	Mode          string   `json:"mode"`
	InjectedRules []string `json:"injectedRules"`

	// session_init
	Agent            string `json:"agent"`
	ParentToolCallID string `json:"parentToolCallId"`
	ResolvedModel    string `json:"resolvedModel"`

	// compaction
	TokensBefore *int64 `json:"tokensBefore"`
	TokensAfter  *int64 `json:"tokensAfter"`
	Idle         *struct {
		Trigger string `json:"trigger"`
	} `json:"idle"`
}

// Message is the message of a `message` entry.
type Message struct {
	Role        string          `json:"role"`
	Content     json.RawMessage `json:"content"`
	Attribution string          `json:"attribution"`
	Synthetic   bool            `json:"synthetic"`
	Steering    bool            `json:"steering"`
	Operator    bool            `json:"userInitiated"`
	RichText    json.RawMessage `json:"richText"`

	// assistant
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	Usage           *Usage  `json:"usage"`
	StopReason      string  `json:"stopReason"`
	ResponseID      string  `json:"responseId"`
	RequestID       string  `json:"requestId"`
	CredentialID    *int64  `json:"credentialId"`
	Duration        float64 `json:"duration"`
	ErrorID         int64   `json:"errorId"`
	ErrorStatus     int64   `json:"errorStatus"`
	RequestControls struct {
		Effort struct {
			Tail string `json:"tail"`
		} `json:"effort"`
	} `json:"requestControls"`
	ProviderRetries []Retry `json:"providerRetries"`

	// toolResult
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Details    json.RawMessage `json:"details"`
	IsError    bool            `json:"isError"`
}

// Retry is one attempt the provider refused before the answer.
type Retry struct {
	Attempt int64   `json:"attempt"`
	DelayMS float64 `json:"delayMs"`
}

// Usage is what one model call used, and what omp priced it at.
type Usage struct {
	Input      int64  `json:"input"` // uncached
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cacheRead"`
	CacheWrite int64  `json:"cacheWrite"`
	Reasoning  *int64 `json:"reasoningTokens"`
	CacheTTL   *struct {
		Ephemeral1h int64 `json:"ephemeral1h"`
		Ephemeral5m int64 `json:"ephemeral5m"`
	} `json:"cttl"`
	Cost struct {
		Total float64 `json:"total"`
	} `json:"cost"`
}

// Tokens is every token of the call.
func (u Usage) Tokens() int64 { return u.Input + u.Output + u.CacheRead + u.CacheWrite }

// CostMicros is omp's price in millionths of a dollar; nil when it has none for
// a call that used tokens.
func (u Usage) CostMicros() *int64 {
	if u.Cost.Total == 0 && u.Tokens() > 0 {
		return nil
	}
	micros := int64(math.Round(u.Cost.Total * 1e6))
	return &micros
}

// CacheSplit is the cache writes by lifetime; nil, nil where the provider
// reports none.
func (u Usage) CacheSplit() (fiveMinutes, hour *int64) {
	if u.CacheTTL == nil {
		return nil, nil
	}
	return &u.CacheTTL.Ephemeral5m, &u.CacheTTL.Ephemeral1h
}

// Block is one content block of a message.
type Block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Blocks is the message's content, a plain string as one text block.
func (m *Message) Blocks() []Block { return blocksOf(m.Content) }

func blocksOf(content json.RawMessage) []Block {
	var blocks []Block
	if json.Unmarshal(content, &blocks) == nil {
		return blocks
	}
	var text string
	if json.Unmarshal(content, &text) != nil {
		return nil
	}
	return []Block{{Type: "text", Text: text}}
}

// TextOf is the text of content, its text blocks joined.
func TextOf(content json.RawMessage) string {
	var text []byte
	for _, block := range blocksOf(content) {
		if block.Type == "text" {
			text = append(text, block.Text...)
		}
	}
	return string(text)
}

// typeOf is the type of a line without decoding it: omp writes `type` first; ""
// for any other line, which is then decoded.
func typeOf(raw []byte) string {
	const open = `{"type":"`
	if !bytes.HasPrefix(raw, []byte(open)) {
		return ""
	}
	end := bytes.IndexByte(raw[len(open):], '"')
	if end < 0 {
		return ""
	}
	return string(raw[len(open) : len(open)+end])
}

// silentCustom are the custom entries that say nothing of a call, a request or
// a turn; some hold a whole system prompt, so none is decoded.
var silentCustom = [][]byte{
	[]byte(`{"type":"custom","customType":"committed-head"`),
	[]byte(`{"type":"custom","customType":"date-cwd-reminder"`),
	[]byte(`{"type":"custom","customType":"memory_recall"`),
}

// ParseEntry decodes one line; nil with no error for a line of a type callmeter
// reads nothing from.
func ParseEntry(raw []byte) (*Entry, error) {
	raw = bytes.TrimSpace(raw)
	switch typeOf(raw) {
	case typeTitle, typeSession, "title_change", "label", "service_tier_change", "sampling_change", "model_preset", "branch_summary":
		return nil, nil
	case typeCustom:
		for _, prefix := range silentCustom {
			if bytes.HasPrefix(raw, prefix) {
				return nil, nil
			}
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, fmt.Errorf("malformed omp entry of %d bytes: %w", len(raw), err)
	}
	if entry.Type == "" || entry.Type == typeMessage && entry.Message == nil {
		return nil, fmt.Errorf("omp entry of %d bytes names no type or holds no message", len(raw))
	}
	return &entry, nil
}

// Reply reports whether the entry is a model's answer.
func (e *Entry) Reply() bool { return e.Type == typeMessage && e.Message.Role == "assistant" }

// EndsTurn reports whether an answer that stopped for reason ends its turn:
// omp then waits for a prompt, a finished job or its own nudge.
func EndsTurn(reason string) bool { return reason != "toolUse" }

// stopReason is omp's stop reason in Claude Code's words; aborted and error
// stay.
func stopReason(reason string) string {
	switch reason {
	case "stop":
		return "end_turn"
	case "toolUse":
		return "tool_use"
	case "length":
		return "max_tokens"
	}
	return reason
}

// The flags of an errorId omp gives a failed answer (its packages/ai
// src/error/flags.ts).
const (
	flagUsageLimit      = 0x0008_0000
	flagContentBlocked  = 0x0000_8000
	flagAccountPolicy   = 0x0000_4000
	flagContextOverflow = 0x0080_0000
	flagAuthFailed      = 0x0100_0000
	flagUserInterrupt   = 0x0400_0000
	flagGrammar         = 0x1000_0000
	flagLoginExpired    = 0x4000_0000
	flagPayloadRejected = 0x8000_0000
	flagTransient       = 0x0002_0000
	flagTimeout         = 0x0004_0000
)

// ErrorKind is the failure of an answer as one of the kinds Claude Code names
// (rate_limit, overloaded, authentication_failed, …).
func (m *Message) ErrorKind() string {
	is := func(flag int64) bool { return m.ErrorID&flag != 0 }
	switch {
	case is(flagUsageLimit), m.ErrorStatus == 429:
		return "rate_limit"
	case m.ErrorStatus == 529:
		return "overloaded"
	case is(flagAccountPolicy):
		return "oauth_org_not_allowed"
	case is(flagAuthFailed), is(flagLoginExpired), m.ErrorStatus == 401, m.ErrorStatus == 403:
		return "authentication_failed"
	case m.ErrorStatus == 402:
		return "billing_error"
	case m.ErrorStatus == 404:
		return "model_not_found"
	case is(flagContextOverflow), is(flagPayloadRejected), is(flagGrammar), is(flagContentBlocked), m.ErrorStatus/100 == 4:
		return "invalid_request"
	case is(flagTransient), is(flagTimeout), m.ErrorStatus/100 == 5:
		return "server_error"
	}
	return "unknown"
}

// key is the id of an entry across files: entry ids are eight hex digits,
// unique within one file only.
func key(session, entry string) string { return session + ":" + entry }

// itoa is a whole number as text.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }
