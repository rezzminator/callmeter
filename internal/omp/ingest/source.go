package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/omp"
)

// source is one session file of a chat: what is new in it, and where its
// reading stands.
type source struct {
	id        string // omp_files.file_id: the session id, or a sub-agent's agent id
	agent     string // "" for the main chat
	agentType string
	// parentCall is the call that started the sub-agent.
	parentCall string
	path       string // "" with held
	held       []byte // every line of a chat that keeps no file, as the extension passes them on
	header     omp.Header
	st         state
	row        callmeter.OmpFile

	content lines  // open until the chat is read
	window  []byte // what was read ahead of pos
	base    int64  // its offset
	pos     int    // of the next line in it
	limit   int64  // the file's size as this reading found it

	next   *omp.Entry // the entry at the head, nil at the end
	line   int64      // its line's offset in the file
	time   int64      // when it falls in the chat: its own time, never before the one ahead of it
	failed error      // the lines that did not decode
}

// state is what a file's reader needs to go on from its offset. It holds ids,
// times and counts, never a word of the chat.
type state struct {
	Tail     uint32       `json:"tail"` // hash of the bytes before the offset (tailHash)
	Turns    omp.Turns    `json:"turns"`
	Spending omp.Spending `json:"spending"`
	// Inherited is where the entries of the chat itself begin (omp.InheritedEnd).
	Inherited int64 `json:"inherited,omitempty"`

	Start   *start  `json:"start,omitempty"`   // a start still to be told, once the model is known
	Running bool    `json:"running,omitempty"` // a sub-agent between its start and its stop; a chat between its start and its end
	Failed  *failed `json:"failed,omitempty"`  // the turn's last answer failed: its end, unless a retry follows

	Prompt   string `json:"prompt,omitempty"`
	PromptAt int64  `json:"prompt_at,omitempty"`
	Messages int64  `json:"messages,omitempty"` // since the prompt
	EndedAt  int64  `json:"ended_at,omitempty"` // the last turn's end

	Effort   string `json:"effort,omitempty"`
	Plan     bool   `json:"plan,omitempty"`     // plan mode
	Approval string `json:"approval,omitempty"` // the approval mode, as a permission mode
	Model    string `json:"model,omitempty"`
	Attended *bool  `json:"attended,omitempty"`

	// The starts and ends of the chat, by the file and as the extension told
	// them: each is one event, whoever tells it first.
	StartedAt int64 `json:"started_at,omitempty"`
	EndAt     int64 `json:"end_at,omitempty"`
	ToldStart int64 `json:"told_start,omitempty"`
	ToldEnd   int64 `json:"told_end,omitempty"`

	Calls map[string]openCall `json:"calls,omitempty"` // calls with a result to come
	Early map[string]int64    `json:"early,omitempty"` // starts of calls whose answer is not written yet
	Jobs  map[string]string   `json:"jobs,omitempty"`  // running background jobs: id -> type

	Tokens   int64 `json:"tokens,omitempty"` // the file's totals: tokens, tool calls
	ToolUses int64 `json:"tool_uses,omitempty"`
	APIMS    int64 `json:"api_ms,omitempty"`
	RetryMS  int64 `json:"retry_ms,omitempty"`
	ToolMS   int64 `json:"tool_ms,omitempty"`
	Dropped  int64 `json:"dropped,omitempty"` // tokens compactions took out of the context
	// CompactMS is how long the model call of the compaction about to be written took.
	CompactMS int64 `json:"compact_ms,omitempty"`

	LastReply int64 `json:"last_reply,omitempty"` // for a resume: when the last answer came,
	Context   int64 `json:"context,omitempty"`    // the context it left
	TTL       int64 `json:"ttl,omitempty"`        // and how long its cache lives, ms
}

type start struct {
	At     int64  `json:"at"`
	Source string `json:"source"`
}

type failed struct {
	At     int64  `json:"at"`
	Kind   string `json:"kind"`
	Prompt string `json:"prompt"`
}

// openCall is a call waiting for its result.
type openCall struct {
	Line       int64 `json:"line"` // where its answer lies: its arguments are read again from there
	Start      int64 `json:"start,omitempty"`
	At         int64 `json:"at"` // its answer's time
	Background bool  `json:"background,omitempty"`
	Took       int64 `json:"took,omitempty"` // its tool time counted so far, ms
	Told       bool  `json:"told,omitempty"` // its start is stored (running)
	Cut        bool  `json:"cut,omitempty"`  // its end is, without a result (cutCalls)
}

// tailBytes is how much of the file before the offset tailHash covers.
const tailBytes = 512

func tailHash(file io.ReaderAt, offset int64) (uint32, error) {
	from := max(offset-tailBytes, 0)
	tail := make([]byte, offset-from)
	if _, err := file.ReadAt(tail, from); err != nil {
		return 0, err
	}
	hash := fnv.New32a()
	_, _ = hash.Write(tail) // never fails
	return hash.Sum32(), nil
}

// lines is where a source's lines are read from.
type lines interface {
	io.ReaderAt
	io.Closer
}

type memory struct{ *bytes.Reader }

func (memory) Close() error { return nil }

func (s *source) lines() (lines, error) {
	if s.held != nil {
		return memory{bytes.NewReader(s.held)}, nil
	}
	file, err := os.Open(s.path)
	if err != nil {
		return nil, fmt.Errorf("read omp session: %w", err)
	}
	return file, nil
}

// open puts the reading at the stored offset; before is the chat's CopiedBefore.
// The file stays open, so one that omp replaces meanwhile is read on as it was. A file whose bytes
// before the offset are no longer those read was rewritten (omp does so to
// move a chat or mark a retried answer): its reading goes on behind the last
// entry taken, wherever that lies now, or from the start when it is gone,
// which stores nothing twice.
func (s *source) open(stored callmeter.OmpFile, before int64) error {
	s.row = stored
	if stored.State != "" {
		if err := json.Unmarshal([]byte(stored.State), &s.st); err != nil {
			return fmt.Errorf("omp file %s: read its stored place: %w", s.id, err)
		}
	}
	file, err := s.lines()
	if err != nil {
		return err
	}
	s.content = file
	s.row.ID, s.row.Path, s.row.Size, s.row.MTime = s.id, s.path, int64(len(s.held)), 0
	if onDisk, ok := file.(*os.File); ok {
		info, err := onDisk.Stat()
		if err != nil {
			return fmt.Errorf("read omp session: %w", err)
		}
		s.row.Size, s.row.MTime = info.Size(), info.ModTime().UnixNano()
	}
	s.base, s.limit = stored.ReadTo, s.row.Size
	if s.base > 0 {
		hash, err := tailHash(file, s.base)
		if err != nil || hash != s.st.Tail {
			if s.base, err = s.find(file, stored.LastEntry); err != nil {
				return err
			}
			if s.base > 0 {
				if s.st.Inherited, err = s.inherited(file, before); err != nil {
					return err
				}
			}
		}
	}
	if s.base == 0 {
		s.st, s.row.LastEntry = state{}, ""
		if s.st.Inherited, err = s.inherited(file, before); err != nil {
			return err
		}
	}
	if s.agent == "" && s.st.Attended == nil {
		seated, err := omp.Contains(io.NewSectionReader(file, s.base, s.limit-s.base), composed)
		if err != nil {
			return err
		}
		if seated {
			s.st.Attended = callmeter.Ptr(true)
		}
	}
	return nil
}

// composed marks a prompt written in omp's composer: a person sits at the chat.
var composed = []byte(`"richText":`)

func (s *source) inherited(file io.ReaderAt, before int64) (int64, error) {
	return omp.InheritedEnd(io.NewSectionReader(file, 0, s.limit), s.header, before)
}

func (s *source) close() {
	if s.content != nil {
		_ = s.content.Close()
	}
}

// find is the end of the line of entry id in a rewritten file, 0 when it holds
// none, and moves the places of the open calls along.
func (s *source) find(file io.ReaderAt, id string) (end int64, err error) {
	moved := map[string]int64{}
	err = omp.EachLine(io.NewSectionReader(file, 0, s.limit), func(raw []byte, at int64) bool {
		for call := range s.st.Calls {
			if _, done := moved[call]; !done && bytes.Contains(raw, []byte(`"toolCall"`)) && bytes.Contains(raw, []byte(call)) {
				moved[call] = at
			}
		}
		if id == "" || !bytes.Contains(raw, []byte(`"id":"`+id+`"`)) {
			return true
		}
		var entry struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &entry) == nil && entry.ID == id {
			end = at + int64(len(raw)) + 1
		}
		return end == 0
	})
	if end > 0 {
		for call, line := range moved {
			open := s.st.Calls[call]
			open.Line = line
			s.st.Calls[call] = open
		}
	}
	return end, err
}

// windowBytes is how much of a file is read ahead at a time; a longer line is
// held whole, and let go when it is read.
const windowBytes = 64 << 10

// fill reads on until the window holds a whole line behind pos, and reports
// false when the file has no more: the rest is a line omp is still writing.
func (s *source) fill() (bool, error) {
	if bytes.IndexByte(s.window[s.pos:], '\n') >= 0 {
		return true, nil
	}
	rest := s.window[s.pos:]
	s.base, s.pos = s.base+int64(s.pos), 0
	for size := windowBytes; ; size *= 2 {
		if size <= len(rest) {
			continue
		}
		window := make([]byte, size)
		had := copy(window, rest)
		ahead := min(int64(size-had), s.limit-s.base-int64(had))
		n, err := s.content.ReadAt(window[had:had+int(ahead)], s.base+int64(had))
		if err != nil && !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("read omp session %s: %w", s.path, err)
		}
		s.window = window[:had+n]
		if bytes.IndexByte(s.window[had:], '\n') >= 0 {
			return true, nil
		}
		if n == 0 || s.base+int64(had+n) >= s.limit {
			return false, nil
		}
		rest = s.window
	}
}

// advance moves to the next entry callmeter reads something from.
func (s *source) advance() error {
	s.next = nil
	for {
		more, err := s.fill()
		if !more || err != nil {
			return err
		}
		end := s.pos + bytes.IndexByte(s.window[s.pos:], '\n')
		raw := s.window[s.pos:end]
		s.line, s.pos = s.base+int64(s.pos), end+1
		entry, err := omp.ParseEntry(raw)
		if err != nil {
			if s.failed == nil {
				s.failed = fmt.Errorf("omp session %s at byte %d: %w", s.path, s.line, err)
			}
			continue
		}
		if entry == nil {
			continue
		}
		s.next = entry
		s.time = max(s.time, int64(entry.Timestamp))
		return nil
	}
}

// taken records the entry at the head as read.
func (s *source) taken() {
	if s.next.ID != "" {
		s.row.LastEntry = s.next.ID
	}
}

// place is the row that keeps the reading where it stands: before the entry at
// the head, or at the end of the whole lines.
func (s *source) place(session string) (callmeter.OmpFile, error) {
	row := s.row
	row.Session = session
	row.ReadTo = s.base + int64(s.pos)
	if s.next != nil {
		row.ReadTo = s.line
	}
	if s.next != nil {
		row.Size, row.MTime = 0, 0 // not read to its end: --all takes it up again
	}
	tail, err := tailHash(s.content, row.ReadTo)
	if err != nil {
		return row, fmt.Errorf("read omp session %s: %w", s.path, err)
	}
	s.st.Tail = tail
	encoded, err := json.Marshal(s.st)
	if err != nil {
		return row, fmt.Errorf("omp file %s: keep its place: %w", s.id, err)
	}
	row.State = string(encoded)
	return row, nil
}

// lineAt is the line of the file at offset.
func (s *source) lineAt(offset int64) ([]byte, error) {
	var line []byte
	chunk := make([]byte, 1<<16)
	for {
		n, err := s.content.ReadAt(chunk, offset+int64(len(line)))
		if end := bytes.IndexByte(chunk[:n], '\n'); end >= 0 {
			return append(line, chunk[:end]...), nil
		}
		line = append(line, chunk[:n]...)
		if err != nil {
			return nil, fmt.Errorf("read omp session %s at byte %d: %w", s.path, offset, err)
		}
	}
}
