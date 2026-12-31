// Package omp reads what omp (Oh My Pi) keeps on disk: where its homes and
// session files lie, the accounts of its credentials, and its session entries
// translated into the transcript lines Claude Code writes, so every reader of
// a transcript reads an omp chat too. It writes nothing.
//
// A chat is one main file, {home}/sessions/{folder}/{time}_{session id}.jsonl,
// and one file per sub-agent in the folder of the same name without .jsonl:
// {Name}.jsonl, whose own sub-agents lie in {Name}/ in turn.
package omp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/paths"
)

const (
	transcriptExt = ".jsonl"
	// changesFile is the journal of every file the chat's agents changed, beside
	// their transcripts and no transcript itself.
	changesFile = "changes" + transcriptExt
	// advisorPrefix opens the file name of an advisor's transcript.
	advisorPrefix = "__advisor"
)

// IsSession reports whether path holds an omp session (a main chat, a
// sub-agent or an advisor), by its first bytes: the title slot, or the header
// where a file has none. False for a file that cannot be read.
func IsSession(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	head := make([]byte, 64)
	n, _ := io.ReadFull(file, head)
	return bytes.HasPrefix(head[:n], []byte(`{"type":"title","v":`)) || bytes.HasPrefix(head[:n], []byte(`{"type":"session","`))
}

// Home is one sessions folder and every omp home that uses it.
type Home struct {
	Dir      string   // the home that holds the folder itself
	Sessions string   // {Dir}/sessions, links resolved
	Twins    []string // the homes whose sessions/ is a link to it; each has its own agent.db
}

// Dirs is every home of the folder, Dir first.
func (h Home) Dirs() []string { return append([]string{h.Dir}, h.Twins...) }

// Homes lists every omp home on the machine that has a sessions folder:
// $PI_CODING_AGENT_DIR, ~/.omp/agent, ~/.omp/profiles/*/agent and, where omp
// was moved to the XDG places, $XDG_DATA_HOME/omp and its profiles. Homes whose
// sessions folder is the same directory are one.
func Homes(getenv paths.Getenv) []Home {
	var dirs []string
	add := func(root, below string) {
		dirs = append(dirs, filepath.Join(root, below))
		profiles, _ := os.ReadDir(filepath.Join(root, "profiles")) // none: no profile
		for _, profile := range profiles {
			dirs = append(dirs, filepath.Join(root, "profiles", profile.Name(), below))
		}
	}
	if dir := getenv("PI_CODING_AGENT_DIR"); filepath.IsAbs(dir) {
		dirs = append(dirs, filepath.Clean(dir))
	}
	if user := getenv("HOME"); user != "" {
		add(filepath.Join(user, ".omp"), "agent")
	}
	if data := getenv("XDG_DATA_HOME"); filepath.IsAbs(data) {
		add(filepath.Join(data, "omp"), "")
	}
	var homes []Home
	seen := map[string]bool{}
	for _, dir := range dirs {
		sessions, err := filepath.EvalSymlinks(filepath.Join(dir, "sessions"))
		if err != nil || seen[dir] {
			continue
		}
		seen[dir] = true
		i := slices.IndexFunc(homes, func(h Home) bool { return h.Sessions == sessions })
		if i < 0 {
			homes = append(homes, Home{Dir: dir, Sessions: sessions})
			continue
		}
		// The folder is its own where the home's path needs no link.
		if info, err := os.Lstat(filepath.Join(dir, "sessions")); err == nil && info.IsDir() && isLink(filepath.Join(homes[i].Dir, "sessions")) {
			homes[i].Dir, dir = dir, homes[i].Dir
		}
		homes[i].Twins = append(homes[i].Twins, dir)
	}
	return homes
}

func isLink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

// SessionFiles lists the main session files of home, oldest first (omp opens a
// file's name with its time).
func SessionFiles(home string) ([]string, error) {
	root := filepath.Join(home, "sessions")
	folders, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list the omp sessions: %w", err)
	}
	var files []string
	for _, folder := range folders {
		entries, err := os.ReadDir(filepath.Join(root, folder.Name()))
		if err != nil {
			continue // a file beside the folders, or one gone since
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), transcriptExt) {
				files = append(files, filepath.Join(root, folder.Name(), entry.Name()))
			}
		}
	}
	slices.SortFunc(files, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return files, nil
}

// Agent is one sub-agent or advisor file of a chat.
type Agent struct {
	ID   string // {session id}/{Name}, the agent id of the store; a nested one {session id}/{Name}/{Name}.{Child}
	Path string
}

// Agents lists the sub-agent and advisor files of the chat in main, an agent
// before its own agents, siblings by name.
func Agents(main string) []Agent {
	header, err := ReadHeader(main)
	if err != nil {
		return nil
	}
	return agentsUnder(chatFolder(main), header.ID)
}

func agentsUnder(dir, id string) (agents []Agent) {
	entries, _ := os.ReadDir(dir) // none: no sub-agent
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), transcriptExt)
		if !ok || entry.Name() == changesFile || strings.Contains(name, ".bak") || entry.IsDir() {
			continue
		}
		agent := Agent{ID: id + "/" + name, Path: filepath.Join(dir, entry.Name())}
		agents = append(append(agents, agent), agentsUnder(filepath.Join(dir, name), agent.ID)...)
	}
	return agents
}

// chatFolder is the folder beside a transcript that holds its sub-agents, its
// spilled outputs and, for a main chat, the change journal.
func chatFolder(transcript string) string { return strings.TrimSuffix(transcript, transcriptExt) }

// IsAgentID reports whether id is one of omp's agent ids (Agent.ID): it holds a
// `/`, which none of Claude Code's does.
func IsAgentID(id string) bool { return strings.Contains(id, "/") }

// AgentPath is the file of agent id of the chat in main.
func AgentPath(main, id string) string {
	_, below, _ := strings.Cut(id, "/")
	return filepath.Join(chatFolder(main), filepath.FromSlash(below)) + transcriptExt
}

// AgentIDOf is the agent id of the agent omp calls name in the chat session: a
// nested agent's name opens with its parent's and a dot, and its file lies in
// its parent's folder.
func AgentIDOf(session, name string) string {
	id := session
	for i, r := range name {
		if r == '.' && !strings.HasPrefix(name, advisorPrefix) {
			id += "/" + name[:i]
		}
	}
	return id + "/" + name
}

// Header is the `session` entry that opens a file.
type Header struct {
	ID            string `json:"id"`
	Timestamp     Time   `json:"timestamp"`
	Cwd           string `json:"cwd"`
	ParentSession string `json:"parentSession"`
	ForkTrigger   string `json:"forkTrigger"`
	// InheritedThrough is the last entry a fork that began with no cost of its own
	// copied (InheritedEnd).
	InheritedThrough string `json:"inheritedThroughEntryId"`
}

// headLines is how far into a file its header is looked for: line one is the
// title slot, or in an old file the header itself.
const headLines = 4

// ReadHeader reads the header of the session file at path.
func ReadHeader(path string) (Header, error) {
	header, _, err := readHead(path)
	return header, err
}

// Title is the current name of the chat at path, "" for none.
func Title(path string) string {
	_, title, _ := readHead(path) // unreadable: no name
	return title
}

func readHead(path string) (header Header, title string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return Header{}, "", fmt.Errorf("read omp session: %w", err)
	}
	defer func() { _ = file.Close() }()
	if header, title, err = headOf(file); err != nil {
		err = fmt.Errorf("omp session %s: %w", path, err)
	}
	return header, title, err
}

// HeaderOf is the header the session file content opens with.
func HeaderOf(content io.Reader) (Header, error) {
	header, _, err := headOf(content)
	return header, err
}

func headOf(content io.Reader) (header Header, title string, err error) {
	reader := bufio.NewReader(content)
	for range headLines {
		raw, readErr := reader.ReadBytes('\n')
		var line struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		}
		if json.Unmarshal(raw, &line) == nil && line.Title != "" {
			title = line.Title
		}
		if line.Type == "session" {
			if err := json.Unmarshal(raw, &header); err != nil {
				return Header{}, title, fmt.Errorf("malformed header: %w", err)
			}
			return header, title, nil
		}
		if readErr != nil {
			break
		}
	}
	return Header{}, title, ErrNoHeader
}

// ErrNoHeader is wrapped by the error of a file with no `session` entry at its
// head: omp has not written it yet, or it is no session.
var ErrNoHeader = errors.New("no session header")

// ReadAgentMeta is the agent type and the parent call the sub-agent file at
// path opens with; an advisor, which watches a chat unasked, has no parent call.
func ReadAgentMeta(path string) (agentType, parentCall string, err error) {
	if strings.HasPrefix(filepath.Base(path), advisorPrefix) {
		return "advisor", "", nil
	}
	file, err := os.Open(path)
	if err != nil {
		return "", "", fmt.Errorf("read omp agent: %w", err)
	}
	defer func() { _ = file.Close() }()
	if agentType, parentCall, err = AgentMetaOf(file); err != nil {
		err = fmt.Errorf("omp agent %s: %w", path, err)
	}
	return agentType, parentCall, err
}

// AgentMetaOf is ReadAgentMeta of a sub-agent file's content.
func AgentMetaOf(content io.Reader) (agentType, parentCall string, err error) {
	reader := bufio.NewReaderSize(content, 1<<16)
	for {
		raw, readErr := reader.ReadBytes('\n')
		if readErr != nil { // a line without its end is one omp is still writing
			return "", "", nil
		}
		switch typeOf(raw) {
		case typeInit:
			var init struct {
				Agent  string `json:"agent"`
				Parent string `json:"parentToolCallId"`
			}
			if err := json.Unmarshal(raw, &init); err != nil {
				return "", "", fmt.Errorf("malformed session_init: %w", err)
			}
			return init.Agent, init.Parent, nil
		case typeMessage:
			return "", "", nil // the conversation began: there is none
		}
	}
}
