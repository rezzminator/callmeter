package callmeter

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"
)

// verdictWords is the one list of words a sub-agent's last message may open
// with; agents.verdict holds one of them or VerdictUnstated, never other text.
var verdictWords = []string{
	"DONE", "PARTIAL", "BLOCKED", "PASS", "FIXED", "FAIL", "REVIEWED", "BUILT", "QUESTION", "CLEAN",
	"APPROVED", "REJECTED", "STOP",
}

// VerdictUnstated is the verdict of a message that opens with no listed word.
const VerdictUnstated = "unstated"

// Verdict is the verdict of the JSON string message: the listed word opening
// its first non-empty line, else its last one; VerdictUnstated when neither
// does; nil for no message (absent, not a string, or blank).
func Verdict(message json.RawMessage) *string {
	var text string
	if json.Unmarshal(message, &text) != nil {
		return nil
	}
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
	if len(lines) == 0 {
		return nil
	}
	for _, line := range []string{lines[0], lines[len(lines)-1]} {
		if word := verdictWord(line); word != "" {
			return &word
		}
	}
	return Ptr(VerdictUnstated)
}

// verdictWord is the listed word line opens with, past markdown marks and a
// leading `Verdict:` or `RESULT:`; "" for none.
func verdictWord(line string) string {
	const marks = "#*_`>~-[]() \t\r"
	line = strings.TrimLeft(line, marks)
	for _, label := range []string{"VERDICT", "Verdict", "RESULT"} {
		if rest, ok := strings.CutPrefix(line, label); ok {
			line = strings.TrimLeft(rest, marks+":")
			break
		}
	}
	end := strings.IndexFunc(line, func(r rune) bool { return !unicode.IsLetter(r) })
	if end >= 0 {
		line = line[:end]
	}
	if slices.Contains(verdictWords, line) {
		return line
	}
	return ""
}
