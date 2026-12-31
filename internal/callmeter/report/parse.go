package report

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
)

// ParseBatchSize is how many Bash calls one cmdparse.ParseBatch (one python3
// process) takes.
const ParseBatchSize = 200

const statusOK = cmdparse.StatusOK

// ParseSummary counts what one EnsureParsed run did.
type ParseSummary struct {
	Parsed          int // calls whose parts were cached
	SkippedRelative int // calls left unparsed for a relative or missing cwd
	SkippedNoInput  int // calls left unparsed for an input without a readable command
}

// EnsureParsed parses every Bash call that has no command_parts rows from
// this parser (cmdparse.Version), a python-error part at every run, or a
// python-unavailable part only when python3 resolves at this run. It caches
// parts, replacing an older parser's; a parser error adds a parse fault with
// its message. home is where
// a leading `~` expands (runtime.Paths.Home: the commands ran as this user). A
// call whose cwd is not absolute stays unparsed (cmdparse refuses it) and is
// counted, as is one whose stored input is not JSON or carries no command.
func EnsureParsed(
	ctx context.Context,
	store *callmeter.Store,
	home string,
	runner cmdparse.PythonRunner,
) (ParseSummary, error) {
	return parseCalls(ctx, store, home, runner, parseScope{})
}

// EnsureParsedIn is EnsureParsed over the calls in f's window and chat alone:
// every part a topic filtered by f reads.
func EnsureParsedIn(ctx context.Context, store *callmeter.Store, home string, f Filter) (ParseSummary, error) {
	narrow := parseScope{session: f.Session}
	if !f.Since.IsZero() {
		narrow.since = f.Since.UnixMilli()
	}
	return parseCalls(ctx, store, home, nil, narrow)
}

// ParseCall parses the one Bash call toolUseID, as EnsureParsed would.
func ParseCall(ctx context.Context, store *callmeter.Store, home, toolUseID string) error {
	_, err := parseCalls(ctx, store, home, nil, parseScope{only: toolUseID})
	return err
}

// ParseOld is EnsureParsed over limit calls at most (0 for all), each written
// by write; left is the calls still to parse.
func ParseOld(
	ctx context.Context, store *callmeter.Store, home string, limit int,
	write func(context.Context, func(*callmeter.Tx) error) error,
) (summary ParseSummary, left int, err error) {
	summary, err = parseCalls(ctx, store, home, nil, parseScope{limit: limit, write: write, left: &left, grouped: true})
	return summary, left, err
}

// parseScope narrows one parse run.
type parseScope struct {
	only    string // one tool_use_id; "" every call
	since   int64  // calls with a ts at or after it, Unix ms; 0 every call
	session string // calls of that chat; "" every chat
	limit   int    // 0 no limit
	write   func(context.Context, func(*callmeter.Tx) error) error
	left    *int // set to the calls the limit left
	// grouped writes a parse batch together, in as few short writes as it takes.
	grouped bool
}

func parseCalls(
	ctx context.Context, store *callmeter.Store, home string, runner cmdparse.PythonRunner, narrow parseScope,
) (ParseSummary, error) {
	var summary ParseSummary
	type pending struct {
		call      cmdparse.Call
		sessionID string
		input     string // as stored when read
		ts        int64
	}
	var todo []pending
	retryUnavailable := cmdparse.PythonResolves(runner)
	retryStatuses := "?"
	args := []any{cmdparse.Version, cmdparse.StatusPythonError}
	if retryUnavailable {
		retryStatuses += ", ?"
		args = append(args, cmdparse.StatusPythonUnavailable)
	}
	one := ""
	if narrow.only != "" {
		one = " AND c.tool_use_id = ?"
		args = append([]any{narrow.only}, args...)
	}
	if narrow.session != "" {
		one += " AND c.session_id = ?"
		args = append([]any{narrow.session}, args...)
	}
	if narrow.since != 0 {
		one = " AND c.ts >= ?" + one
		args = append([]any{narrow.since}, args...)
	}
	if narrow.write == nil {
		narrow.write = store.Batch
	}
	err := query(ctx, store, "unparsed Bash calls",
		`SELECT c.tool_use_id, COALESCE(c.session_id, ''), COALESCE(c.ts, 0), COALESCE(c.input, ''), COALESCE(c.cwd, '')
		FROM calls c WHERE c.tool = 'Bash'`+one+`
		AND (NOT EXISTS (SELECT 1 FROM command_parts p WHERE p.tool_use_id = c.tool_use_id AND p.parser = ?)
		OR EXISTS (SELECT 1 FROM command_parts p WHERE p.tool_use_id = c.tool_use_id AND p.parse_status IN (`+retryStatuses+`)))
		ORDER BY c.ts, c.tool_use_id`, args,
		func(r rowSource) error {
			var p pending
			if err := r.Scan(&p.call.ID, &p.sessionID, &p.ts, &p.input, &p.call.Cwd); err != nil {
				return err
			}
			var fields struct {
				Command json.RawMessage `json:"command"`
			}
			// An input that is not JSON reads as one without a command: that
			// call stays unparsed and counted, never the run.
			badInput := p.input != "" && json.Unmarshal([]byte(p.input), &fields) != nil
			var command *string
			switch {
			case badInput || len(fields.Command) == 0 || json.Unmarshal(fields.Command, &command) != nil || command == nil:
				summary.SkippedNoInput++
			case !filepath.IsAbs(p.call.Cwd):
				summary.SkippedRelative++
			default:
				p.call.Command, p.call.Home = *command, home
				todo = append(todo, p)
			}
			return nil
		})
	if err != nil {
		return summary, err
	}
	if narrow.limit > 0 && len(todo) > narrow.limit {
		*narrow.left = len(todo) - narrow.limit
		todo = todo[:narrow.limit]
	}
	for start := 0; start < len(todo); start += ParseBatchSize {
		batch := todo[start:min(start+ParseBatchSize, len(todo))]
		calls := make([]cmdparse.Call, len(batch))
		for i, p := range batch {
			calls[i] = p.call
		}
		parsed, err := cmdparse.ParseBatch(ctx, calls, runner)
		if err != nil {
			return summary, fmt.Errorf(
				"callmeter report: parse batch of %d calls from %s: %w",
				len(calls),
				calls[0].ID,
				err,
			)
		}
		// A report writes each call alone; a backfill writes a parse batch at
		// once and pauses after it.
		together := 1
		if narrow.grouped {
			together = len(batch)
		}
		for group := range slices.Chunk(batch, together) {
			// A group ends its write early once ShortWrite is up: a hook waits
			// for the lock behind it.
			written, _, err := callmeter.WriteBatches(ctx, narrow.write, group,
				func(tx *callmeter.Tx, p pending) (int64, int64, error) {
					// The parse ran outside this transaction: a call redacted,
					// started again or pruned since is left to the next parse,
					// never given parts of text the store no longer holds.
					same, err := tx.CallStillReads(ctx, p.call.ID, p.input, p.call.Cwd)
					if err != nil {
						return 0, 0, fmt.Errorf("callmeter report: cache parts: %w", err)
					}
					if !same {
						return 0, 0, nil
					}
					return 1, 0, cacheParts(ctx, tx, p.call.ID, p.sessionID, p.ts, parsed[p.call.ID])
				})
			summary.Parsed += int(written)
			if err != nil {
				return summary, err
			}
		}
	}
	return summary, nil
}

// cacheParts stores one call's parsed parts, with a parse fault for each part
// the parser could not read.
func cacheParts(
	ctx context.Context, tx *callmeter.Tx, toolUseID, sessionID string, ts int64, parsed []cmdparse.Part,
) error {
	if err := tx.ReplaceCommandParts(ctx, toolUseID, toStoreParts(parsed)); err != nil {
		return fmt.Errorf("callmeter report: cache parts: %w", err)
	}
	for j := range parsed {
		part := &parsed[j]
		if part.Status != cmdparse.StatusError {
			continue
		}
		if err := tx.AddFault(ctx, callmeter.Fault{
			TS:        ts,
			SessionID: sessionID,
			ToolUseID: toolUseID,
			Stage:     callmeter.StageParse,
			Error:     callmeter.ParseFault(part.Seq, part.Program, part.Error),
		}); err != nil {
			return fmt.Errorf("callmeter report: record parse fault: %w", err)
		}
	}
	return nil
}

// toStoreParts converts parsed parts to rows. A call that parsed to no part
// at all (bare assignments) is cached as one empty ok part, so it is never
// parsed again.
func toStoreParts(parts []cmdparse.Part) []callmeter.CommandPart {
	if len(parts) == 0 {
		return []callmeter.CommandPart{{Seq: 0, Lang: cmdparse.LangSh, ParseStatus: statusOK, Parser: cmdparse.Version}}
	}
	out := make([]callmeter.CommandPart, len(parts))
	for i := range parts {
		out[i] = StorePart(parts[i])
	}
	return out
}

// StorePart is the row of one parsed part.
func StorePart(part cmdparse.Part) callmeter.CommandPart {
	files := make([]string, len(part.Files))
	for i, ref := range part.Files {
		files[i] = EncodeFileRef(ref)
	}
	return callmeter.CommandPart{
		Seq: part.Seq, Lang: part.Lang, Program: part.Program,
		Args: part.Args, Files: files, ParseStatus: part.Status,
		Conditional: part.Conditional, Parser: cmdparse.Version,
	}
}

// storedExists is each Existence's stored character: 0 missing, 1 present,
// ? not known (the parse-time stat failed).
var storedExists = map[cmdparse.Existence]string{
	cmdparse.ExistsNo: "0", cmdparse.ExistsYes: "1", cmdparse.ExistsUnknown: "?",
}

// EncodeFileRef is the stored form of a file reference:
// {action}\t{range}\t{exists 0|1|?}\t{path}. The path stays last, so a tab in
// a path survives.
func EncodeFileRef(ref cmdparse.FileRef) string {
	return ref.Action + "\t" + ref.Range + "\t" + storedExists[ref.Exists] + "\t" + ref.Path
}

// DecodeFileRef reads EncodeFileRef's form back; any other shape is an error
// naming the stored value.
func DecodeFileRef(s string) (cmdparse.FileRef, error) {
	fields := strings.SplitN(s, "\t", 4)
	if len(fields) == 4 {
		for exists, stored := range storedExists {
			if fields[2] == stored {
				return cmdparse.FileRef{Action: fields[0], Range: fields[1], Exists: exists, Path: fields[3]}, nil
			}
		}
	}
	return cmdparse.FileRef{}, fmt.Errorf(
		"callmeter report: stored file reference %q is not action\\trange\\texists\\tpath",
		s,
	)
}

// storedPart is one command_parts row with its call's facts.
type storedPart struct {
	callID      string
	program     string
	args        []string
	files       []cmdparse.FileRef
	conditional bool
}

// runsCommand reports whether a part is a command line's; the code of an Eval
// cell, which loadParts leaves without a program, is none.
func runsCommand(parts []storedPart) bool {
	return slices.ContainsFunc(parts, func(p storedPart) bool { return p.program != "" })
}

// loadParts reads the parts of every call the filter keeps, in call then seq
// order, keyed by call id. A stored value that does not decode costs only
// itself: args that do not decode leave the part's args unknown (its shape is
// the program alone), a files list or a file reference that does not decode
// drops those files; every other part and call is kept, and the notes count
// each kind.
func loadParts(ctx context.Context, store *callmeter.Store, f Filter) (map[string][]storedPart, []string, error) {
	where, args := f.where()
	out := map[string][]storedPart{}
	var badArgs, badFiles, badRefs int64
	err := query(ctx, store, "command parts",
		// The first part of an Eval cell in Python is its code: the files it
		// touches, and no program the model called.
		`SELECT p.tool_use_id, CASE WHEN c.tool = 'Eval' AND p.seq = 0 AND p.lang = 'python' AND COALESCE(p.args, '[]') IN ('[]', 'null')
			THEN '' ELSE COALESCE(p.program, '') END, COALESCE(p.args, '[]'), COALESCE(p.files, '[]'), p.conditional
		FROM calls c CROSS JOIN command_parts p ON c.tool_use_id = p.tool_use_id
		WHERE `+where+` ORDER BY p.tool_use_id, p.seq`, args,
		func(r rowSource) error {
			var sp storedPart
			var argsJSON, filesJSON string
			if err := r.Scan(&sp.callID, &sp.program, &argsJSON, &filesJSON, &sp.conditional); err != nil {
				return err
			}
			// Most parts name no file: the empty lists are not decoded, over
			// hundreds of thousands of rows.
			if argsJSON == "[]" {
				sp.args = []string{}
			} else if err := json.Unmarshal([]byte(argsJSON), &sp.args); err != nil {
				sp.args = nil
				badArgs++
			}
			var files []string
			if filesJSON != "[]" {
				if err := json.Unmarshal([]byte(filesJSON), &files); err != nil {
					files = nil
					badFiles++
				}
			}
			for _, encoded := range files {
				ref, err := DecodeFileRef(encoded)
				if err != nil {
					badRefs++
					continue
				}
				sp.files = append(sp.files, ref)
			}
			out[sp.callID] = append(out[sp.callID], sp)
			return nil
		})
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	if badArgs > 0 {
		notes = append(notes, fmt.Sprintf(
			"%d stored command parts have args that do not decode: args unknown, each shaped by its program alone", badArgs))
	}
	if badFiles > 0 {
		notes = append(notes, fmt.Sprintf(
			"%d stored command parts have a files list that does not decode: their files are not counted", badFiles))
	}
	if badRefs > 0 {
		notes = append(notes, fmt.Sprintf(
			"%d stored file references do not decode: those files are not counted", badRefs))
	}
	return out, notes, nil
}
