package ingest

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/omp"
)

// callStart takes the entry omp writes as a tool starts, before or after the
// answer that called it.
func (s *source) callStart(e *omp.Entry) {
	var begun struct {
		CallID    string   `json:"toolCallId"`
		StartedAt omp.Time `json:"startedAt"`
	}
	if json.Unmarshal(e.Data, &begun) != nil || begun.CallID == "" {
		return
	}
	at := int64(begun.StartedAt)
	if at == 0 {
		at = s.time
	}
	waiting, known := s.st.Calls[begun.CallID]
	if !known {
		if s.st.Early == nil {
			s.st.Early = map[string]int64{}
		}
		s.st.Early[begun.CallID] = at
		return
	}
	waiting.Start = at
	s.st.Calls[begun.CallID] = waiting
}

// running tells the calls that still run as this ingest ends, a PreToolUse
// each, and in a file long left alone those that never began. A call whose
// result was read too is told by that alone: it holds the start.
func (c *chat) running(ctx context.Context) error {
	for _, s := range c.sources {
		left := clock.Real.Now().UnixMilli()-s.time > callmeter.QuietAfter.Milliseconds()
		for _, id := range slices.Sorted(maps.Keys(s.st.Calls)) {
			waiting := s.st.Calls[id]
			if waiting.Told || waiting.Start == 0 && !left {
				continue
			}
			call, answer, err := s.issued(id, waiting)
			if err != nil {
				return err
			}
			at := waiting.Start
			if at == 0 {
				at = waiting.At
			}
			fed := hookentry.Fed{With: func(ctx context.Context, tx *callmeter.Tx) error {
				if answer == nil {
					return nil
				}
				request := omp.RequestID(s.header.ID, answer)
				if err := tx.UpsertCall(ctx, callmeter.Call{ToolUseID: id, RequestID: &request}, callmeter.FillEmpty); err != nil {
					return err
				}
				return tx.RecountRequest(ctx, request)
			}}
			if err := c.record(ctx, s, at, "PreToolUse",
				payload{"tool_name": omp.ToolName(call.Name), "tool_use_id": id, "tool_input": call.Input(s.header.Cwd, nil)}, fed); err != nil {
				return err
			}
			c.seen(at)
			waiting.Told = true
			s.st.Calls[id] = waiting
		}
	}
	return nil
}

// seen widens the time whose Bash calls are parsed once the events are in.
func (c *chat) seen(at int64) {
	if c.since == 0 || at < c.since {
		c.since = at
	}
}

// issued is the call id and the answer that made it, read again from its line.
func (s *source) issued(id string, waiting openCall) (omp.Call, *omp.Entry, error) {
	raw, err := s.lineAt(waiting.Line)
	if err != nil {
		return omp.Call{}, nil, err
	}
	answer, err := omp.ParseEntry(raw)
	if err != nil || answer == nil || !answer.Reply() {
		return omp.Call{ID: id}, nil, err
	}
	for _, call := range answer.Message.Calls() {
		if call.ID == id {
			return call, answer, nil
		}
	}
	return omp.Call{ID: id}, answer, nil
}

// result takes a call's result: PostToolUse or PostToolUseFailure, then the
// PostToolBatch that names the request behind the call and what the model was
// given. A call that went to the background gets a second one from its job.
func (c *chat) result(ctx context.Context, s *source, e *omp.Entry, r *omp.Result, at int64) error {
	job := e.CustomType == "job_result"
	waiting, known := s.st.Calls[r.CallID]
	call := omp.Call{ID: r.CallID, Name: r.Name}
	var answer *omp.Entry
	if known {
		var err error
		if call, answer, err = s.issued(r.CallID, waiting); err != nil {
			return err
		}
	}
	call.Name = r.Name
	input := call.Input(s.header.Cwd, r)
	began := waiting.Start
	if began == 0 {
		began = waiting.At
	}
	tool := omp.ToolName(r.Name)
	p := payload{"tool_name": tool, "tool_use_id": r.CallID}
	if known {
		p["tool_input"] = input
	}
	if began > 0 {
		took := max(at-began, 0)
		if job && r.Details.WallTimeMS != nil { // its result may be written long after it ended
			took = int64(*r.Details.WallTimeMS)
		}
		p["duration_ms"] = took
		s.st.ToolMS += took - waiting.Took // a job's result counts what its call already did
		waiting.Took = took
	} else {
		began = at
	}
	c.seen(began)
	event := "PostToolUse"
	if r.IsError {
		event = "PostToolUseFailure"
		p["error"] = r.Failure()
		if r.Interrupted() {
			p["is_interrupt"] = true
		}
	} else {
		p["tool_response"] = r.Response(c.path)
	}
	first, others := c.changed(s, r, input, began, at)
	commits := commitsOf(call, r)
	fed := hookentry.Fed{
		Amend: func(row *callmeter.Call) {
			if r.IsError {
				row.BytesReal = callmeter.Ptr(int64(len(omp.TextOf(r.Content))))
			}
			if answer == nil && !job { // no batch follows: its request is not known
				row.BytesDelivered = callmeter.Ptr(int64(len(omp.TextOf(r.Content))))
			}
			if len(commits) > 0 {
				row.CommitBranch, row.CommitSHA = &commits[0].Branch, &commits[0].SHA
			}
			if r.Name == "read" && row.FilePath != nil {
				row.FileBytes = r.Details.FileSize
			}
			if r.Name != "edit" && r.Name != "write" {
				return
			}
			row.LinesAdded, row.LinesRemoved = nil, nil
			if first != nil {
				row.FilePath, row.FileBytes, row.FileBytesBefore = &first.Path, first.After, first.Before
				row.LinesAdded, row.LinesRemoved = first.Added, first.Removed
			}
		},
		With: func(ctx context.Context, tx *callmeter.Tx) error {
			if len(commits) > 1 {
				if err := tx.PutCallCommits(ctx, r.CallID, began, commits[1:]); err != nil {
					return err
				}
			}
			if len(others) == 0 {
				return nil
			}
			return tx.PutCallFiles(ctx, r.CallID, began, others)
		},
	}
	if err := c.record(ctx, s, at, event, p, fed); err != nil {
		return err
	}
	if known && !job {
		c.eval(call, s.header.Cwd)
	}
	if job {
		delete(s.st.Calls, r.CallID)
		if r.Details.Async != nil {
			delete(s.st.Jobs, r.Details.Async.JobID)
		}
		return nil
	}
	if answer == nil {
		return nil
	}
	usage := usageOf(s.header, answer)
	content := r.Content
	if len(content) == 0 {
		content = json.RawMessage("null")
	}
	if err := c.record(ctx, s, at, "PostToolBatch",
		payload{"tool_calls": []payload{{"tool_name": tool, "tool_use_id": r.CallID, "tool_response": content}}}, hookentry.Fed{Usage: &usage}); err != nil {
		return err
	}
	if !r.Running() {
		delete(s.st.Calls, r.CallID)
		return nil
	}
	if s.st.Jobs == nil {
		s.st.Jobs = map[string]string{}
	}
	s.st.Jobs[r.Details.Async.JobID] = r.Details.Async.Type
	waiting.Background = true
	s.st.Calls[r.CallID] = waiting
	return nil
}

// usageOf is an answer's request as the batch of its calls names it; its row
// holds the rest already.
func usageOf(header omp.Header, answer *omp.Entry) callmeter.RequestUsage {
	return callmeter.RequestUsage{MessageID: omp.RequestID(header.ID, answer), NoUsage: true,
		TS: int64(answer.Timestamp), Model: answer.Message.Model, APIRequestID: answer.Message.RequestID}
}

// changed are the files a call changed: the one its own row names, for an edit
// or a write, and the others.
func (c *chat) changed(s *source, r *omp.Result, input json.RawMessage, began, at int64) (first *omp.FileChange, others []callmeter.CallFile) {
	changes := r.Changes(input)
	if len(changes) == 0 && r.Details.ChangesOmitted == 0 {
		return nil, nil
	}
	if c.journal == nil {
		c.journal = omp.ReadJournal(c.path)
	}
	if r.Details.ChangesOmitted > 0 {
		changes = c.journal.Omitted(changes, s.agent, began, at)
	}
	for i := range changes {
		c.journal.Fill(&changes[i], s.agent, began, at)
	}
	if r.Name == "write" && len(changes) > 0 && changes[0].After == nil {
		var written struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(input, &written) == nil {
			changes[0].After = callmeter.Ptr(int64(len(written.Content)))
		}
	}
	if (r.Name == "edit" || r.Name == "write") && len(changes) > 0 {
		first, changes = &changes[0], changes[1:]
	}
	for _, change := range changes {
		others = append(others, callmeter.CallFile{Tool: change.Tool, Path: change.Path, Bytes: change.After, BytesBefore: change.Before,
			LinesAdded: change.Added, LinesRemoved: change.Removed})
	}
	return first, others
}

// committed is a call that may have committed: git itself, or the commit
// helper of an eval cell. The summary git prints is what proves it.
var committed = regexp.MustCompile(`(?s)\bgit\b.*\bcommit\b|\bcommit\(`)

// unquoted undoes what Python's repr does to a text that is a cell's last
// expression: its line ends are two characters, and a quote opens it.
var unquoted = strings.NewReplacer(`\n`, "\n", "\n'[", "\n[", "\n\"[", "\n[")

// commitsOf lists the commits a Bash or Eval call made, each once: git's
// summaries in what the model was given and, for a cell, in the output of the
// commands it ran, which it may not have printed.
func commitsOf(call omp.Call, r *omp.Result) []callmeter.Commit {
	if r.Name != "bash" && r.Name != "eval" {
		return nil
	}
	var text string
	if committed.Match(call.Args) {
		text = omp.TextOf(r.Content)
		if r.Name == "eval" {
			text += unquoted.Replace("\n" + text)
		}
	}
	for _, cell := range r.Details.Cells {
		for _, event := range cell.Events {
			if event.Op == "run" && committed.MatchString(event.Cmd) {
				text += "\n" + event.Output
			}
		}
	}
	var commits []callmeter.Commit
	for _, commit := range callmeter.CommitsIn(text) {
		if !slices.Contains(commits, commit) {
			commits = append(commits, commit)
		}
	}
	return commits
}

// evalEnd ends the script an Eval cell is parsed as; no Python line reads so.
const evalEnd = "CALLMETER_EVAL_CELL_END"

// eval leaves an Eval cell for the parser (parseEvals): a Python one as the
// script it is, of a JavaScript one the command lines.
func (c *chat) eval(call omp.Call, cwd string) {
	var cell struct {
		Language string `json:"language"`
		Code     string `json:"code"`
	}
	again := slices.ContainsFunc(c.evals, func(cell evalCell) bool { return cell.ID == call.ID })
	if call.Name != "eval" || cwd == "" || again || json.Unmarshal(call.Args, &cell) != nil {
		return
	}
	script := evalCell{Call: cmdparse.Call{ID: call.ID, Cwd: cwd, Home: c.getenv("HOME")}}
	switch cell.Language {
	case "py", "python":
		script.Command = "python3 - <<'" + evalEnd + "'\n" + cell.Code + "\n" + evalEnd + "\n"
	default:
		script.shell = jsShells(cell.Code)
	}
	c.evals = append(c.evals, script)
}

// cutCalls ends, at the time the chat went on or stopped, each call that never
// got its result: the process or the person cut it off. A dying process may
// still write the result behind its own exit: over is false there.
func (c *chat) cutCalls(ctx context.Context, s *source, at int64, over bool) error {
	for _, id := range slices.Sorted(maps.Keys(s.st.Calls)) {
		waiting := s.st.Calls[id]
		if waiting.Background {
			continue
		}
		cut := waiting.Cut
		waiting.Cut = true
		s.st.Calls[id] = waiting
		if over {
			delete(s.st.Calls, id)
		}
		if cut {
			continue
		}
		call, answer, err := s.issued(id, waiting)
		if err != nil {
			return err
		}
		c.eval(call, s.header.Cwd)
		fed := hookentry.Fed{Amend: func(row *callmeter.Call) {
			row.Error, row.BytesReal = callmeter.Ptr(callmeter.OutcomeRejectedByUser), callmeter.Ptr(int64(0))
			if answer != nil {
				row.RequestID = callmeter.Ptr(omp.RequestID(s.header.ID, answer))
			}
		}, With: func(ctx context.Context, tx *callmeter.Tx) error {
			if answer == nil {
				return nil
			}
			return tx.RecountRequest(ctx, omp.RequestID(s.header.ID, answer))
		}}
		p := payload{"tool_name": omp.ToolName(call.Name), "tool_use_id": id, "tool_input": call.Input(s.header.Cwd, nil), "error": "", "is_interrupt": true}
		ended := waiting.At // one that never ran ended with its answer
		if waiting.Start > 0 {
			ended = at
			p["duration_ms"] = max(at-waiting.Start, 0)
		}
		c.seen(waiting.At)
		if err := c.record(ctx, s, ended, "PostToolUseFailure", p, fed); err != nil {
			return err
		}
	}
	return nil
}
