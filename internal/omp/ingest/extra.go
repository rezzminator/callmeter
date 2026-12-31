package ingest

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/omp"
)

// extra is one line the extension passes on: what the session file does not
// hold.
type extra struct {
	Type    string `json:"type"`
	At      int64  `json:"at"` // Unix ms
	Session string `json:"session"`
	Agent   string `json:"agent"` // a sub-agent's name, "" for the main chat

	// limits
	Provider   string            `json:"provider"`
	Account    string            `json:"account"`
	Credential json.Number       `json:"credential"`
	Headers    map[string]string `json:"headers"`
	// approval
	State string `json:"state"`
	Tool  string `json:"tool"`
	Call  string `json:"call"`
	By    string `json:"by"`
	// start and end
	Reason   string `json:"reason"`
	Attended *bool  `json:"attended"`
	Mode     string `json:"mode"`
	Cwd      string `json:"cwd"`
	Version  string `json:"version"`
	Model    string `json:"model"`
	// mode
	ApprovalMode string `json:"approval_mode"`
	// retry
	Attempt int64  `json:"attempt"`
	DelayMS int64  `json:"delay_ms"`
	ErrorID *int64 `json:"error_id"`
	// entry: a line of a chat that keeps no file
	File  string          `json:"file"` // a sub-agent's name, "" for the main chat
	Entry json.RawMessage `json:"entry"`
}

// heldFile is one session file that is none: its name and its lines.
type heldFile struct {
	name  string
	lines []byte
}

// readExtra reads the extension's lines: the events in the order of their time,
// and the files of a chat that keeps none, the main chat first. A line that is
// neither is named in the error, the rest returned.
func readExtra(input io.Reader) (events []extra, held []heldFile, failed error) {
	reader := bufio.NewReader(input)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var event extra
			bad := json.Unmarshal(line, &event)
			switch {
			case bad != nil && !errors.As(bad, new(*json.UnmarshalTypeError)), event.Type == "", event.Type != "entry" && event.At <= 0:
				failed = errors.Join(failed, fmt.Errorf("an event of %d bytes names no type or time", len(line)))
			case event.Type == "entry":
				held = hold(held, event)
			default:
				events = append(events, event)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				failed = errors.Join(failed, fmt.Errorf("read the events: %w", err))
			}
			break
		}
	}
	slices.SortStableFunc(events, func(a, b extra) int { return cmp.Compare(a.At, b.At) })
	slices.SortStableFunc(held, func(a, b heldFile) int { return cmp.Compare(min(len(a.name), 1), min(len(b.name), 1)) })
	return events, held, failed
}

func hold(held []heldFile, event extra) []heldFile {
	name := strings.TrimSuffix(event.File, ".jsonl")
	i := slices.IndexFunc(held, func(f heldFile) bool { return f.name == name })
	if i < 0 {
		i, held = len(held), append(held, heldFile{name: name})
	}
	held[i].lines = append(append(held[i].lines, event.Entry...), '\n')
	return held
}

// fed names the event by itself: the extension sends it again when a run failed,
// and the chat may have gone on by then.
func (e extra) fed() hookentry.Fed {
	return hookentry.Fed{ID: strings.Join([]string{"omp", e.Session, e.Agent, e.Type, e.State, e.Call, e.Reason, strconv.FormatInt(e.At, 10)}, "\x00")}
}

// told records one event of the extension.
func (c *chat) told(ctx context.Context, event extra) error {
	s := c.main
	if event.Agent != "" {
		id := omp.AgentIDOf(c.session, event.Agent)
		for _, source := range c.sources {
			if source.agent == id {
				s = source
			}
		}
	}
	fed := event.fed()
	switch event.Type {
	case "limits":
		return c.limits(ctx, event)
	case "start":
		return c.toldStart(ctx, event)
	case "end":
		return c.toldEnd(ctx, event)
	case "mode":
		if c.main != nil {
			c.main.st.Approval = permissionMode(event.ApprovalMode)
		}
	case "approval":
		p := payload{"tool_name": omp.ToolName(event.Tool), "tool_use_id": event.Call}
		switch event.State {
		case "requested":
			return c.record(ctx, s, event.At, "PermissionRequest", p, fed)
		case "denied":
			return c.record(ctx, s, event.At, "PermissionDenied", p, fed)
		case "allowed": // Claude Code tells it by the call's start alone
			p["notification_type"] = "permission_allowed"
			return c.record(ctx, s, event.At, "Notification", p, fed)
		}
	case "retry":
		p := payload{"notification_type": "api_retry", "attempt": event.Attempt, "delay_ms": event.DelayMS}
		if event.ErrorID != nil {
			p["error_id"] = *event.ErrorID
		}
		return c.record(ctx, s, event.At, "Notification", p, fed)
	case "waiting":
		return c.record(ctx, s, event.At, "Notification", payload{"notification_type": "idle_prompt"}, fed)
	}
	// `stop`: the file's own answer ends the turn, and its open jobs are known.
	return nil
}

// permissionMode is omp's approval mode in Claude Code's words.
func permissionMode(approval string) string {
	switch approval {
	case "yolo":
		return "bypassPermissions"
	case "write":
		return "acceptEdits"
	case "always-ask", "always-ask-cached":
		return "default"
	}
	return ""
}

// startSource is why a chat began, in Claude Code's words.
func startSource(reason string) string {
	if reason == "new" {
		return "startup"
	}
	return reason
}

// toldStart is the extension's word of a start: the event itself where the file
// has not told it, and always whether a person sits there.
func (c *chat) toldStart(ctx context.Context, event extra) error {
	if c.main != nil {
		if event.Attended != nil {
			c.main.st.Attended = event.Attended
			c.later(func(ctx context.Context, tx *callmeter.Tx) error {
				return tx.TouchSession(ctx, callmeter.Session{SessionID: c.session, TS: event.At, Attended: event.Attended, Engine: callmeter.EngineOmp})
			})
		}
		waiting := c.main.st.Start != nil && within(event.At, c.main.st.Start.At)
		if waiting || within(event.At, c.main.st.StartedAt) || event.Reason == "clear" {
			return nil
		}
		c.main.st.ToldStart, c.main.st.Running = event.At, true
	} else {
		c.feed.Attended = event.Attended
	}
	if event.Reason == "reload" {
		return nil
	}
	p := payload{"source": startSource(event.Reason), "model": event.Model}
	if c.main == nil && event.Cwd != "" {
		p["cwd"] = event.Cwd
	}
	if c.main != nil && event.Reason == "resume" && c.main.st.LastReply > 0 {
		c.main.resumed(p, event.At)
	}
	return c.record(ctx, c.main, event.At, callmeter.EventSessionStart, p, event.fed())
}

// toldEnd is the extension's word of an end: the event itself where the file
// has not told it, as when omp moves on to another chat.
func (c *chat) toldEnd(ctx context.Context, event extra) error {
	reason := event.Reason
	if reason == "shutdown" {
		reason = "exit"
	}
	if s := c.main; s != nil {
		if within(event.At, s.st.EndAt) || !s.st.Running {
			return nil
		}
		if err := c.settle(ctx, s, event.At, false); err != nil {
			return err
		}
		s.st.ToldEnd, s.st.Running, s.st.Jobs = event.At, false, nil
		c.cost(event.At)
	}
	return c.record(ctx, c.main, event.At, callmeter.EventSessionEnd, payload{"reason": reason}, event.fed())
}

// limits stores the usage meters of a response's headers.
func (c *chat) limits(ctx context.Context, event extra) error {
	account := event.Account
	row, err := strconv.ParseInt(event.Credential.String(), 10, 64)
	if err == nil && c.accounts.Key(row) {
		return nil // an API key's limits are no subscription's
	}
	if err == nil && account == "" {
		account = c.accounts.Credential(row)
	}
	if account == "" {
		account = c.accounts.Only(event.Provider)
	}
	at := callmeter.Reading{TS: event.At, Account: callmeter.Account{UUID: account}, SeatDir: &c.feed.Seat, SessionID: present(c.session)}
	if host, err := os.Hostname(); err == nil {
		at.Host = &host
	}
	readings, err := callmeter.HeaderReadings(at, event.Provider, event.Headers)
	if err != nil {
		c.warn(fmt.Errorf("limits of %s: %w", event.Provider, err))
	}
	if len(readings) > 0 {
		c.later(func(ctx context.Context, tx *callmeter.Tx) error {
			for _, reading := range readings {
				if _, err := tx.InsertReading(ctx, reading); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return nil
}
