package callmeter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
)

// The tools whose outcome OutcomeColumns reads.
const (
	toolBash      = "Bash"
	toolWrite     = "Write"
	toolEdit      = "Edit"
	toolMultiEdit = "MultiEdit"
)

// outcomeResponse is the part of a successful tool_response the outcome
// columns read.
type outcomeResponse struct {
	Type            string          `json:"type"`
	StructuredPatch json.RawMessage `json:"structuredPatch"`
	Stdout          *string         `json:"stdout"`
}

// OutcomeColumns sets, from a successful call's own input and response, what
// the call did: lines_added and lines_removed for Write, Edit and MultiEdit
// (the `+` and `-` lines of every structuredPatch hunk; a Write that created a
// file has no hunks, or no structuredPatch at all, so its input content's
// lines are the added ones), and
// commit_sha and commit_branch for a Bash `git … commit` whose stdout carries
// git's `[branch sha] subject` line. The amend of a commit counts: it made a
// new one. Any other tool is left untouched.
//
// A response that cannot be read is the error, and every outcome column stays
// NULL — never a partial count; the caller turns the error into its own fault.
// A commit whose stdout shows no such line sets nothing and is no error: the
// call failed to commit, it did not fail to be read.
func OutcomeColumns(c *Call, tool string, input, response json.RawMessage) error {
	switch tool {
	case toolWrite, toolEdit, toolMultiEdit:
		return lineColumns(c, tool, input, response)
	case toolBash:
		return commitColumns(c, input, response)
	}
	return nil
}

func lineColumns(c *Call, tool string, input, response json.RawMessage) error {
	var fields outcomeResponse
	if err := json.Unmarshal(response, &fields); err != nil {
		return fmt.Errorf("decode %s response (%d bytes): %w", tool, len(response), err)
	}
	var hunks []struct {
		Lines []string `json:"lines"`
	}
	patch := bytes.TrimSpace(fields.StructuredPatch)
	switch {
	case len(patch) == 0 || bytes.Equal(patch, []byte("null")):
		if tool != toolWrite || fields.Type != "create" { // a created file's lines are its input content's
			return fmt.Errorf("%s response has no structuredPatch", tool)
		}
	default:
		if err := json.Unmarshal(patch, &hunks); err != nil {
			return fmt.Errorf("%s response: structuredPatch is not a list of hunks with lines: %w", tool, err)
		}
	}
	var added, removed int64
	for _, hunk := range hunks {
		for _, line := range hunk.Lines {
			switch {
			case strings.HasPrefix(line, "+"):
				added++
			case strings.HasPrefix(line, "-"):
				removed++
			}
		}
	}
	if tool == toolWrite && fields.Type == "create" && len(hunks) == 0 {
		var written struct {
			Content *string `json:"content"`
		}
		if err := json.Unmarshal(input, &written); err != nil {
			return fmt.Errorf("decode Write input (%d bytes): %w", len(input), err)
		}
		if written.Content == nil {
			return fmt.Errorf("Write input has no content to count the lines of a created file")
		}
		added = countLines(*written.Content)
	}
	c.LinesAdded, c.LinesRemoved = Ptr(added), Ptr(removed)
	return nil
}

// countLines is how many lines s holds: a last line without its newline counts.
func countLines(s string) int64 {
	n := int64(strings.Count(s, "\n"))
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// gitCommitCommand finds `git` before `commit` anywhere in a command, so
// `git -C dir commit`, `git commit --amend` and `git add . && git commit`
// all count; the result line is what proves a commit was made.
var gitCommitCommand = regexp.MustCompile(`(?s)\bgit\b.*\bcommit\b`)

// commitLine is git's own summary of a commit, `[branch sha] subject`; a first
// commit reads `[main (root-commit) sha]` and a detached head
// `[detached HEAD sha]`.
var commitLine = regexp.MustCompile(`^\[(detached HEAD|[^\s\]]+)(?: \(root-commit\))? ([0-9a-f]{7,40})\]`)

func commitColumns(c *Call, input, response json.RawMessage) error {
	command, err := BashCommand(input)
	if err != nil {
		return err
	}
	if !gitCommitCommand.MatchString(command) {
		return nil
	}
	var fields outcomeResponse
	if err := json.Unmarshal(response, &fields); err != nil {
		return fmt.Errorf("decode Bash response (%d bytes): %w", len(response), err)
	}
	if fields.Stdout == nil {
		return nil
	}
	CommitFromText(c, command, *fields.Stdout)
	return nil
}

// CommitFromText sets a git commit's SHA and branch from its summary in text,
// whether stdout or an error result, without retaining the commit message.
func CommitFromText(c *Call, command, text string) {
	if !gitCommitCommand.MatchString(command) {
		return
	}
	if commits := CommitsIn(text); len(commits) > 0 {
		c.CommitBranch, c.CommitSHA = &commits[0].Branch, &commits[0].SHA
	}
}

// Commit is one commit a call made.
type Commit struct{ Branch, SHA string }

// CommitsIn lists the commits whose summaries text holds.
func CommitsIn(text string) []Commit {
	var commits []Commit
	for line := range strings.Lines(text) {
		if match := commitLine.FindStringSubmatch(line); match != nil {
			commits = append(commits, Commit{Branch: match[1], SHA: match[2]})
		}
	}
	return commits
}

// BashCommand is the command a Bash call's tool_input carries.
func BashCommand(input json.RawMessage) (string, error) {
	var fields struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &fields); err != nil {
		return "", fmt.Errorf("decode Bash input (%d bytes): %w", len(input), err)
	}
	return fields.Command, nil
}

// TestRunnerOf names the test runner a shell command starts: go, pytest, npm,
// pnpm, yarn, bun, vitest, jest or cargo, "" when none. It reads the first
// program (cmdparse.Programs) that is `go [-C dir] test`, `pytest`, `python[3]
// -m pytest`, `{npm,pnpm,yarn,bun} [run] test`, `npm t`, `[npx ]{vitest,jest}`
// or `cargo test`. A runner's name mentioned as an argument (`echo go test`) is
// not a run.
func TestRunnerOf(command string) string {
	for _, words := range cmdparse.Programs(command) {
		if runner := runnerOfWords(words); runner != "" {
			return runner
		}
	}
	return ""
}

var pythonCommand = regexp.MustCompile(`^python3?(\.[0-9]+)?$`)

func runnerOfWords(words []string) string {
	at := func(i int) string {
		if i < len(words) {
			return words[i]
		}
		return ""
	}
	switch {
	case at(0) == "go" && (at(1) == "test" || at(1) == "-C" && at(2) != "" && at(3) == "test"):
		return "go"
	case at(0) == "pytest", pythonCommand.MatchString(at(0)) && at(1) == "-m" && at(2) == "pytest":
		return "pytest"
	case at(0) == "npm" && at(1) == "t":
		return "npm"
	case (at(0) == "npm" || at(0) == "pnpm" || at(0) == "yarn" || at(0) == "bun") &&
		(at(1) == "test" || at(1) == "run" && at(2) == "test"):
		return at(0)
	case at(0) == "vitest" || at(0) == "jest":
		return at(0)
	case at(0) == "npx" && (at(1) == "vitest" || at(1) == "jest"):
		return at(1)
	case at(0) == "cargo" && at(1) == "test":
		return "cargo"
	}
	return ""
}
