package pluginlog

import (
	"fmt"
	"regexp"
	"strings"
)

// Field is a declared detail key: the only keys whose value the door writes.
type Field string

// Fields is one row's detail: operational metadata only, never prompt, transcript or tool bodies.
type Fields map[Field]any

const (
	FieldAgent       Field = "agent"
	FieldAttempt     Field = "attempt"
	FieldBytes       Field = "bytes"
	FieldCall        Field = "call"
	FieldCause       Field = "cause"
	FieldChats       Field = "chats"
	FieldLeft        Field = "left"
	FieldDurMS       Field = "dur_ms"
	FieldEndpoint    Field = "endpoint"
	FieldError       Field = "error"
	FieldErrorType   Field = "error_type"
	FieldEvent       Field = "event"
	FieldFile        Field = "file"
	FieldForced      Field = "forced"
	FieldMarketplace Field = "marketplace"
	FieldOp          Field = "op"
	FieldOutcome     Field = "outcome"
	FieldPath        Field = "path"
	FieldReason      Field = "reason"
	FieldRows        Field = "rows"
	FieldRun         Field = "run"
	FieldStack       Field = "stack"
	FieldStage       Field = "stage"
	FieldState       Field = "state"
	FieldStep        Field = "step"
	FieldTarget      Field = "target"
	FieldTopic       Field = "topic"
	FieldTruncated   Field = "truncated"
)

// declared is every key above: a key left out of it loses its value.
var declared = map[Field]bool{
	FieldAgent:       true,
	FieldAttempt:     true,
	FieldBytes:       true,
	FieldCall:        true,
	FieldCause:       true,
	FieldChats:       true,
	FieldLeft:        true,
	FieldDurMS:       true,
	FieldEndpoint:    true,
	FieldError:       true,
	FieldErrorType:   true,
	FieldEvent:       true,
	FieldFile:        true,
	FieldForced:      true,
	FieldMarketplace: true,
	FieldOp:          true,
	FieldOutcome:     true,
	FieldPath:        true,
	FieldReason:      true,
	FieldRows:        true,
	FieldRun:         true,
	FieldStack:       true,
	FieldStage:       true,
	FieldState:       true,
	FieldStep:        true,
	FieldTarget:      true,
	FieldTopic:       true,
	FieldTruncated:   true,
}

// valueMaxBytes bounds one written value; a stack gets half a row.
const valueMaxBytes = 512

var (
	email  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	secret = regexp.MustCompile(`\b(sk-|gh[pousr]_|xox[a-z]-|AKIA|eyJ)[A-Za-z0-9_\-.]{8,}`)
	quoted = regexp.MustCompile(`"(?:[^"\\]|\\.){65,}"`)
	plain  = regexp.MustCompile(`[^A-Za-z0-9]`)
)

// storeSecret is a secret's shape as the store is judged, stricter than the
// log lines' secret: at a real token start (group 1: the start of the text, or
// a character no token goes on with) and at least 16 characters after its
// prefix, so a word such as `task-…` or a path holding `/sk-…` is none.
var storeSecret = regexp.MustCompile(`(^|[^\p{L}\p{N}_./-])(?:sk-|gh[pousr]_|xox[a-z]-|AKIA|eyJ)[A-Za-z0-9_.-]{16,}` +
	// A GitHub token's prefix and length are no word's: one is cut after a
	// path or name separator too, as in a URL.
	`|([_./-])gh[pousr]_[A-Za-z0-9]{36,}`)

// CutStoreSecrets is text with every storeSecret replaced by with, which is
// itself a quoted shell word: a pair of quotes holding the secret alone goes
// with it. Its own output comes back unchanged.
func CutStoreSecrets(text, with string) string {
	found := storeSecret.FindAllStringSubmatchIndex(text, -1)
	if found == nil {
		return text
	}
	var out strings.Builder
	done := 0
	for _, m := range found {
		start, end := max(m[3], m[5]), m[1] // past the separator of either form
		if start > done && end < len(text) && (text[start-1] == '\'' || text[start-1] == '"') && text[end] == text[start-1] &&
			(start < 2 || text[start-2] != '\\') {
			start, end = start-1, end+1
		}
		out.WriteString(text[done:start])
		out.WriteString(with)
		done = end
	}
	out.WriteString(text[done:])
	return out.String()
}

// undeclared stands where the value of a key outside declared would.
const undeclared = "[undeclared]"

// scrub is row with every value the door may not write replaced: a home path, an address, a secret, a body, the value
// of an undeclared field.
func scrub(row Row, home string) Row {
	row.Msg = clean(row.Msg, home, valueMaxBytes)
	if row.Detail == nil {
		return row
	}
	out := Fields{}
	for name, value := range row.Detail {
		if !declared[name] {
			out[name] = undeclared
			continue
		}
		switch value := value.(type) {
		case int, int64, float64, bool:
			out[name] = value
		default:
			limit := valueMaxBytes
			if name == FieldStack {
				limit = RowMaxBytes / 2
			}
			out[name] = clean(fmt.Sprint(value), home, limit)
		}
	}
	row.Detail = out
	return row
}

// clean cuts what no log line may hold out of text and bounds it to limit bytes.
func clean(text, home string, limit int) string {
	if home != "" {
		text = strings.ReplaceAll(text, home, "~")
		text = strings.ReplaceAll(text, plain.ReplaceAllString(home, "-"), "-~") // Claude Code's encoded project directory
	}
	// A driver quotes nothing it was given, so a quoted text this long is a value from a payload or a transcript.
	text = email.ReplaceAllString(text, "[email]")
	text = secret.ReplaceAllString(text, "[secret]")
	text = quoted.ReplaceAllString(text, `"[body]"`)
	if len(text) > limit {
		text = fmt.Sprintf("%s… [%d bytes]", strings.ToValidUTF8(text[:limit], ""), len(text))
	}
	return text
}
