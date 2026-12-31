package omp

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Journal is the record omp keeps beside a chat of every file its agents
// changed, through a tool, a command or an eval cell: which agent, when, and
// the lines that changed, from which the size of the file before and after each
// write is told. A file is stored whole once, before its first write
// (`base`), and as line changes from there on.
type Journal struct {
	dir     string
	records []record
}

// record is where one change lies in the journal: its lines are read when a
// call asks for them.
type record struct {
	at          int64
	agent, path string
	based       bool // it holds a base
	offset      int64
	size        int
}

type change struct {
	At    int64           `json:"at"`
	Agent string          `json:"agent"` // Main, or the sub-agent's name
	Path  string          `json:"path"`
	Base  json.RawMessage `json:"base"` // absent, null (no file) or a blob's key
	Gap   json.RawMessage `json:"gap"`  // what nobody recorded since the record before
	Edit  json.RawMessage `json:"edit"`
}

// mainAgent is the journal's name for the main chat.
const mainAgent = "Main"

// ReadJournal reads the journal of the chat in main; one with none has changed
// no file, or its omp is too old to keep it.
func ReadJournal(main string) *Journal {
	j := &Journal{dir: chatFolder(main)}
	if main == "" {
		return j // a chat that keeps no file
	}
	file, err := os.Open(filepath.Join(j.dir, changesFile))
	if err != nil {
		return j
	}
	defer func() { _ = file.Close() }()
	_ = EachLine(file, func(raw []byte, at int64) bool { // a journal cut short tells what it tells
		var c change
		if json.Unmarshal(raw, &c) == nil && c.Path != "" { // else torn, or of another kind
			j.records = append(j.records, record{at: c.At, agent: c.Agent, path: c.Path, based: c.Base != nil, offset: at, size: len(raw)})
		}
		return true
	})
	return j
}

// read is the change r stands for.
func (r record) read(file io.ReaderAt) (c change, ok bool) {
	raw := make([]byte, r.size)
	if _, err := file.ReadAt(raw, r.offset); err != nil {
		return c, false
	}
	return c, json.Unmarshal(raw, &c) == nil
}

// journalSlack is how far a record's time may lie outside its call's: omp
// writes it behind the tool, on its own clock reading.
const journalSlack = 100

// Fill completes c, a file the call of agent (its id, "" the main chat) that
// ran from start to end changed, with the sizes and line counts of the writes
// the journal holds; without one c stays as its result gave it.
func (j *Journal) Fill(c *FileChange, agent string, start, end int64) {
	name := mainAgent
	if agent != "" {
		name = agent[strings.LastIndex(agent, "/")+1:]
	}
	var chain []record
	first := -1
	for _, record := range j.records {
		if record.path != c.Path {
			continue
		}
		if record.at > end+journalSlack {
			break
		}
		chain = append(chain, record)
		if first < 0 && record.agent == name && record.at >= start-journalSlack {
			first = len(chain) - 1
		}
	}
	if first < 0 {
		return
	}
	from := first
	for from > 0 && !chain[from].based {
		from--
	}
	file, err := os.Open(filepath.Join(j.dir, changesFile))
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	var content []string // nil: no file
	known := false
	var added, removed int64
	var before, after *int64
	for i, at := range chain[from:] {
		record, ok := at.read(file)
		if !ok {
			return
		}
		if record.Base != nil {
			content, known = j.base(record.Base)
		} else if known && record.Gap != nil {
			content, _, known = j.apply(content, record.Gap)
		}
		mine := from+i >= first && record.Agent == name
		if mine && before == nil && known {
			before = contentBytes(content)
		}
		if !known {
			if mine {
				return // not to be told: another write since would be counted alone
			}
			continue
		}
		was := content
		var delta []lineChange
		if content, delta, known = j.apply(content, record.Edit); !known {
			if mine {
				return
			}
			continue
		}
		if !mine {
			continue
		}
		after = contentBytes(content)
		switch {
		case was == nil:
			added += contentLines(content)
		case content == nil:
			removed += contentLines(was)
		default:
			for _, d := range delta {
				added, removed = added+int64(len(d.inserted)), removed+int64(d.removed)
			}
		}
	}
	c.Before, c.After, c.Added, c.Removed = before, after, &added, &removed
}

// contentBytes is the size of a file of lines, 0 for one that is not there.
func contentBytes(lines []string) *int64 {
	size := int64(max(len(lines)-1, 0)) // the line ends
	for _, line := range lines {
		size += int64(len(line))
	}
	return &size
}

// contentLines is how many lines a file split at its line ends has: what
// follows the last line end is a line only when it holds text.
func contentLines(lines []string) int64 {
	n := int64(len(lines))
	if n > 0 && lines[n-1] == "" {
		n--
	}
	return n
}

// lineChange replaces removed lines from start with inserted.
type lineChange struct {
	start, removed int
	inserted       []string
}

func (l *lineChange) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &[]any{&l.start, &l.removed, &l.inserted})
}

// apply is lines with the stored delta (itself, or the key of the blob that
// holds it) applied; ok false for a blob gone or a delta that does not fit.
func (j *Journal) apply(lines []string, stored json.RawMessage) (out []string, delta []lineChange, ok bool) {
	var blob string
	if json.Unmarshal(stored, &blob) == nil {
		text, ok := j.blob(blob)
		if !ok {
			return nil, nil, false
		}
		stored = json.RawMessage(text)
	}
	if json.Unmarshal(stored, &delta) != nil {
		return nil, nil, false
	}
	at := 0
	for _, d := range delta {
		if d.start < at || d.removed < 0 || d.start+d.removed > len(lines) {
			return nil, nil, false
		}
		out = append(append(out, lines[at:d.start]...), d.inserted...)
		at = d.start + d.removed
	}
	return append(out, lines[at:]...), delta, true
}

func (j *Journal) base(stored json.RawMessage) (lines []string, ok bool) {
	var blob *string
	if json.Unmarshal(stored, &blob) != nil {
		return nil, false
	}
	if blob == nil {
		return nil, true
	}
	text, ok := j.blob(*blob)
	if !ok {
		return nil, false
	}
	return strings.Split(text, "\n"), true
}

// maxBlob bounds a blob read: omp stores no larger one.
const maxBlob = 64 << 20

func (j *Journal) blob(key string) (string, bool) {
	if key == "" || key != filepath.Base(key) {
		return "", false
	}
	file, err := os.Open(filepath.Join(j.dir, "blobs", key))
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		return "", false
	}
	text, err := io.ReadAll(io.LimitReader(unzipped, maxBlob))
	return string(text), err == nil
}

// Omitted adds to changes the files the journal says the call changed and its
// result left out, for a result that says it left some out.
func (j *Journal) Omitted(changes []FileChange, agent string, start, end int64) []FileChange {
	name := mainAgent
	if agent != "" {
		name = agent[strings.LastIndex(agent, "/")+1:]
	}
	for _, record := range j.records {
		if record.agent != name || record.at < start || record.at > end ||
			slices.ContainsFunc(changes, func(c FileChange) bool { return c.Path == record.path }) {
			continue
		}
		changes = append(changes, FileChange{Tool: "Edit", Path: record.path})
	}
	return changes
}
