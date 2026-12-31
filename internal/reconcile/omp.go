package reconcile

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/omp"
)

// An omp chat is one file of entries and one more per sub-agent, under a folder
// of the file's own name. They are parsed here on their own, as Claude Code's
// transcripts are, into the same world, so one comparison serves both.

// ompLine is the part of an omp entry this check reads.
type ompLine struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`

	CustomType string `json:"customType"`

	Message *struct {
		Role       string          `json:"role"`
		Model      string          `json:"model"`
		ResponseID string          `json:"responseId"`
		StopReason string          `json:"stopReason"`
		ToolCallID string          `json:"toolCallId"`
		IsError    bool            `json:"isError"`
		Synthetic  bool            `json:"synthetic"`     // omp wrote it itself
		Operator   bool            `json:"userInitiated"` // a person asked for omp's own nudge
		Content    json.RawMessage `json:"content"`
		Usage      *omp.Usage      `json:"usage"`
	} `json:"message"`
}

// companions are the entries omp writes beside a prompt, no prompt themselves.
var companions = map[string]bool{"image-attachment": true, "skill-notice": true, "eval-state-context": true}

// readOmp reads an omp chat's main file and every sub-agent's into w.
func (w *world) readOmp(session, path string) {
	main, err := w.readOmpFile(path, session, "")
	if err != nil {
		w.skip(session, err.Error())
		return
	}
	if main == nil {
		return
	}
	w.mains[session] = main
	folder := strings.TrimSuffix(path, ".jsonl")
	err = filepath.WalkDir(folder, func(file string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // a chat with no sub-agent has no folder
		}
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(file, ".jsonl") {
			return nil
		}
		name, err := filepath.Rel(folder, strings.TrimSuffix(file, ".jsonl"))
		if err != nil {
			return err
		}
		agent := session + "/" + filepath.ToSlash(name)
		t, err := w.readOmpFile(file, session, agent)
		if err != nil {
			w.skip(session, err.Error())
		} else if t != nil {
			w.agents[agent] = t
			w.subagents[session] = append(w.subagents[session], t)
		}
		return nil
	})
	if err != nil {
		w.skip(session, fmt.Sprintf("list sub-agent files in %s: %v", folder, err))
	}
}

// readOmpFile parses one omp file; nil for one that opens with no session
// header. An entry older than the header is history copied from the chat it was
// forked from, and that chat's own.
func (w *world) readOmpFile(path, session, agent string) (*transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open omp session %s: %w", path, err)
	}
	defer f.Close()
	t := &transcript{path: path, session: session, agent: agent, prompts: map[string]bool{}, toolUses: map[string]bool{},
		entrypoints: map[string]bool{"cli": true}}
	owner := "" // the session id the header names
	var born int64
	running := false     // a turn is open
	var waiting []string // entries that came while none was, prompts once a reply follows
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<28)
	for n := 1; sc.Scan(); n++ {
		var l ompLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			w.skip(session, fmt.Sprintf("parse omp session %s line %d: %v", path, n, err))
			continue
		}
		if l.Type == "title" {
			continue
		}
		if owner == "" && l.Type != "session" {
			return nil, nil // another file omp keeps beside its sessions
		}
		at, err := time.Parse(time.RFC3339Nano, l.Timestamp)
		if err != nil {
			w.skip(session, fmt.Sprintf("parse timestamp in %s line %d: %v", path, n, err))
			continue
		}
		ms := at.UnixMilli()
		if l.Type == "session" && owner == "" {
			owner, born = l.ID, ms
			continue
		}
		if ms < born || !w.inWindow(ms) {
			continue
		}
		t.windowLines++
		t.lastTS = max(t.lastTS, ms)
		key := owner + ":" + l.ID
		if l.Type == "custom_message" && !running && !companions[l.CustomType] {
			waiting = append(waiting, key)
		}
		if l.Type != "message" || l.Message == nil {
			continue
		}
		switch m := l.Message; m.Role {
		case "user", "developer":
			if m.Role == "user" && !m.Synthetic || m.Role == "developer" && m.Operator {
				t.prompts[key] = true
				running, waiting = true, nil
			}
		case "toolResult":
			w.results[m.ToolCallID] = result{ts: ms, isError: m.IsError}
		case "assistant":
			for _, id := range waiting {
				t.prompts[id] = true
			}
			waiting = nil
			running = m.StopReason == "toolUse"
			if m.StopReason == "stop" || m.StopReason == "length" {
				t.turnDurations++
			}
			w.ompMessage(t, &l, key, ms, n)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read omp session %s: %w", path, err)
	}
	if owner == "" {
		return nil, nil
	}
	return t, nil
}

// ompMessage reads one reply: the request that made it and its tool calls.
func (w *world) ompMessage(t *transcript, l *ompLine, key string, ms int64, n int) {
	m := l.Message
	id := m.ResponseID
	if id == "" {
		id = key
	}
	msg := &message{id: id, session: t.session, agent: t.agent, model: m.Model, ts: ms, stopReason: m.StopReason, toolIDs: map[string]bool{}}
	if u := m.Usage; u != nil {
		msg.usage = tokens{input: u.Input, output: u.Output, cacheRead: u.CacheRead, cacheCreation: u.CacheWrite}
		// The rule of what is a price is the ingest's own: this check compares
		// what was read, and two rules would only differ by mistake.
		msg.micros = u.CostMicros()
		msg.write5m, msg.write1h = u.CacheSplit()
	}
	var blocks []struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if len(m.Content) > 0 && m.Content[0] == '[' {
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			w.skip(t.session, fmt.Sprintf("parse content blocks in %s line %d: %v", t.path, n, err))
		}
	}
	for _, b := range blocks {
		if b.Type == "toolCall" && b.ID != "" {
			msg.toolIDs[b.ID], t.toolUses[b.ID] = true, true
			w.uses[b.ID] = &use{id: b.ID, name: b.Name, session: t.session, agent: t.agent, msgID: id, ts: ms}
		}
	}
	t.assistants++
	w.messages[id] = msg
}
