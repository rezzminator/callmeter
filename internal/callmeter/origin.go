package callmeter

import (
	"regexp"
	"strings"
)

// The origin of a prompt (events.origin, turns.origin); NULL when it cannot be
// told.
const (
	OriginPerson  = "person"
	OriginTask    = "task"    // a finished background task or another agent's message
	OriginCommand = "command" // a slash command
	OriginScript  = "script"  // a chat nobody attends
)

// taskMarks open a prompt Claude Code submits for a task or an agent.
var taskMarks = []string{"<task-notification", "<agent-message", "<cross-session-message", "<teammate-message"}

// slashCommand is a typed slash command: a path has a second slash.
var slashCommand = regexp.MustCompile(`^/[A-Za-z0-9_:-]+(\s|$)`)

// PromptOrigin classifies a prompt by the harness's own marks at its head and
// by whether its chat is attended (Attended); nil when neither says.
func PromptOrigin(prompt string, attended *bool) *string {
	for _, mark := range taskMarks {
		if strings.HasPrefix(prompt, mark) {
			return Ptr(OriginTask)
		}
	}
	switch {
	case attended != nil && !*attended:
		return Ptr(OriginScript)
	case strings.HasPrefix(prompt, "<command-message>"), strings.HasPrefix(prompt, "<command-name>"), slashCommand.MatchString(prompt):
		return Ptr(OriginCommand)
	case attended == nil, strings.HasPrefix(prompt, "<"):
		return nil
	}
	return Ptr(OriginPerson)
}

// Attended reads CLAUDE_CODE_ENTRYPOINT: true for an interactive chat, false
// for a headless or SDK one, nil for an unset or unknown value.
func Attended(entrypoint string) *bool {
	switch entrypoint {
	case "cli", "claude-vscode", "claude-desktop":
		return Ptr(true)
	case "sdk-cli", "sdk-ts", "sdk-py", "mcp", "claude-code-github-action":
		return Ptr(false)
	}
	return nil
}
