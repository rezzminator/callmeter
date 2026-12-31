package reconcile

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// tokens is one usage split.
type tokens struct{ input, output, cacheRead, cacheCreation int64 }

func (t *tokens) addTo(o tokens) {
	t.input += o.input
	t.output += o.output
	t.cacheRead += o.cacheRead
	t.cacheCreation += o.cacheCreation
}

func (t tokens) String() string {
	return fmt.Sprintf("input=%d output=%d cache_read=%d cache_creation=%d", t.input, t.output, t.cacheRead, t.cacheCreation)
}

// use is one tool_use block of a transcript, inside the window.
type use struct {
	id, name, session, agent, msgID string
	ts                              int64
}

// result is one tool_result block, any time.
type result struct {
	ts      int64
	isError bool
}

// message is one model message, deduplicated by its id: Claude Code writes one
// transcript line per content block, each carrying the same usage.
type message struct {
	id, session, agent, model, stopReason string
	promptID                              string // the latest user line's promptId when the message began
	ts                                    int64
	endTS                                 int64 // the line that set a turn-ending stop_reason (set, not tool_use); 0: none
	usage                                 tokens
	write5m, write1h                      *int64 // the cache write split by lifetime, when the line carries one
	micros                                *int64 // omp's own price of the request, USD micros
	toolIDs                               map[string]bool
}

// agentMeta is the part of a sub-agent's .meta.json this check reads.
type agentMeta struct {
	AgentType string `json:"agentType"`
	ToolUseID string `json:"toolUseId"`
}

// transcript is one file read: a session's main transcript, or one sub-agent's.
// Its counts cover the window from its session's first store row (or --since,
// whichever is later) to --until; the pre counts cover --since up to that row.
type transcript struct {
	path, session, agent string // agent empty for the main transcript
	meta                 agentMeta
	windowLines          int
	prompts              map[string]bool // promptIds of model-bound prompt lines
	queued               int             // queued_command attachments
	compacts             int
	turnDurations        int             // turns a turn_duration line closed
	turns                map[string]bool // their callmeter.TurnDurationKey
	apiErrors            int
	assistants           int // non-synthetic assistant lines
	toolUses             map[string]bool
	endTurns             map[string]bool // message ids that ended with end_turn
	nullEnds             map[string]bool // message ids whose null stop_reason a later prompt closed
	entrypoints          map[string]bool
	lastStop             string // the latest message's stop_reason, "" while it has none
	lastMsg              string // the latest message's id
	lastAssistant        int64  // the latest assistant line (unix ms)
	lastTS               int64
	prompt               string  // the latest user line's promptId, whatever the window
	endHook              bool    // any line is a SessionEnd hook attachment, in or out of the window
	reloads              []int64 // each typed /reload-plugins (unix ms), in or out of the window
	preLines             int
	preAssistants        int
	preToolUses          map[string]bool
	preByMsg             map[string]*preCount // pre-row assistant lines and tool uses, by message id
	earlyToolUses        map[string]bool      // an agent transcript's tool uses before --since
	failedDurations      int                  // turn_duration lines ending a turn an API error ended
	afterAPIError        bool                 // the latest assistant line is an API error
	sent                 []sentPrompt         // each prompt and queued_command, in file order
	blocks               []int64              // system lines with preventContinuation (unix ms)
}

// sentPrompt is one prompt the transcript holds: its promptId ("" for a
// queued_command, taken mid-turn), size and time, never its text.
type sentPrompt struct {
	id        string
	ts, bytes int64
	queued    bool
}

// preCount is one message's lines before its session's first store row.
type preCount struct{ lines, tools int }

// world is everything the transcripts say, inside the window.
type world struct {
	since, until int64
	notices      map[string][]int64 // agent id -> ts of each task-notification naming it, main transcripts only
	taskStops    map[string][]int64 // agent id -> each TaskStop naming it (unix ms)
	writes       map[string]int64   // session -> its newest transcript file's mtime (unix ms)
	uses         map[string]*use
	results      map[string]result
	messages     map[string]*message
	mains        map[string]*transcript   // by session
	agents       map[string]*transcript   // by agent id
	subagents    map[string][]*transcript // by session
	read         map[string]bool          // resolved paths read
	from         map[string]int64         // by session: its first store row
	unread       []mismatch               // each item skipped as unreadable
}

// classUnreadable is the mismatch an input item this check could not read
// prints as: the item is skipped, never the read around it, and the run says
// so, so a check that could not look never reads as one that found nothing.
const classUnreadable = "unreadable"

// unreadable is the mismatch for one skipped item; session "" when the item
// belongs to none.
func unreadable(session, detail string) mismatch {
	return mismatch{class: classUnreadable, session: session, detail: detail}
}

func (w *world) skip(session, detail string) {
	w.unread = append(w.unread, unreadable(session, detail))
}

func newWorld(since, until int64) *world {
	return &world{
		since: since, until: until,
		uses: map[string]*use{}, results: map[string]result{}, messages: map[string]*message{},
		mains: map[string]*transcript{}, agents: map[string]*transcript{}, subagents: map[string][]*transcript{},
		read: map[string]bool{}, from: map[string]int64{},
		notices: map[string][]int64{}, taskStops: map[string][]int64{}, writes: map[string]int64{},
	}
}

func (w *world) inWindow(ts int64) bool { return ts >= w.since && ts <= w.until }

// lower is where a session's comparison starts: its first store row, when
// that is later than --since. A session already running when the plugin was
// enabled has transcript lines before any hook recorded it. The grace keeps the
// line a first hook reports on (a prompt written just before its
// UserPromptSubmit) inside the window.
func (w *world) lower(session string) int64 {
	if w.from[session] == 0 {
		return w.since
	}
	return max(w.since, w.from[session]-firstRowGrace)
}

// firstRowGrace is how far before a session's first store row its transcript
// is still compared.
const firstRowGrace = 10_000

// defaultProjects is Claude Code's default projects dir, then the projects
// dir of every seat the snapshot records, in name order.
func defaultProjects(seats map[string]bool) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home for the default projects dirs: %w", err)
	}
	projects := []string{filepath.Join(home, ".claude", "projects")}
	for seat := range seats {
		projects = append(projects, filepath.Join(seat, "projects"))
	}
	sort.Strings(projects[1:])
	return projects, nil
}

// diskIndex maps a session id to its main transcript, over every projects dir,
// symlinks resolved so a dir shared by several seats is listed once. A dir that
// cannot be read is skipped and returned as an unreadable mismatch.
func diskIndex(projects []string) (map[string]string, []mismatch) {
	index := map[string]string{}
	seen := map[string]bool{}
	var unread []mismatch
	for _, p := range projects {
		real, err := filepath.EvalSymlinks(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			unread = append(unread, unreadable("", fmt.Sprintf("resolve projects dir %s: %v", p, err)))
			continue
		}
		if seen[real] {
			continue
		}
		seen[real] = true
		files, err := filepath.Glob(filepath.Join(callmeter.GlobLiteral.Replace(real), "*", "*.jsonl"))
		if err != nil {
			unread = append(unread, unreadable("", fmt.Sprintf("list transcripts under %s: %v", real, err)))
			continue
		}
		for _, f := range files {
			id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
			if _, ok := index[id]; !ok {
				index[id] = f
			}
		}
	}
	return index, unread
}

// readSession reads a session's main transcript and every sub-agent transcript
// beside it, each resolved file once. A file or meta that cannot be read is
// skipped as unreadable, its siblings read.
func (w *world) readSession(session, path string) {
	main, err := w.readFile(path, session, "")
	if err != nil {
		w.skip(session, err.Error())
	} else if main == nil {
		return
	} else {
		w.mains[session] = main
	}
	dir := filepath.Join(filepath.Dir(path), session, "subagents")
	files, err := filepath.Glob(filepath.Join(callmeter.GlobLiteral.Replace(dir), "agent-*.jsonl"))
	if err != nil {
		w.skip(session, fmt.Sprintf("list sub-agent transcripts in %s: %v", dir, err))
		return
	}
	sort.Strings(files)
	for _, f := range files {
		agent := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "agent-"), ".jsonl")
		t, err := w.readFile(f, session, agent)
		if err != nil {
			w.skip(session, err.Error())
			continue
		}
		if t == nil {
			continue
		}
		// A meta that cannot be read leaves the agent's type and parent unknown.
		metaPath := strings.TrimSuffix(f, ".jsonl") + ".meta.json"
		if raw, err := os.ReadFile(metaPath); err == nil {
			if err := json.Unmarshal(raw, &t.meta); err != nil {
				t.meta = agentMeta{}
				w.skip(session, fmt.Sprintf("parse sub-agent meta %s: %v", metaPath, err))
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			w.skip(session, fmt.Sprintf("read sub-agent meta %s: %v", metaPath, err))
		}
		w.agents[agent] = t
		w.subagents[session] = append(w.subagents[session], t)
	}
}

type line struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	Timestamp  string `json:"timestamp"`
	PromptID   string `json:"promptId"`
	IsMeta     bool   `json:"isMeta"`
	TurnOrigin string `json:"turnOrigin"`
	// PromptSource is "queued" for a prompt typed while a turn ran.
	PromptSource string `json:"promptSource"`
	// QueueTranscriptOnly: a queued line written to the transcript and never
	// submitted (a pending task notification on resume); no UserPromptSubmit.
	QueueTranscriptOnly bool `json:"queueTranscriptOnly"`
	// PreventContinuation: a system warning that a hook stopped the prompt.
	PreventContinuation bool   `json:"preventContinuation"`
	IsCompactSumm       bool   `json:"isCompactSummary"`
	IsAPIError          bool   `json:"isApiErrorMessage"`
	Entrypoint          string `json:"entrypoint"`
	Origin              *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Attachment *struct {
		Type      string `json:"type"`
		HookEvent string `json:"hookEvent"`
		Origin    *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		// Prompt is a string, or a content-block array when the queued prompt
		// carries an image (promptText).
		Prompt json.RawMessage `json:"prompt"`
	} `json:"attachment"`
	Message *struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		StopReason *string         `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
		Usage      *struct {
			Input         int64 `json:"input_tokens"`
			Output        int64 `json:"output_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			Split         *struct {
				Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
				Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	} `json:"message"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Input     json.RawMessage `json:"input"`
}

// readFile parses one transcript; nil when this resolved path was read before.
// A line, a timestamp or a content-block array that does not parse is skipped
// as unreadable, the rest of the file read; a file that cannot be opened or
// read through is an error.
func (w *world) readFile(path, session, agent string) (*transcript, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve transcript %s: %w", path, err)
	}
	if w.read[real] {
		return nil, nil
	}
	w.read[real] = true
	f, err := os.Open(real)
	if err != nil {
		return nil, fmt.Errorf("open transcript %s: %w", real, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat transcript %s: %w", real, err)
	}
	w.writes[session] = max(w.writes[session], info.ModTime().UnixMilli())
	t := &transcript{
		path: real, session: session, agent: agent,
		prompts: map[string]bool{}, toolUses: map[string]bool{}, endTurns: map[string]bool{}, nullEnds: map[string]bool{},
		entrypoints: map[string]bool{}, preToolUses: map[string]bool{}, preByMsg: map[string]*preCount{}, earlyToolUses: map[string]bool{},
		turns: map[string]bool{},
	}
	lower := w.lower(session)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<28)
	n := 0
	for sc.Scan() {
		n++
		raw := sc.Bytes()
		if len(raw) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			w.skip(session, fmt.Sprintf("parse transcript %s line %d: %v", real, n, err))
			continue
		}
		// Claude Code records a hook it ran as an attachment line (hook_success,
		// hook_non_blocking_error, ...), each naming its hookEvent: any such line
		// for SessionEnd is evidence the hooks ran.
		if l.Type == "attachment" && l.Attachment != nil && l.Attachment.HookEvent == "SessionEnd" {
			t.endHook = true
		}
		if l.Type == "user" && l.PromptID != "" {
			t.prompt = l.PromptID
		}
		// A line with no timestamp, or one that does not parse, is dated
		// unknown: only its tool_results count, everything dated skips it.
		var ms int64
		if l.Timestamp != "" {
			ts, err := time.Parse(time.RFC3339Nano, l.Timestamp)
			if err != nil {
				w.skip(session, fmt.Sprintf("parse timestamp in %s line %d: %v", real, n, err))
			} else {
				ms = ts.UnixMilli()
			}
		}
		var blocks []block
		if l.Message != nil && len(l.Message.Content) > 0 && l.Message.Content[0] == '[' {
			if err := json.Unmarshal(l.Message.Content, &blocks); err != nil {
				w.skip(session, fmt.Sprintf("parse content blocks in %s line %d: %v", real, n, err))
				blocks = nil
			}
		}
		// A tool_result counts whenever it landed, an unknown time (0) as landed
		// by --until: the check on it skips one past the window's end.
		for _, b := range blocks {
			if b.Type == "tool_result" && b.ToolUseID != "" {
				w.results[b.ToolUseID] = result{ts: ms, isError: b.IsError}
			}
		}
		if ms == 0 {
			continue
		}
		// A typed /reload-plugins counts whenever it landed: the check on it
		// compares it with the session's first store row.
		if isReloadPlugins(&l) {
			t.reloads = append(t.reloads, ms)
		}
		// ReadAgentTotals counts every tool use of the whole agent transcript,
		// one dated before --since too.
		if t.agent != "" && ms < w.since && l.Type == "assistant" {
			for _, b := range blocks {
				if b.Type == "tool_use" && b.ID != "" {
					t.earlyToolUses[b.ID] = true
				}
			}
		}
		if !w.inWindow(ms) {
			continue
		}
		if ms < lower {
			t.preLines++
			if l.Type == "assistant" {
				t.preAssistants++
				id := ""
				if l.Message != nil {
					id = l.Message.ID
				}
				c := t.preByMsg[id]
				if c == nil {
					c = &preCount{}
					t.preByMsg[id] = c
				}
				c.lines++
				for _, b := range blocks {
					if b.Type == "tool_use" {
						if !t.preToolUses[b.ID] {
							c.tools++
						}
						t.preToolUses[b.ID] = true
					}
				}
			}
			continue
		}
		t.windowLines++
		if l.Entrypoint != "" {
			t.entrypoints[l.Entrypoint] = true
		}
		if ms > t.lastTS {
			t.lastTS = ms
		}
		switch l.Type {
		case "assistant":
			t.afterAPIError = l.IsAPIError
			w.assistant(t, &l, blocks, ms, n)
		case "user":
			if t.agent == "" {
				w.notice(&l, ms)
			}
			// A queued line written transcript-only was never submitted: it
			// fires no UserPromptSubmit and starts no turn.
			if l.QueueTranscriptOnly {
				continue
			}
			// A sub-agent woken by a task notification gets the wake as a meta
			// user line: Claude Code fired SubagentStop for the turn before it,
			// whose final message may keep a null stop_reason.
			if t.agent != "" && l.IsMeta && taskNotification(&l) && t.lastMsg != "" && t.lastStop == "" {
				t.nullEnds[t.lastMsg] = true
			}
			if (l.IsMeta && !peerMessage(&l) && !scheduledPrompt(&l)) || l.IsCompactSumm || l.Message == nil {
				continue
			}
			if l.PromptID != "" && isPrompt(l.Message.Content, blocks) {
				t.prompts[l.PromptID] = true
				t.sent = append(t.sent, sentPrompt{id: l.PromptID, ts: ms, bytes: int64(len(promptText(l.Message.Content))), queued: l.PromptSource == "queued"})
				t.afterAPIError = false
				// The hook's SubagentStop ends the turn whatever the stop_reason.
				if t.lastMsg != "" && t.lastStop == "" {
					t.nullEnds[t.lastMsg] = true
				}
			}
		case "attachment":
			if t.agent == "" {
				w.notice(&l, ms)
			}
			if l.Attachment != nil && l.Attachment.Type == "queued_command" {
				t.queued++
				t.sent = append(t.sent, sentPrompt{ts: ms, bytes: int64(len(promptText(l.Attachment.Prompt))), queued: true})
			}
		case "system":
			if l.PreventContinuation {
				t.blocks = append(t.blocks, ms)
			}
			switch l.Subtype {
			case "compact_boundary":
				t.compacts++
			case "turn_duration":
				turn, err := callmeter.TurnDurationKey(raw)
				if err != nil {
					w.skip(session, fmt.Sprintf("parse turn duration in %s line %d: %v", real, n, err))
					continue
				}
				if t.turns[turn] {
					continue
				}
				t.turns[turn] = true
				t.turnDurations++
				// A turn an API error ended fires StopFailure, not Stop.
				if t.afterAPIError {
					t.failedDurations++
					t.afterAPIError = false
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read transcript %s: %w", real, err)
	}
	return t, nil
}

// notice collects only the agent id and timestamp of a main-transcript notice.
func (w *world) notice(l *line, ms int64) {
	var body string
	switch l.Type {
	case "user":
		if l.Origin == nil || l.Origin.Kind != "task-notification" || l.Message == nil {
			return
		}
		body = promptText(l.Message.Content)
	case "attachment":
		a := l.Attachment
		if a == nil || a.Type != "queued_command" || a.Origin == nil || a.Origin.Kind != "task-notification" {
			return
		}
		body = promptText(a.Prompt)
	}
	if agent, ok := noticeAgent(body); ok {
		w.notices[agent] = append(w.notices[agent], ms)
	}
}

// promptText is a prompt's text: a string as it is, a content-block array's
// "text" blocks joined (a queued prompt carrying an image), any other shape "".
func promptText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var joined strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			joined.WriteString(b.Text)
		}
	}
	return joined.String()
}

// noticeAgent reads only the task id and the presence of a non-empty status.
func noticeAgent(body string) (agentID string, ok bool) {
	_, task, found := strings.Cut(body, "<task-id>")
	if !found {
		return "", false
	}
	agentID, _, found = strings.Cut(task, "</task-id>")
	if !found || agentID == "" {
		return "", false
	}
	_, status, found := strings.Cut(body, "<status>")
	if !found {
		return "", false
	}
	status, _, found = strings.Cut(status, "</status>")
	if !found || status == "" {
		return "", false
	}
	return agentID, true
}

// peerMessage reports whether a user line is a message another agent sent the
// chat (SendMessage to the main chat): Claude Code writes it isMeta, with
// origin.kind "peer" and a promptId, and fires UserPromptSubmit for it, so it
// is a model-bound prompt like a typed one. A plain isMeta line (a
// system-reminder, a local-command caveat) fires none.
func peerMessage(l *line) bool { return l.Origin != nil && l.Origin.Kind == "peer" }

// taskNotification reports whether a user line is a task notification's
// delivery (origin.kind "task-notification").
func taskNotification(l *line) bool { return l.Origin != nil && l.Origin.Kind == "task-notification" }

// scheduledPrompt reports whether a scheduled task's prompt is written isMeta
// with turnOrigin "scheduled" and fires UserPromptSubmit.
func scheduledPrompt(l *line) bool { return l.TurnOrigin == "scheduled" }

// localCommand marks the lines of a local slash command (`/model`, `/effort`):
// they carry a promptId but never reach the model, so no UserPromptSubmit.
var localCommand = []string{"<command-name>", "<local-command-stdout>", "<local-command-stderr>", "<local-command-caveat>"}

// reloadPlugins opens a typed /reload-plugins as Claude Code writes it (2.1.283
// to 2.1.287): a user line whose string content starts with this tag, then a
// system local_command line. The reload loads the hooks into the running chat
// and fires no SessionStart.
const reloadPlugins = "<command-name>/reload-plugins</command-name>"

// isReloadPlugins reports whether a line is a typed /reload-plugins. The text
// is inspected, never kept.
func isReloadPlugins(l *line) bool {
	if l.Type != "user" || l.Message == nil || len(l.Message.Content) == 0 || l.Message.Content[0] != '"' {
		return false
	}
	var text string
	if err := json.Unmarshal(l.Message.Content, &text); err != nil {
		return false
	}
	return strings.HasPrefix(text, reloadPlugins)
}

// reloadedBy is the latest typed /reload-plugins at or before ts, 0 when none.
func (t *transcript) reloadedBy(ts int64) int64 {
	var at int64
	for _, r := range t.reloads {
		if r <= ts {
			at = max(at, r)
		}
	}
	return at
}

// isPrompt reports whether a user line is a prompt bound for the model: not a
// tool result, not a local command. The text is inspected, never kept.
func isPrompt(content json.RawMessage, blocks []block) bool {
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return false
		}
	}
	if len(content) > 0 && content[0] == '"' {
		var text string
		if err := json.Unmarshal(content, &text); err != nil {
			return false
		}
		for _, p := range localCommand {
			if strings.HasPrefix(text, p) {
				return false
			}
		}
		if cmd, _, _ := strings.Cut(strings.TrimSpace(text), " "); typedLocal[strings.SplitN(cmd, "\n", 2)[0]] {
			return false
		}
	}
	return true
}

// typedLocal are built-in commands Claude Code runs itself. Typed, one is
// written as a raw `/compact …` line carrying a promptId but fires no
// UserPromptSubmit: a manual /compact fires PreCompact with that promptId.
var typedLocal = map[string]bool{"/compact": true, "/clear": true, "/model": true, "/effort": true, "/reload": true}

// taskStopInput is the part of a TaskStop's input this check reads.
type taskStopInput struct {
	TaskID string `json:"task_id"`
}

// assistant reads assistant line n. Every tool_use counts, its message id
// "" when the line has none; only a message with an id that is not synthetic
// counts as a model message.
func (w *world) assistant(t *transcript, l *line, blocks []block, ms int64, n int) {
	if l.IsAPIError {
		t.apiErrors++
	}
	m := l.Message
	if m == nil {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		t.toolUses[b.ID] = true
		if b.Name == "TaskStop" {
			var in taskStopInput
			if err := json.Unmarshal(b.Input, &in); err != nil {
				w.skip(t.session, fmt.Sprintf("transcript %s line %d: TaskStop %s input: %v", t.path, n, b.ID, err))
			} else if in.TaskID != "" {
				w.taskStops[in.TaskID] = append(w.taskStops[in.TaskID], ms)
			}
		}
		if _, ok := w.uses[b.ID]; !ok {
			w.uses[b.ID] = &use{id: b.ID, name: b.Name, session: t.session, agent: t.agent, msgID: m.ID, ts: ms}
		}
	}
	if m.ID == "" || m.Model == "<synthetic>" {
		return
	}
	t.assistants++
	t.lastAssistant = max(t.lastAssistant, ms)
	// A message's lines share its id; only its own lines set lastStop, so a
	// final message whose stop_reason Claude Code left null (a turn's reply
	// written while streaming and never rewritten) leaves it "", never the
	// end_turn of the message before it.
	if m.ID != t.lastMsg {
		t.lastMsg = m.ID
		t.lastStop = ""
	}
	msg := w.messages[m.ID]
	if msg == nil {
		msg = &message{id: m.ID, session: t.session, agent: t.agent, model: m.Model, ts: ms, promptID: t.prompt, toolIDs: map[string]bool{}}
		w.messages[m.ID] = msg
	}
	if m.Usage != nil {
		msg.usage = tokens{input: m.Usage.Input, output: m.Usage.Output, cacheRead: m.Usage.CacheRead, cacheCreation: m.Usage.CacheCreation}
		if split := m.Usage.Split; split != nil {
			msg.write5m, msg.write1h = &split.Ephemeral5m, &split.Ephemeral1h
		}
	}
	if m.StopReason != nil && *m.StopReason != "" {
		msg.stopReason = *m.StopReason
		t.lastStop = *m.StopReason
		if msg.stopReason != "tool_use" {
			msg.endTS = ms
		}
		if msg.stopReason == "end_turn" {
			t.endTurns[m.ID] = true
		}
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID != "" {
			msg.toolIDs[b.ID] = true
		}
	}
}
