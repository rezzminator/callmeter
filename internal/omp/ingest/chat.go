package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/omp"
)

// chat is one ingest of one chat: its files read side by side in the order of
// time, each entry made into the events Claude Code would have fired.
type chat struct {
	*run
	feed     hookentry.Feed
	session  string
	path     string // the main transcript
	main     *source
	sources  []*source // main first
	extra    []extra   // the events the extension passed on, in time order
	journal  *omp.Journal
	queue    []func(context.Context, *callmeter.Tx) error // writes that go with the next event
	since    int64                                        // the earliest call stored, 0 none
	evals    []evalCell                                   // to parse
	restored map[string]callmeter.OmpFile                 // the places as stored
}

// payload is an event as Claude Code writes it to a hook.
type payload map[string]any

// record hands one event at time at to the hook handler, with what fed adds.
func (c *chat) record(ctx context.Context, s *source, at int64, event string, p payload, fed hookentry.Fed) error {
	p["hook_event_name"], p["session_id"], p["transcript_path"] = event, c.session, c.path
	if c.main != nil && c.main.header.Cwd != "" {
		p["cwd"] = c.main.header.Cwd
	}
	if s != nil {
		if s.agent != "" {
			p["agent_id"], p["agent_type"] = s.agent, s.agentType
		}
		if s.header.Cwd != "" {
			p["cwd"] = s.header.Cwd
		}
		if s.st.Prompt != "" && p["prompt_id"] == nil {
			p["prompt_id"] = s.st.Prompt
		}
		if s.st.Effort != "" && event != callmeter.EventSessionStart { // a start may be told before its effort is
			p["effort"] = map[string]string{"level": s.st.Effort}
		}
		if mode := c.mode(s); mode != "" {
			p["permission_mode"] = mode
		}
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encode a %s event: %w", event, err)
	}
	fed.Payload, fed.At = encoded, at
	queue, with := c.queue, fed.With
	fed.With = func(ctx context.Context, tx *callmeter.Tx) error {
		for _, write := range queue {
			if err := write(ctx, tx); err != nil {
				return err
			}
		}
		if with != nil {
			return with(ctx, tx)
		}
		return nil
	}
	if c.main != nil {
		c.feed.Attended = c.main.st.Attended
	}
	if err := c.feed.Record(ctx, fed); err != nil {
		return err
	}
	c.queue = nil
	return nil
}

// later adds a write that goes with the next event, or with the place kept.
func (c *chat) later(write func(context.Context, *callmeter.Tx) error) {
	c.queue = append(c.queue, write)
}

// mode is the permission mode s runs in: plan mode is its own, the approval
// mode the chat's.
func (c *chat) mode(s *source) string {
	if s.st.Plan {
		return "plan"
	}
	if c.main != nil {
		return c.main.st.Approval
	}
	return ""
}

// entry records what the entry at the head of s stands for.
func (c *chat) entry(ctx context.Context, s *source) error {
	e, at := s.next, s.time
	if s.line < s.st.Inherited {
		s.st.Spending.Payers.Inherit(c.accounts, e)
		s.settings(e)
		return nil
	}
	if s.st.Start != nil && !quiet(e) {
		if err := c.sessionStart(ctx, s); err != nil {
			return err
		}
	}
	open := s.st.Turns.Open
	for _, prompt := range s.st.Turns.Step(s.header.ID, e) {
		if err := c.prompt(ctx, s, prompt, open); err != nil {
			return err
		}
	}
	if e.Type == typeMessage {
		s.st.Messages++
	}
	request := s.st.Spending.Step(c.accounts, s.header, e)
	if request != nil {
		c.request(s, *request)
	}
	if s.settings(e) {
		return nil
	}
	switch {
	case e.Reply():
		return c.reply(ctx, s, e, request)
	case e.Type == "session_init":
		return c.agentStart(ctx, s, at)
	case e.Type == "credential_pin":
		if account, requests := s.st.Spending.Payers.Pin(c.accounts, e.Provider, e.Hash); account != "" && len(requests) > 0 {
			c.later(func(ctx context.Context, tx *callmeter.Tx) error { return tx.SetRequestAccount(ctx, account, requests) })
		}
	case e.Type == "model_usage":
		if strings.HasPrefix(e.Purpose, "compaction") {
			s.st.CompactMS = int64(e.Duration)
		}
	case e.Type == "compaction", e.CustomType == "shake-delta-v1":
		return c.compaction(ctx, s, e, at)
	case e.Type == "reset_boundary":
		return c.cleared(ctx, s, at)
	case e.Type == "ttsr_injection":
		for _, rule := range e.InjectedRules {
			if err := c.record(ctx, s, at, "InstructionsLoaded", payload{"load_reason": "rule_injected", "memory_type": "Rule", "file_path": rule}, hookentry.Fed{}); err != nil {
				return err
			}
		}
	case e.CustomType == "session_activation":
		// The first one follows the header; one after a prompt is a chat taken up
		// again, whether its last process said it ended or not.
		if s.agent == "" && s.st.Start == nil && s.st.Prompt != "" {
			s.st.Start = &start{At: at, Source: "resume"}
		}
	case e.CustomType == "tool_execution_start":
		s.callStart(e)
	case e.CustomType == "session_exit":
		return c.exit(ctx, s, e, at)
	case e.CustomType == "async-result":
		s.finishJobs(e)
	}
	if result := omp.ResultOf(e); result != nil {
		return c.result(ctx, s, e, result, at)
	}
	return nil
}

const typeMessage = "message"

// quiet reports whether e may stand between a chat's start and the model it
// started with.
func quiet(e *omp.Entry) bool {
	switch e.Type {
	case "model_change", "thinking_level_change", "mode_change", "credential_pin":
		return true
	}
	return e.CustomType == "session_activation"
}

// settings takes the entries that only change what later ones run under.
func (s *source) settings(e *omp.Entry) bool {
	switch e.Type {
	case "thinking_level_change":
		s.st.Effort = e.ThinkingLevel
	case "model_change":
		_, s.st.Model, _ = strings.Cut(e.Model, "/")
	case "mode_change":
		s.st.Plan = e.Mode == "plan"
	default:
		return false
	}
	return true
}

// sessionStart tells the start that waited for the chat's model. The one the
// extension told already stands.
func (c *chat) sessionStart(ctx context.Context, s *source) error {
	begun := *s.st.Start
	s.st.Start, s.st.Running, s.st.StartedAt = nil, true, begun.At
	if within(begun.At, s.st.ToldStart) {
		return nil
	}
	if begun.Source == "startup" || begun.Source == "fork" { // told before the file was there
		if near, err := c.store.SessionEventNear(ctx, c.session, callmeter.EventSessionStart, begun.At, sameEvent); near || err != nil {
			return err
		}
	}
	p := payload{"source": begun.Source, "model": s.st.Model}
	if begun.Source == "resume" && s.st.LastReply > 0 {
		s.resumed(p, begun.At)
	}
	return c.record(ctx, s, begun.At, callmeter.EventSessionStart, p, hookentry.Fed{})
}

// sameEvent is how far apart the session file and the extension may date one
// start or end of a chat, ms.
const sameEvent = 60_000

func within(a, b int64) bool { return max(a-b, b-a) < sameEvent }

// resumed adds what Claude Code's own resume says: how long the chat stood
// still, and what writing its context to the cache again will cost.
func (s *source) resumed(p payload, at int64) {
	expired := at-s.st.LastReply > s.st.TTL
	p["seconds_since_last_response"] = (at - s.st.LastReply) / 1000
	p["context_tokens"] = s.st.Context
	p["prompt_cache_likely_expired"] = expired
	if perToken, ok := callmeter.WritePriceMicros(s.st.Model, 0, 0, 0, nil, nil); ok && expired {
		p["estimated_cache_write_usd"] = perToken * float64(s.st.Context) / 1e6
	}
}

// prompt starts a turn: a UserPromptSubmit in the main chat, the start of
// another turn in a sub-agent woken by a message. open says that a turn ran
// already, which the prompt joins.
func (c *chat) prompt(ctx context.Context, s *source, prompt omp.Prompt, open bool) error {
	at := max(int64(prompt.At), s.st.EndedAt)
	if !open {
		if err := c.settle(ctx, s, at, true); err != nil {
			return err
		}
	}
	if s.agent != "" {
		return c.agentStart(ctx, s, at)
	}
	s.st.Prompt, s.st.PromptAt, s.st.Messages = prompt.ID, at, 0
	origin := prompt.Origin
	if origin == omp.OriginPerson && s.st.Attended == nil {
		s.st.Attended = callmeter.Ptr(true)
	}
	if origin != omp.OriginTask {
		// Claude Code's own rule tells a command, a person and a script apart; the
		// text is at hand where the prompt's entry is the one being read.
		if told := callmeter.PromptOrigin(prompt.Text, s.st.Attended); prompt.Text != "" && told != nil {
			origin = *told
		}
	}
	fed := hookentry.Fed{PromptBytes: &prompt.Bytes, Origin: callmeter.Ptr(origin)}
	if origin == "" {
		fed.Origin = nil
	}
	if prompt.Command != "" {
		if err := c.record(ctx, s, at, "UserPromptExpansion", payload{"command_name": prompt.Command}, fed); err != nil {
			return err
		}
	}
	p := payload{}
	if origin == omp.OriginTask {
		p["task_notification"] = true
	}
	return c.record(ctx, s, at, "UserPromptSubmit", p, fed)
}

// request queues the row of one request: an answer's, linked to its calls when
// their results come, or a side call's.
func (c *chat) request(s *source, r omp.Request) {
	row := callmeter.Request{
		RequestID: r.ID, SessionID: &c.session, TS: &r.TS, Model: present(r.Model), StopReason: present(r.StopReason),
		InputTokens: &r.Input, CacheReadTokens: &r.CacheRead, CacheCreationTokens: &r.CacheWrite,
		CacheCreation5mTokens: r.CacheWrite5m, CacheCreation1hTokens: r.CacheWrite1h,
		ContextTokens: callmeter.Ptr(r.Input + r.CacheRead + r.CacheWrite), OutputTokens: &r.Output, ThinkingTokens: r.Thinking,
		APIRequestID: present(r.APIRequestID), ConfigDir: &c.feed.Seat, SeatDir: &c.feed.Seat, AccountUUID: present(r.Account),
		AgentID: present(s.agent), PromptID: present(s.st.Prompt), QuerySource: present(r.Purpose),
	}
	if r.CostMicros != nil {
		row.CostMicros, row.CostSource = r.CostMicros, callmeter.Ptr(callmeter.CostSourceOmp)
	}
	if r.Purpose != "" {
		c.later(func(ctx context.Context, tx *callmeter.Tx) error {
			if r.Purpose == omp.PurposeDiscarded {
				if err := tx.DropDiscarded(ctx, row); err != nil {
					return err
				}
			}
			return tx.PutSideCall(ctx, row)
		})
		return
	}
	row.QuerySource = callmeter.Ptr(querySource(s))
	row.Source, row.Pending = callmeter.Ptr(callmeter.SourceHook), callmeter.Ptr(false)
	for range s.next.Message.ProviderRetries {
		row.Iterations = append(row.Iterations, callmeter.Iteration{Seq: len(row.Iterations), Type: "provider_retry", Model: r.Model})
	}
	c.later(func(ctx context.Context, tx *callmeter.Tx) error { return tx.SettleRequest(ctx, row, nil, 0) })
	s.st.Tokens += r.Input + r.CacheRead + r.CacheWrite + r.Output
	s.st.LastReply, s.st.Context = r.TS, r.Input+r.CacheRead+r.CacheWrite+r.Output
	switch {
	case r.CacheWrite1h != nil && *r.CacheWrite1h > 0:
		s.st.TTL = 3_600_000
	case r.CacheWrite > 0:
		s.st.TTL = 300_000
	}
}

// querySource is what Claude Code's ledger calls a request of the conversation.
func querySource(s *source) string {
	if s.agent == "" {
		return "repl_main_thread"
	}
	return "agent:" + s.agentType
}

// reply takes an answer: its calls wait for their results, and an answer that
// calls none ends the turn.
func (c *chat) reply(ctx context.Context, s *source, e *omp.Entry, request *omp.Request) error {
	m := e.Message
	if err := c.cutCalls(ctx, s, s.time, true); err != nil {
		return err
	}
	if s.agent != "" && !s.st.Running {
		if err := c.agentStart(ctx, s, s.time); err != nil {
			return err
		}
	}
	s.st.Failed = nil
	if effort := m.RequestControls.Effort.Tail; effort != "" {
		s.st.Effort = effort
	}
	if m.Model != "" {
		s.st.Model = m.Model
	}
	s.st.APIMS += int64(m.Duration)
	for _, retry := range m.ProviderRetries {
		s.st.RetryMS += int64(retry.DelayMS)
	}
	calls := m.Calls()
	s.st.ToolUses += int64(len(calls))
	for _, call := range calls {
		waiting := openCall{Line: s.line, At: s.time, Start: s.st.Early[call.ID]}
		delete(s.st.Early, call.ID)
		if s.st.Calls == nil {
			s.st.Calls = map[string]openCall{}
		}
		s.st.Calls[call.ID] = waiting
	}
	if !omp.EndsTurn(m.StopReason) {
		return nil
	}
	switch m.StopReason {
	case "error":
		s.st.Failed = &failed{At: s.time, Kind: m.ErrorKind(), Prompt: s.st.Prompt}
	case "aborted":
		if s.agent != "" {
			return c.agentStop(ctx, s, s.time, nil)
		}
		s.st.EndedAt = s.time
	default:
		text := omp.TextOf(m.Content)
		if s.agent != "" {
			return c.agentStop(ctx, s, s.time, &text)
		}
		return c.turnEnd(ctx, s, s.time, text, e.ID)
	}
	return nil
}

// settle ends what the turn before at left open: calls that never got a
// result (cutCalls), and an answer that failed with no retry behind it.
func (c *chat) settle(ctx context.Context, s *source, at int64, over bool) error {
	if err := c.cutCalls(ctx, s, at, over); err != nil {
		return err
	}
	last := s.st.Failed
	if last == nil {
		return nil
	}
	s.st.Failed, s.st.EndedAt = nil, last.At
	if s.agent != "" {
		return c.agentStop(ctx, s, last.At, nil)
	}
	return c.record(ctx, s, last.At, callmeter.EventStopFailure, payload{"error": last.Kind, "prompt_id": last.Prompt}, hookentry.Fed{})
}

// turnEnd is the main chat's Stop, with the turn's length and the chat's cost
// so far.
func (c *chat) turnEnd(ctx context.Context, s *source, at int64, text, entry string) error {
	tasks := int64(0)
	background := []map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(s.st.Jobs)) {
		background = append(background, map[string]string{"id": id, "type": s.st.Jobs[id], "status": "running"})
		if s.st.Jobs[id] == "task" {
			tasks++
		}
	}
	turn := callmeter.TurnDuration{EntryID: s.header.ID + ":" + entry, TS: at, PromptID: s.st.Prompt,
		MessageCount: callmeter.Ptr(s.st.Messages), BackgroundAgents: &tasks}
	if s.st.PromptAt > 0 {
		turn.DurationMS = callmeter.Ptr(at - s.st.PromptAt)
	}
	s.st.EndedAt = at
	c.later(func(ctx context.Context, tx *callmeter.Tx) error {
		return tx.PutMarks(ctx, c.session, "", c.feed.Seat, at, callmeter.TranscriptMarks{TurnDurations: []callmeter.TurnDuration{turn}})
	})
	c.cost(at)
	return c.record(ctx, s, at, callmeter.EventStop, payload{"last_assistant_message": text, "background_tasks": background}, hookentry.Fed{})
}

// cost queues the chat's running cost, as Claude Code writes its cost-state at
// a turn's end.
func (c *chat) cost(at int64) {
	var api, retry, tool int64
	for _, s := range c.sources {
		api, retry, tool = api+s.st.APIMS, retry+s.st.RetryMS, tool+s.st.ToolMS
	}
	started := int64(c.main.header.Timestamp)
	state := callmeter.CostState{APIMS: &api, APINoRetryMS: callmeter.Ptr(max(api-retry, 0)), ToolMS: &tool,
		WallMS: callmeter.Ptr(at - started), Started: &started}
	c.later(func(ctx context.Context, tx *callmeter.Tx) error {
		cost, err := tx.OmpSessionCost(ctx, c.session, state)
		if err != nil {
			return err
		}
		return tx.PutMarks(ctx, c.session, "", c.feed.Seat, at, callmeter.TranscriptMarks{Cost: cost})
	})
}

// agentStart is a SubagentStart, under the prompt the main chat runs. An agent
// that runs already is only given a message.
func (c *chat) agentStart(ctx context.Context, s *source, at int64) error {
	if s.agent == "" || s.st.Running {
		return nil
	}
	s.st.Running = true
	s.st.Prompt, s.st.PromptAt, s.st.Messages = c.main.st.Prompt, at, 0
	begun := callmeter.Agent{AgentID: s.agent, ParentToolUseID: present(s.parentCall), Model: present(s.st.Model), TranscriptPath: present(s.path)}
	return c.record(ctx, s, at, callmeter.EventSubagentStart, payload{}, hookentry.Fed{With: func(ctx context.Context, tx *callmeter.Tx) error {
		return tx.UpsertAgent(ctx, begun, callmeter.FillEmpty)
	}})
}

// agentStop is a SubagentStop; text is its last message, nil for an agent that
// was cut off.
func (c *chat) agentStop(ctx context.Context, s *source, at int64, text *string) error {
	if !s.st.Running {
		return nil
	}
	s.st.Running, s.st.EndedAt = false, at
	p := payload{"agent_transcript_path": s.path}
	if text != nil {
		p["last_assistant_message"] = *text
	}
	if len(s.st.Jobs) > 0 {
		background := []map[string]string{}
		for _, id := range slices.Sorted(maps.Keys(s.st.Jobs)) {
			background = append(background, map[string]string{"id": id, "type": s.st.Jobs[id], "status": "running"})
		}
		p["background_tasks"] = background
	}
	return c.record(ctx, s, at, callmeter.EventSubagentStop, p,
		hookentry.Fed{Totals: callmeter.AgentTotals{TotalTokens: s.st.Tokens, ToolUses: s.st.ToolUses, Model: s.st.Model, Final: true}})
}

// compaction is a compaction or a shake: Claude Code's two events around it,
// and the row its transcript would give.
func (c *chat) compaction(ctx context.Context, s *source, e *omp.Entry, at int64) error {
	told := omp.CompactionOf(e)
	if told.Trigger == "" && (s.agent != "" || s.st.Turns.Open) {
		told.Trigger = "auto" // nobody types a command in the middle of a turn
	}
	mark := callmeter.Compaction{EntryID: s.header.ID + ":" + e.ID, TS: at, Trigger: told.Trigger, PreTokens: told.Before, PostTokens: told.After}
	if told.Before != nil && told.After != nil {
		s.st.Dropped += max(*told.Before-*told.After, 0)
		mark.CumulativeDroppedTokens = callmeter.Ptr(s.st.Dropped)
	}
	began := at
	if e.Type == "compaction" && s.st.CompactMS > 0 {
		mark.DurationMS = callmeter.Ptr(s.st.CompactMS)
		began, s.st.CompactMS = at-s.st.CompactMS, 0
	}
	c.later(func(ctx context.Context, tx *callmeter.Tx) error {
		return tx.PutMarks(ctx, c.session, s.agent, c.feed.Seat, at, callmeter.TranscriptMarks{Compactions: []callmeter.Compaction{mark}})
	})
	p := func() payload {
		if told.Trigger == "" {
			return payload{}
		}
		return payload{"trigger": told.Trigger}
	}
	if err := c.record(ctx, s, began, "PreCompact", p(), hookentry.Fed{}); err != nil {
		return err
	}
	return c.record(ctx, s, at, "PostCompact", p(), hookentry.Fed{})
}

// cleared is /clear: omp goes on in the same file, where Claude Code ends the
// chat and starts another.
func (c *chat) cleared(ctx context.Context, s *source, at int64) error {
	if err := c.settle(ctx, s, at, true); err != nil || s.agent != "" {
		return err
	}
	if err := c.end(ctx, s, at, "clear"); err != nil {
		return err
	}
	s.st.Start = &start{At: at, Source: "clear"}
	return c.sessionStart(ctx, s)
}

// exit is the end of the process a chat or an agent ran in.
func (c *chat) exit(ctx context.Context, s *source, e *omp.Entry, at int64) error {
	if err := c.settle(ctx, s, at, false); err != nil {
		return err
	}
	if s.agent != "" {
		s.st.Jobs = nil
		return c.agentStop(ctx, s, at, nil)
	}
	return c.end(ctx, s, at, exitReason(e))
}

func (c *chat) end(ctx context.Context, s *source, at int64, reason string) error {
	if !s.st.Running {
		return nil
	}
	s.st.Running, s.st.Jobs, s.st.Turns.Open = false, nil, false
	c.cost(at)
	if reason != "clear" && within(at, s.st.ToldEnd) {
		return nil
	}
	s.st.EndAt = at
	return c.record(ctx, s, at, callmeter.EventSessionEnd, payload{"reason": reason}, hookentry.Fed{})
}

// exitReason is how omp's process went, in a word: exit for one that was
// closed, a signal's name, or crash.
func exitReason(e *omp.Entry) string {
	var exit struct {
		Reason string `json:"reason"`
		Kind   string `json:"kind"`
	}
	_ = json.Unmarshal(e.Data, &exit) // of another shape: an exit all the same
	switch exit.Kind {
	case "signal":
		return strings.ToLower(exit.Reason)
	case "fatal":
		return "crash"
	}
	return "exit"
}

// finishJobs drops the jobs a message says are done.
func (s *source) finishJobs(e *omp.Entry) {
	var details struct {
		Jobs []struct {
			ID string `json:"jobId"`
		} `json:"jobs"`
	}
	_ = json.Unmarshal(e.Details, &details) // of another shape: the job's own result still ends it
	for _, job := range details.Jobs {
		delete(s.st.Jobs, job.ID)
	}
}

func present(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// evalCell is an Eval cell as a call the command parser reads.
type evalCell struct {
	cmdparse.Call          // Command: the script, "" for JavaScript
	shell         []string // the command lines it runs
}

// parseEvals stores the files and programs of the Eval cells read, in one
// python3 run: the parser that reads the Python snippets of Bash, and the
// command lines a cell runs as those of Bash. The code is not stored, so this is
// its one parse; neither are the literals in it.
func (c *chat) parseEvals(ctx context.Context) error {
	if len(c.evals) == 0 {
		return nil
	}
	cells := c.evals
	c.evals = nil
	scripts := make([]cmdparse.Call, len(cells))
	for i, cell := range cells {
		scripts[i] = cell.Call
	}
	parsed, err := cmdparse.ParseBatch(ctx, scripts, nil)
	if err != nil {
		return fmt.Errorf("parse the eval cells of %s: %w", c.session, err)
	}
	line := func(cell, n int) string { return fmt.Sprintf("%s %d", cells[cell].ID, n) }
	var lines []cmdparse.Call
	rows := make([][]callmeter.CommandPart, len(cells))
	runners := make([]string, len(cells))
	for i := range cells {
		cell := &cells[i]
		for _, part := range parsed[cell.ID] {
			if part.Lang == cmdparse.LangPython { // else the shell line the cell was wrapped in
				part.Args = nil
				rows[i] = append(rows[i], report.StorePart(part))
				cell.shell = append(cell.shell, part.Shell...)
			}
		}
		for n, text := range cell.shell {
			if runners[i] == "" {
				runners[i] = callmeter.TestRunnerOf(text)
			}
			if text, err = storedCommand(text); err != nil {
				c.warn(fmt.Errorf("a command of eval cell %s: %w", cell.ID, err))
				continue
			}
			lines = append(lines, cmdparse.Call{ID: line(i, n), Command: text, Cwd: cell.Cwd, Home: cell.Home})
		}
	}
	if parsed, err = cmdparse.ParseBatch(ctx, lines, nil); err != nil {
		return fmt.Errorf("parse the commands of the eval cells of %s: %w", c.session, err)
	}
	for i, cell := range cells {
		for n := range cell.shell {
			for _, part := range parsed[line(i, n)] {
				rows[i] = append(rows[i], report.StorePart(part))
			}
		}
		for seq := range rows[i] {
			rows[i][seq].Seq = seq
		}
		c.later(func(ctx context.Context, tx *callmeter.Tx) error {
			if runners[i] != "" {
				if err := tx.UpsertCall(ctx, callmeter.Call{ToolUseID: cell.ID, TestRunner: &runners[i]}, callmeter.FillEmpty); err != nil {
					return err
				}
			}
			return tx.ReplaceCommandParts(ctx, cell.ID, rows[i])
		})
	}
	return nil
}

// storedCommand is a command as the store may hold it: no content, no secret.
func storedCommand(command string) (string, error) {
	input, err := json.Marshal(payload{"command": command})
	if err != nil {
		return "", err
	}
	kept, err := callmeter.SanitizeInput("Bash", input)
	if err != nil {
		return "", err
	}
	return callmeter.BashCommand(json.RawMessage(kept))
}

// keep stores what waits, and the place each file was read to: what comes
// before it is never read again.
func (c *chat) keep(ctx context.Context) error {
	if err := c.parseEvals(ctx); err != nil {
		return err
	}
	places := make([]callmeter.OmpFile, 0, len(c.sources))
	var failed error
	for _, s := range c.sources {
		place, err := s.place(c.session)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		if place != c.restored[place.ID] {
			places = append(places, place)
		}
	}
	if failed != nil {
		return failed
	}
	if len(places) == 0 && len(c.queue) == 0 {
		return nil
	}
	if err := c.store.Batch(ctx, func(tx *callmeter.Tx) error {
		for _, write := range c.queue {
			if err := write(ctx, tx); err != nil {
				return err
			}
		}
		for _, place := range places {
			if err := tx.PutOmpFile(ctx, place); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, place := range places {
		c.restored[place.ID] = place
	}
	c.queue = nil
	return nil
}
