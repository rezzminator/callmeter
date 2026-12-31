package callmeter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Mode is how an upsert treats a column the caller provided.
type Mode int

const (
	// Overwrite replaces the stored value with every provided column (the hook).
	Overwrite Mode = iota
	// FillEmpty writes a provided column only where the stored value is NULL
	// (the hook events that only fill: a call's cwd after PostToolUse, a
	// call's or sub-agent's start, a sub-agent's totals and its model); a
	// missing row is inserted.
	FillEmpty
	// KeepMin keeps the smaller of the stored and the provided value, and
	// takes the provided one where the stored is NULL (agents.started). For
	// integer columns only.
	KeepMin
	// KeepMax keeps the larger of the two, the same way (agents.stopped, a
	// session's last_ts). For integer columns only.
	KeepMax
)

// PendingPrefix starts a provisional request key.
const PendingPrefix = "pending:"

// ProvisionalKey is the request key of a batch whose model message id is not
// yet on disk: pending:{first tool_use_id of the batch}.
func ProvisionalKey(firstToolUseID string) string { return PendingPrefix + firstToolUseID }

// Ptr returns a pointer to v: the way a caller marks a column as provided.
func Ptr[T any](v T) *T { return &v }

// Call is one calls row. A nil field is not provided: the upsert leaves the
// stored column untouched.
type Call struct {
	ToolUseID       string
	SessionID       *string
	AgentID         *string
	AgentType       *string
	RequestID       *string
	PromptID        *string
	TS              *int64 // Unix ms UTC; always KeepMin, whatever the upsert's mode
	Tool            *string
	Input           *Sanitized
	Cwd             *string
	DurationMS      *int64
	Failed          *bool
	IsInterrupt     *bool
	Error           *string // stored as SanitizeError makes it
	BytesReal       *int64
	BytesDelivered  *int64
	PersistedPath   *string
	FilePath        *string
	FileBytes       *int64
	FileBytesBefore *int64
	ReadStart       *int64
	ReadLines       *int64
	ReadTotalLines  *int64
	Effort          *string
	PermissionMode  *string
	LinesAdded      *int64 // OutcomeColumns: the lines a file edit added
	LinesRemoved    *int64
	CommitSHA       *string // OutcomeColumns: the commit a git commit made
	CommitBranch    *string
	TestRunner      *string // TestRunnerOf: the runner a Bash command invoked
	Source          *string
	ConfigDir       *string
	SeatDir         *string // the hook's CLAUDE_CONFIG_DIR, symlinks unresolved
}

// Request is one requests row; a nil field is not provided.
type Request struct {
	RequestID             string
	SessionID             *string
	AgentID               *string
	PromptID              *string
	TS                    *int64
	Model                 *string
	StopReason            *string
	InputTokens           *int64
	CacheReadTokens       *int64
	CacheCreationTokens   *int64
	CacheCreation5mTokens *int64 // NULL when the usage carries no cache_creation split
	CacheCreation1hTokens *int64
	ContextTokens         *int64 // input + cache read + cache creation
	OutputTokens          *int64
	ThinkingTokens        *int64  // the share of OutputTokens spent thinking; NULL when the usage carries none
	APIRequestID          *string // the transcript line's requestId, the Anthropic API request id the cost ledger keys by
	Calls                 *int64
	Pending               *bool
	Source                *string
	ConfigDir             *string
	SeatDir               *string
	AccountUUID           *string // the seat's signed-in account when the hook wrote the row (ReadAccount)
	CostMicros            *int64  // omp's own price; nil leaves the price to priceRequest
	CostSource            *string // CostSourceOmp with a CostMicros
	QuerySource           *string // what the request was for, where its transcript says it
	// Iterations go to request_iterations, keyed by the request and each one's
	// Seq, once the request's row is written; none for a provisional key.
	Iterations []Iteration
}

// Agent is one agents row; a nil field is not provided.
type Agent struct {
	AgentID         string
	SessionID       *string
	AgentType       *string
	PromptID        *string
	ParentToolUseID *string
	Started         *int64
	Stopped         *int64
	TranscriptPath  *string
	TotalTokens     *int64
	ToolUses        *int64
	Model           *string
	Source          *string
	ConfigDir       *string
	SeatDir         *string
}

// CommandPart is one simple command parsed out of a Bash call.
type CommandPart struct {
	Seq         int
	Lang        string
	Program     string
	Args        []string
	Files       []string
	ParseStatus string
	Conditional bool // inside a branch, a case arm, or right of && / ||
	Parser      int  // the cmdparse.Version that produced the part
}

// PendingRequest is a provisional request and the calls carrying its key.
type PendingRequest struct {
	RequestID string   // the provisional key
	CallIDs   []string // ordered by ts, then tool_use_id
}

// column is one provided column of an upsert. mode, when set, replaces the
// upsert's own mode for this column.
type column struct {
	name  string
	value any
	mode  *Mode
}

// of is c's value bound to its column of table.
func (c column) of(table string) bound { return bound{column: table + "." + c.name, value: c.value} }

func add[T any](columns []column, name string, value *T) []column {
	if value == nil {
		return columns
	}
	return append(columns, column{name: name, value: *value})
}

// withMode is c with its own merge mode.
func (c column) withMode(mode Mode) column {
	c.mode = &mode
	return c
}

func (c Call) columns() []column {
	var cs []column
	cs = add(cs, "session_id", c.SessionID)
	cs = add(cs, "agent_id", c.AgentID)
	cs = add(cs, "agent_type", c.AgentType)
	cs = add(cs, "request_id", c.RequestID)
	cs = add(cs, "prompt_id", c.PromptID)
	// A call's ts is the earliest hook that saw it: async hooks land in any
	// order, and a PostToolUse or batch landing after the PreToolUse, or an
	// earlier one landing last, never moves it later.
	if c.TS != nil {
		cs = append(cs, column{name: "ts", value: *c.TS}.withMode(KeepMin))
	}
	cs = add(cs, "tool", c.Tool)
	cs = add(cs, "input", c.Input)
	cs = add(cs, "cwd", c.Cwd)
	cs = add(cs, "duration_ms", c.DurationMS)
	cs = add(cs, "failed", c.Failed)
	// A rejection or interrupt by the user sets the flag, whatever the payload
	// said; this is the one place it is derived.
	interrupt := c.IsInterrupt
	if c.Error != nil && *c.Error == OutcomeRejectedByUser {
		interrupt = Ptr(true)
	}
	cs = add(cs, "is_interrupt", interrupt)
	cs = add(cs, "error", c.Error)
	cs = add(cs, "bytes_real", c.BytesReal)
	cs = add(cs, "bytes_delivered", c.BytesDelivered)
	cs = add(cs, "persisted_path", c.PersistedPath)
	cs = add(cs, "file_path", c.FilePath)
	cs = add(cs, "file_bytes", c.FileBytes)
	cs = add(cs, "file_bytes_before", c.FileBytesBefore)
	cs = add(cs, "read_start", c.ReadStart)
	cs = add(cs, "read_lines", c.ReadLines)
	cs = add(cs, "read_total_lines", c.ReadTotalLines)
	cs = add(cs, "effort", c.Effort)
	cs = add(cs, "permission_mode", c.PermissionMode)
	cs = add(cs, "lines_added", c.LinesAdded)
	cs = add(cs, "lines_removed", c.LinesRemoved)
	cs = add(cs, "commit_sha", c.CommitSHA)
	cs = add(cs, "commit_branch", c.CommitBranch)
	cs = add(cs, "test_runner", c.TestRunner)
	cs = add(cs, "source", c.Source)
	cs = add(cs, "config_dir", c.ConfigDir)
	return add(cs, "seat_dir", c.SeatDir)
}

func (r Request) columns() []column {
	var cs []column
	cs = add(cs, "session_id", r.SessionID)
	cs = add(cs, "agent_id", r.AgentID)
	cs = add(cs, "prompt_id", r.PromptID)
	cs = add(cs, "ts", r.TS)
	cs = add(cs, "model", r.Model)
	cs = add(cs, "stop_reason", r.StopReason)
	cs = add(cs, "input_tokens", r.InputTokens)
	cs = add(cs, "cache_read_tokens", r.CacheReadTokens)
	cs = add(cs, "cache_creation_tokens", r.CacheCreationTokens)
	cs = add(cs, "cache_creation_5m_tokens", r.CacheCreation5mTokens)
	cs = add(cs, "cache_creation_1h_tokens", r.CacheCreation1hTokens)
	cs = add(cs, "context_tokens", r.ContextTokens)
	cs = add(cs, "output_tokens", r.OutputTokens)
	cs = add(cs, "thinking_tokens", r.ThinkingTokens)
	cs = add(cs, "api_request_id", r.APIRequestID)
	cs = add(cs, "calls", r.Calls)
	cs = add(cs, "pending", r.Pending)
	cs = add(cs, "source", r.Source)
	cs = add(cs, "config_dir", r.ConfigDir)
	cs = add(cs, "seat_dir", r.SeatDir)
	cs = add(cs, "cost_usd_micros", r.CostMicros)
	cs = add(cs, "cost_source", r.CostSource)
	cs = add(cs, "query_source", r.QuerySource)
	return add(cs, "account_uuid", r.AccountUUID)
}

func (a Agent) columns() []column {
	var cs []column
	cs = add(cs, "session_id", a.SessionID)
	cs = add(cs, "agent_type", a.AgentType)
	cs = add(cs, "prompt_id", a.PromptID)
	cs = add(cs, "parent_tool_use_id", a.ParentToolUseID)
	cs = add(cs, "started", a.Started)
	cs = add(cs, "stopped", a.Stopped)
	cs = add(cs, "transcript_path", a.TranscriptPath)
	cs = add(cs, "total_tokens", a.TotalTokens)
	cs = add(cs, "tool_uses", a.ToolUses)
	cs = add(cs, "model", a.Model)
	cs = add(cs, "source", a.Source)
	cs = add(cs, "config_dir", a.ConfigDir)
	return add(cs, "seat_dir", a.SeatDir)
}

// Tx is one write transaction: every write of one event goes through one Tx.
type Tx struct {
	tx       door
	path     string
	complete bool // the store has every table and column of its schema (Store.SchemaComplete)
	onCommit []func()
	owner    string // the one session it may change the calls and requests of (Store.OnlyFor), "" any
}

// others reports whether the row of table keyed id is another session's than the
// one this transaction writes for.
func (t *Tx) others(ctx context.Context, table, key, id string) (bool, error) {
	if t.owner == "" {
		return false, nil
	}
	var session sql.NullString
	err := t.tx.QueryRowContext(ctx, "SELECT session_id FROM "+table+" WHERE "+key+" = ?", id).Scan(&session)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("callmeter store %s: read the owner of %s %q: %w", t.path, table, id, err)
	}
	return session.Valid && session.String != t.owner, nil
}

func (t *Tx) othersCall(ctx context.Context, id string) (bool, error) {
	return t.others(ctx, "calls", "tool_use_id", id)
}

func (t *Tx) othersRequest(ctx context.Context, id string) (bool, error) {
	return t.others(ctx, "requests", "request_id", id)
}

// OnCommit runs f once the transaction has committed, never for one rolled
// back: a count of what was stored is taken here.
func (t *Tx) OnCommit(f func()) { t.onCommit = append(t.onCommit, f) }

// ExecContext and Countable make a Tx the transaction a run is counted in
// (outcome.Tx).
func (t *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, args...)
}

// Countable reports whether the store's schema is complete, run_counts with it.
func (t *Tx) Countable() bool { return t.complete }

// Batch runs fn in one transaction, committed when fn returns nil and rolled
// back otherwise. The transaction takes the store's write lock at its BEGIN
// (sqlitedb.OpenStore), so a concurrent writer is waited out there, before fn
// runs.
func (s *Store) Batch(ctx context.Context, fn func(*Tx) error) error {
	return s.BatchHeld(ctx, nil, fn)
}

// BatchHeld is Batch with held, when not nil, called once the transaction
// holds the store's write lock, before fn: a caller holding something off
// until the batch's outcome is known (the hook's signal handler) takes it
// there, never across the wait for a busy store. A batch whose wait failed
// never calls held.
func (s *Store) BatchHeld(ctx context.Context, held func(), fn func(*Tx) error) error {
	started := clock.Real.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	recordWait(ctx, "begin", started, err)
	if err != nil {
		return fmt.Errorf("callmeter store %s: begin transaction: %w", s.path, err)
	}
	locked := clock.Real.Now()
	defer outcome.Locked()()
	if held != nil {
		held()
	}
	wrapped := &Tx{tx: door{tx}, path: s.path, complete: s.SchemaComplete(), owner: s.owner}
	if err := fn(wrapped); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("callmeter store %s: commit: %w", s.path, err)
	}
	for _, committed := range wrapped.onCommit {
		committed()
	}
	pluginlog.From(ctx).Record(pluginlog.Row{Level: "debug", Event: "store-write-end", Msg: "a transaction committed",
		Where:  "internal/callmeter/write.go#BatchHeld",
		Detail: pluginlog.Fields{pluginlog.FieldDurMS: clock.Real.Now().Sub(locked).Milliseconds()}})
	return nil
}

// WritePause is how long a writer of many batches leaves the store free between
// two: SQLite's busy wait looks again at most every 100 ms, so a shorter gap
// could pass a waiting writer unseen.
const WritePause = 100 * time.Millisecond

// reportBatch is how many rows one write transaction of a report's upkeep
// writes, each a few indexed statements: a fraction of a second even on a
// loaded machine, inside the shortest wait of another writer.
const reportBatch = 500

// pauseClock times inBatches' pauses. A test sets one that never waits.
var pauseClock clock.Clock = clock.Real

// inBatches runs write over items, reportBatch to a transaction, pausing
// WritePause between two so other writers get the store.
func inBatches[T any](ctx context.Context, s *Store, items []T, write func(*Tx, []T) error) error {
	for len(items) > 0 {
		batch := items[:min(reportBatch, len(items))]
		items = items[len(batch):]
		if err := s.Batch(ctx, func(tx *Tx) error { return write(tx, batch) }); err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		if err := pauseClock.Sleep(ctx, WritePause); err != nil {
			return fmt.Errorf("callmeter store %s: pause between two write batches: %w", s.path, err)
		}
	}
	return nil
}

// spacedBatch is Batch for one WriteBatches: WritePause before each of its
// writes but the first.
func (s *Store) spacedBatch() func(context.Context, func(*Tx) error) error {
	written := false
	return func(ctx context.Context, fn func(*Tx) error) error {
		if written {
			if err := pauseClock.Sleep(ctx, WritePause); err != nil {
				return fmt.Errorf("callmeter store %s: pause between two short writes: %w", s.path, err)
			}
		}
		written = true
		return s.Batch(ctx, fn)
	}
}

// UpsertCall writes c's provided columns in its own transaction.
func (s *Store) UpsertCall(ctx context.Context, c Call, mode Mode) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.UpsertCall(ctx, c, mode) })
}

// UpsertRequest writes r's provided columns in its own transaction.
func (s *Store) UpsertRequest(ctx context.Context, r Request, mode Mode) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.UpsertRequest(ctx, r, mode) })
}

// UpsertAgent writes a's provided columns in its own transaction.
func (s *Store) UpsertAgent(ctx context.Context, a Agent, mode Mode) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.UpsertAgent(ctx, a, mode) })
}

// ResolveRequest rewrites the provisional request provisionalID to its model
// message id r.RequestID, in one transaction.
func (s *Store) ResolveRequest(ctx context.Context, provisionalID string, r Request) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.ResolveRequest(ctx, provisionalID, r) })
}

// ReplaceCommandParts replaces every command_parts row of toolUseID with
// parts, in one transaction.
func (s *Store) ReplaceCommandParts(ctx context.Context, toolUseID string, parts []CommandPart) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.ReplaceCommandParts(ctx, toolUseID, parts) })
}

// UpsertCall writes c's provided columns by tool_use_id. A call given its
// request or its delivered size sets its request's call results again
// (refreshCallResults), and those of a request it no longer names.
func (t *Tx) UpsertCall(ctx context.Context, c Call, mode Mode) error {
	if other, err := t.othersCall(ctx, c.ToolUseID); other || err != nil {
		return err
	}
	if !t.complete || (c.RequestID == nil && c.BytesDelivered == nil) {
		return t.upsertCall(ctx, c, mode)
	}
	before, err := t.callRequest(ctx, c.ToolUseID)
	if err != nil {
		return err
	}
	if err := t.upsertCall(ctx, c, mode); err != nil {
		return err
	}
	after, err := t.callRequest(ctx, c.ToolUseID)
	if err != nil {
		return err
	}
	if before != after {
		if err := t.refreshCallResults(ctx, before); err != nil {
			return err
		}
	}
	return t.refreshCallResults(ctx, after)
}

// callRequest is the request call toolUseID names, "" when none or no row.
func (t *Tx) callRequest(ctx context.Context, toolUseID string) (string, error) {
	var request sql.NullString
	err := t.tx.QueryRowContext(ctx, "SELECT request_id FROM calls WHERE tool_use_id = ?", toolUseID).Scan(&request)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("callmeter store %s: read the request of call %q: %w", t.path, toolUseID, err)
	}
	return request.String, nil
}

// upsertCall is UpsertCall's write of the row.
func (t *Tx) upsertCall(ctx context.Context, c Call, mode Mode) error {
	if c.Cwd == nil && c.Input == nil {
		return t.upsert(ctx, "calls", "tool_use_id", c.ToolUseID, c.columns(), mode)
	}
	var cwd, input sql.Null[asStored]
	err := t.tx.QueryRowContext(ctx, "SELECT cwd, input FROM calls WHERE tool_use_id = ?", c.ToolUseID).Scan(&cwd, &input)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("callmeter store %s: read parse inputs of %q: %w", t.path, c.ToolUseID, err)
	}
	if err := t.upsert(ctx, "calls", "tool_use_id", c.ToolUseID, c.columns(), mode); err != nil {
		return err
	}
	// Compare the stored values after merging, including NULL: FillEmpty may
	// leave both unchanged. Parse faults stay until ReplaceCommandParts.
	if _, err := t.tx.ExecContext(ctx, `DELETE FROM command_parts WHERE tool_use_id = ?
		AND EXISTS (SELECT 1 FROM calls WHERE tool_use_id = ? AND (cwd IS NOT ? OR input IS NOT ?))`,
		c.ToolUseID, c.ToolUseID, cwd, input); err != nil {
		return fmt.Errorf("callmeter store %s: invalidate command parts of %q: %w", t.path, c.ToolUseID, err)
	}
	return nil
}

// UpsertRequest writes r's provided columns by request_id, then its
// iterations (writeIterations).
func (t *Tx) UpsertRequest(ctx context.Context, r Request, mode Mode) error {
	if other, err := t.othersRequest(ctx, r.RequestID); other || err != nil {
		return err
	}
	if !t.complete {
		r.ThinkingTokens, r.APIRequestID, r.AccountUUID = nil, nil, nil
		r.CostMicros, r.CostSource, r.QuerySource = nil, nil, nil
	}
	if err := t.upsert(ctx, "requests", "request_id", r.RequestID, r.columns(), mode); err != nil {
		return err
	}
	if err := t.priceRequest(ctx, r.RequestID); err != nil {
		return err
	}
	if err := t.writeCallResults(ctx, r.RequestID); err != nil {
		return err
	}
	return t.writeIterations(ctx, r.RequestID, r.Iterations, mode)
}

// priceRequest sets the cost of the stored request when it is written, at the
// tokens the row holds after its merge. The program's own price comes first: one
// omp gave (cost_source 'omp') stays; so does
// a price the cost ledger gave (cost_source 'ledger'), and a ledger row
// already stored under the request's API request id (a side call row, written
// when the ledger line arrived before the request) gives its price and query
// source to the request and goes, the transcript row being the call. Else the
// embedded price list prices it (cost_source 'table'; an OpenAI model's price
// is a list-equivalent), and NULL and NULL stand for a model the list does not
// name, a row with no model or no input and output count, and a provisional
// row. A store without the cost columns (Store.SchemaComplete false) is left
// alone.
func (t *Tx) priceRequest(ctx context.Context, requestID string) error {
	if !t.complete {
		return nil
	}
	var model, source, apiID sql.NullString
	var input, output, read, create, write5m, write1h, pending, micros sql.NullInt64
	err := t.tx.QueryRowContext(ctx,
		`SELECT model, input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens,
			cache_creation_5m_tokens, cache_creation_1h_tokens, pending, cost_usd_micros, cost_source, api_request_id
		FROM requests WHERE request_id = ?`, requestID).
		Scan(&model, &input, &output, &read, &create, &write5m, &write1h, &pending, &micros, &source, &apiID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("callmeter store %s: read request %q to price it: %w", t.path, requestID, err)
	}
	if source.String == SourceLedger || source.String == CostSourceOmp {
		return nil
	}
	if apiID.String != "" && apiID.String != requestID {
		adopted, err := t.adoptLedgerRow(ctx, requestID, apiID.String)
		if err != nil || adopted {
			return err
		}
	}
	var priced any
	var pricedSource any
	if model.Valid && input.Valid && output.Valid && pending.Int64 == 0 {
		var w5, w1 *int64
		if write5m.Valid {
			w5 = &write5m.Int64
		}
		if write1h.Valid {
			w1 = &write1h.Int64
		}
		if cost, ok := PriceMicros(model.String, input.Int64, output.Int64, read.Int64, create.Int64, w5, w1); ok {
			priced, pricedSource = cost, CostSourceTable
		}
	}
	if _, err := t.tx.ExecContext(ctx,
		`UPDATE requests SET cost_usd_micros = ?1, cost_source = ?2 WHERE request_id = ?3
		AND (cost_usd_micros IS NOT ?1 OR cost_source IS NOT ?2)`, priced, pricedSource, requestID); err != nil {
		return fmt.Errorf("callmeter store %s: price request %q: %w", t.path, requestID, err)
	}
	return nil
}

// adoptLedgerRow takes over the 'ledger' requests row keyed by apiID, the
// side-call row the cost ledger's line made before the transcript request
// requestID was written: its query source goes to the request, the row goes,
// and when Claude Code priced it (cost_source 'ledger') that price goes to the
// request too, reported as adopted. A row the ledger could only table-price
// carries nothing the request lacks.
func (t *Tx) adoptLedgerRow(ctx context.Context, requestID, apiID string) (adopted bool, err error) {
	var micros sql.NullInt64
	var costSource, querySource sql.NullString
	err = t.tx.QueryRowContext(ctx,
		`SELECT cost_usd_micros, cost_source, query_source FROM requests WHERE request_id = ? AND source = ?`,
		apiID, SourceLedger).Scan(&micros, &costSource, &querySource)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("callmeter store %s: read the ledger row %q of request %q: %w", t.path, apiID, requestID, err)
	}
	if _, err := t.tx.ExecContext(ctx, `DELETE FROM requests WHERE request_id = ? AND source = ?`, apiID, SourceLedger); err != nil {
		return false, fmt.Errorf("callmeter store %s: drop the ledger row %q held by request %q: %w", t.path, apiID, requestID, err)
	}
	if _, err := t.tx.ExecContext(ctx,
		`UPDATE requests SET query_source = COALESCE(?1, query_source) WHERE request_id = ?2`,
		querySource, requestID); err != nil {
		return false, fmt.Errorf("callmeter store %s: give request %q its query source: %w", t.path, requestID, err)
	}
	if !micros.Valid || costSource.String != SourceLedger {
		return false, nil
	}
	if _, err := t.tx.ExecContext(ctx,
		`UPDATE requests SET cost_usd_micros = ?1, cost_source = ?2 WHERE request_id = ?3`,
		micros.Int64, SourceLedger, requestID); err != nil {
		return false, fmt.Errorf("callmeter store %s: price request %q from the ledger: %w", t.path, requestID, err)
	}
	return true, nil
}

// iterationColumns are the request_iterations columns an iteration provides,
// after its key and ts.
var iterationColumns = []string{
	"type", "model", "input_tokens", "cache_read_tokens", "cache_creation_tokens",
	"cache_creation_5m_tokens", "cache_creation_1h_tokens", "output_tokens",
}

// values is it's iterationColumns, in their order.
func (it Iteration) values() []any {
	return []any{
		nullString(it.Type), nullString(it.Model), it.InputTokens, it.CacheReadTokens, it.CacheCreationTokens,
		it.CacheCreation5m, it.CacheCreation1h, it.OutputTokens,
	}
}

// writeIterations upserts each of iterations as the request_iterations row
// (requestID, Seq), its ts the stored request's ts, after the request's own
// row was written. Overwrite replaces the stored values and FillEmpty only
// fills a NULL, as for the request; ts always follows the request. A
// provisional key has no message id to carry iterations, and a store without
// the table (Store.SchemaComplete false) gets none.
func (t *Tx) writeIterations(ctx context.Context, requestID string, iterations []Iteration, mode Mode) error {
	if len(iterations) == 0 || !t.complete || strings.HasPrefix(requestID, PendingPrefix) {
		return nil
	}
	sets := []string{"ts = excluded.ts"}
	for _, name := range iterationColumns {
		sets = append(sets, mergeSet("request_iterations", name, mode, nil))
	}
	statement := `INSERT INTO request_iterations (request_id, seq, ts, ` + strings.Join(iterationColumns, ", ") + `)
		VALUES (?, ?, (SELECT ts FROM requests WHERE request_id = ?), ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(request_id, seq) DO UPDATE SET ` + strings.Join(sets, ", ")
	for _, it := range iterations {
		if _, err := t.tx.ExecContext(ctx, statement, append([]any{requestID, it.Seq, requestID}, it.values()...)...); err != nil {
			return fmt.Errorf("callmeter store %s: upsert iteration %d of request %q: %w", t.path, it.Seq, requestID, err)
		}
	}
	return nil
}

// UpsertAgent writes a's provided columns by agent_id.
func (t *Tx) UpsertAgent(ctx context.Context, a Agent, mode Mode) error {
	return t.upsert(ctx, "agents", "agent_id", a.AgentID, a.columns(), mode)
}

// mergeSet is the `column = expression` of an upsert's DO UPDATE SET: the
// column's own mode when it has one, else the upsert's. The MIN and MAX of two
// values is NULL when either is, so COALESCE falls back to the side that is set.
func mergeSet(table, name string, mode Mode, own *Mode) string {
	if own != nil {
		mode = *own
	}
	switch mode {
	case FillEmpty:
		return fmt.Sprintf("%s = COALESCE(%s.%s, excluded.%s)", name, table, name, name)
	case KeepMin:
		return fmt.Sprintf("%s = COALESCE(MIN(%s.%s, excluded.%s), %s.%s, excluded.%s)", name, table, name, name, table, name, name)
	case KeepMax:
		return fmt.Sprintf("%s = COALESCE(MAX(%s.%s, excluded.%s), %s.%s, excluded.%s)", name, table, name, name, table, name, name)
	default:
		return fmt.Sprintf("%s = excluded.%s", name, name)
	}
}

func (t *Tx) upsert(ctx context.Context, table, keyName, key string, columns []column, mode Mode) error {
	_, err := t.upsertWhere(ctx, table, keyName, key, columns, mode, "")
	return err
}

// upsertWhere is upsert whose update of a stored row runs only where guard (a
// condition over the stored row, its columns named table.column) holds, with
// guardArgs bound in order; an empty guard always updates. It returns the rows
// written: 0 when the guard kept a stored row as it stands.
func (t *Tx) upsertWhere(
	ctx context.Context, table, keyName, key string, columns []column, mode Mode, guard string, guardArgs ...any,
) (int64, error) {
	if key == "" {
		return 0, fmt.Errorf("callmeter store %s: upsert into %s without a %s", t.path, table, keyName)
	}
	names := []string{keyName}
	marks := []string{"?"}
	values := []any{key}
	sets := make([]string, 0, len(columns))
	for _, c := range columns {
		names = append(names, c.name)
		marks = append(marks, "?")
		values = append(values, c.of(table))
		sets = append(sets, mergeSet(table, c.name, mode, c.mode))
	}
	conflict := "DO NOTHING"
	if len(sets) > 0 {
		conflict = "DO UPDATE SET " + strings.Join(sets, ", ")
		if guard != "" {
			conflict += " WHERE " + guard
			values = append(values, guardArgs...)
		}
	}
	statement := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) ON CONFLICT(%s) %s",
		table, strings.Join(names, ", "), strings.Join(marks, ", "), keyName, conflict)
	result, err := t.tx.ExecContext(ctx, statement, values...)
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: upsert %s %s=%q: %w", t.path, table, keyName, key, err)
	}
	written, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: upsert %s %s=%q: %w", t.path, table, keyName, key, err)
	}
	return written, nil
}

// ResolveRequest merges the provisional row provisionalID into the row keyed
// r.RequestID (created when absent; parallel calls of one message can land in
// two batches, so the row may already exist): each column keeps the stored
// value and takes the provisional one where NULL and ts is the earlier. It
// then writes r's provided columns over the merge with pending = 0, deletes
// the provisional row, points every call carrying provisionalID at
// r.RequestID and recounts its calls (RecountRequest): a batch delivered twice,
// once provisional and once resolved, counts its calls once.
func (t *Tx) ResolveRequest(ctx context.Context, provisionalID string, r Request) error {
	if other, err := t.othersRequest(ctx, r.RequestID); other || err != nil {
		return err
	}
	if provisionalID == "" || r.RequestID == "" {
		return fmt.Errorf(
			"callmeter store %s: resolve request needs both keys, got %q -> %q",
			t.path,
			provisionalID,
			r.RequestID,
		)
	}
	merge := `INSERT INTO requests (request_id, session_id, agent_id, prompt_id, ts, model, stop_reason, input_tokens, cache_read_tokens, cache_creation_tokens, cache_creation_5m_tokens, cache_creation_1h_tokens, context_tokens, output_tokens, %[1]scalls, pending, source, config_dir, seat_dir%[3]s)
		SELECT ?, session_id, agent_id, prompt_id, ts, model, stop_reason, input_tokens, cache_read_tokens, cache_creation_tokens, cache_creation_5m_tokens, cache_creation_1h_tokens, context_tokens, output_tokens, %[1]scalls, pending, source, config_dir, seat_dir%[3]s
		FROM requests WHERE request_id = ?
		ON CONFLICT(request_id) DO UPDATE SET
			session_id = COALESCE(requests.session_id, excluded.session_id),
			agent_id = COALESCE(requests.agent_id, excluded.agent_id),
			prompt_id = COALESCE(requests.prompt_id, excluded.prompt_id),
			ts = CASE WHEN requests.ts IS NULL OR excluded.ts < requests.ts THEN excluded.ts ELSE requests.ts END,
			model = COALESCE(requests.model, excluded.model),
			stop_reason = COALESCE(requests.stop_reason, excluded.stop_reason),
			input_tokens = COALESCE(requests.input_tokens, excluded.input_tokens),
			cache_read_tokens = COALESCE(requests.cache_read_tokens, excluded.cache_read_tokens),
			cache_creation_tokens = COALESCE(requests.cache_creation_tokens, excluded.cache_creation_tokens),
			cache_creation_5m_tokens = COALESCE(requests.cache_creation_5m_tokens, excluded.cache_creation_5m_tokens),
			cache_creation_1h_tokens = COALESCE(requests.cache_creation_1h_tokens, excluded.cache_creation_1h_tokens),
			context_tokens = COALESCE(requests.context_tokens, excluded.context_tokens),
			output_tokens = COALESCE(requests.output_tokens, excluded.output_tokens),%[2]s
			source = COALESCE(requests.source, excluded.source),
			config_dir = COALESCE(requests.config_dir, excluded.config_dir),
			seat_dir = COALESCE(requests.seat_dir, excluded.seat_dir)%[4]s`
	thinkingColumn, thinkingMerge, accountColumn, accountMerge := "", "", "", ""
	if t.complete {
		thinkingColumn = "thinking_tokens, "
		thinkingMerge = "\n\t\t\tthinking_tokens = COALESCE(requests.thinking_tokens, excluded.thinking_tokens),"
		accountColumn = ", account_uuid"
		accountMerge = ",\n\t\t\taccount_uuid = COALESCE(requests.account_uuid, excluded.account_uuid)"
	}
	merge = fmt.Sprintf(merge, thinkingColumn, thinkingMerge, accountColumn, accountMerge)
	if _, err := t.tx.ExecContext(ctx, merge, r.RequestID, provisionalID); err != nil {
		return fmt.Errorf("callmeter store %s: merge request %q into %q: %w", t.path, provisionalID, r.RequestID, err)
	}
	// The request before the provisional one had it as its next: once it goes,
	// that request's calls are set again from their new next.
	var before string
	if t.complete {
		if provisional, ok, err := t.streamRowOf(ctx, provisionalID); err != nil {
			return err
		} else if ok && provisional.inStream() {
			previous, ok, err := t.neighbour(ctx, provisional, previousRequestSQL)
			if err != nil {
				return err
			}
			if ok {
				before = previous.id
			}
		}
	}
	if provisionalID != r.RequestID {
		if _, err := t.tx.ExecContext(ctx, "DELETE FROM requests WHERE request_id = ?", provisionalID); err != nil {
			return fmt.Errorf("callmeter store %s: delete provisional request %q: %w", t.path, provisionalID, err)
		}
	}
	r.Pending = Ptr(false)
	if err := t.UpsertRequest(ctx, r, Overwrite); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(
		ctx,
		"UPDATE calls SET request_id = ? WHERE request_id = ?",
		r.RequestID,
		provisionalID,
	); err != nil {
		return fmt.Errorf("callmeter store %s: point calls of %q at %q: %w", t.path, provisionalID, r.RequestID, err)
	}
	if before != r.RequestID {
		if err := t.refreshCallResults(ctx, before); err != nil {
			return err
		}
	}
	if err := t.refreshCallResults(ctx, r.RequestID); err != nil {
		return err
	}
	return t.RecountRequest(ctx, r.RequestID)
}

// resolvedBy is the usage that resolves the pending request: the first of its
// calls the transcript read found, the way a hook's resolvePending looks.
func resolvedBy(request PendingRequest, found map[string]RequestUsage) (RequestUsage, bool) {
	for _, id := range request.CallIDs {
		if usage, ok := found[id]; ok {
			return usage, true
		}
	}
	return RequestUsage{}, false
}

// ResolvePendingFrom resolves each of the pending requests whose calls found
// (FindRequests over their transcript) names, to the message that issued its
// first call found: the request's own row is rewritten to the message id
// (ResolveRequest) at that message's usage, written by source. A pending
// request none of whose calls is in found stays pending.
func (t *Tx) ResolvePendingFrom(ctx context.Context, pending []PendingRequest, found map[string]RequestUsage, source string) error {
	for _, request := range pending {
		usage, ok := resolvedBy(request, found)
		if !ok {
			continue
		}
		resolved := Request{RequestID: usage.MessageID, Source: Ptr(source)}
		ApplyUsage(&resolved, usage)
		if err := t.ResolveRequest(ctx, request.RequestID, resolved); err != nil {
			return err
		}
	}
	return nil
}

// SettleRequest writes r, a request read whole from its transcript at its
// final usage, over its row: the model, stop reason and token columns the
// transcript holds win, and so do its iterations (writeIterations), written
// only once the row is; ts and the owner, prompt, source and seat columns only
// fill, so a batch's values stand in whichever order the two land. Each call of toolUseIDs that names no request yet (its
// batch never ran, as when its agent was interrupted) is pointed at it, and its
// calls are recounted (RecountRequest), so a reply with no tool call holds 0.
// A request older than since (the session's first recorded run) is written
// only over a row a batch already stored: the transcript lines before callmeter
// first saw the session (enabled mid-session, or a resumed history) are not
// back-filled; a request whose time is unknown (r.TS nil) cannot be judged
// by that rule and is written with no ts. A stored row holding more output than
// r is left as it stands: a transcript only grows, so r comes from an older
// read. Only a row r's session and agent own is written (ownedBy): a
// forked session's transcript opens with a copy of its parent's history under
// the same message ids, and the copy's usage (Claude Code wrote one all zero)
// never overwrites the parent's.
func (t *Tx) SettleRequest(ctx context.Context, r Request, toolUseIDs []string, since int64) error {
	return t.settleRequest(ctx, r, toolUseIDs, since, Overwrite)
}

// RecoverRequest is SettleRequest for a request read from the transcript of a
// session gone quiet (RecoverQuiet): every column only fills, so a value a
// hook stored is never overwritten, and the calls pointing, the since rule, the
// owner rule and the recount are SettleRequest's.
func (t *Tx) RecoverRequest(ctx context.Context, r Request, toolUseIDs []string, since int64) error {
	return t.settleRequest(ctx, r, toolUseIDs, since, FillEmpty)
}

// settleRequest is SettleRequest and RecoverRequest: mode is how the usage
// columns (the ones SettleRequest overwrites) merge; the owner, prompt, ts,
// source and seat columns only fill in both.
func (t *Tx) settleRequest(ctx context.Context, r Request, toolUseIDs []string, since int64, mode Mode) error {
	columns := r.settleColumns(t.complete)
	// guard is the condition on the stored row, its columns named with prefix.
	guard := func(prefix string) (string, []any) {
		condition, args := ownedBy(prefix), []any{r.SessionID, r.AgentID}
		if mode == Overwrite && r.OutputTokens != nil {
			condition += " AND COALESCE(" + prefix + "output_tokens, 0) <= ?"
			args = append(args, *r.OutputTokens)
		}
		return condition, args
	}
	if r.TS == nil || *r.TS >= since {
		condition, args := guard("requests.")
		written, err := t.upsertWhere(ctx, "requests", "request_id", r.RequestID, columns, mode, condition, args...)
		if err != nil {
			return err
		}
		if written == 0 {
			return nil
		}
	} else {
		// An UPDATE, never a read before the write: a transaction that reads
		// first fails busy at its first write, with no busy wait, whenever
		// another hook wrote in between.
		sets := make([]string, 0, len(columns))
		values := make([]any, 0, len(columns)+1)
		for _, c := range columns {
			merge := mode
			if c.mode != nil {
				merge = *c.mode
			}
			if merge == FillEmpty {
				sets = append(sets, fmt.Sprintf("%[1]s = COALESCE(%[1]s, ?)", c.name))
			} else {
				sets = append(sets, c.name+" = ?")
			}
			values = append(values, c.of("requests"))
		}
		condition, args := guard("")
		result, err := t.tx.ExecContext(ctx,
			"UPDATE requests SET "+strings.Join(sets, ", ")+" WHERE request_id = ? AND "+condition,
			append(append(values, r.RequestID), args...)...)
		if err != nil {
			return fmt.Errorf("callmeter store %s: settle stored request %q: %w", t.path, r.RequestID, err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("callmeter store %s: settle stored request %q: %w", t.path, r.RequestID, err)
		}
		if updated == 0 {
			return nil
		}
	}
	if err := t.priceRequest(ctx, r.RequestID); err != nil {
		return err
	}
	if err := t.writeCallResults(ctx, r.RequestID); err != nil {
		return err
	}
	if err := t.writeIterations(ctx, r.RequestID, r.Iterations, mode); err != nil {
		return err
	}
	var pointed int64
	for _, id := range toolUseIDs {
		result, err := t.tx.ExecContext(ctx,
			"UPDATE calls SET request_id = ? WHERE tool_use_id = ? AND request_id IS NULL", r.RequestID, id,
		)
		if err != nil {
			return fmt.Errorf("callmeter store %s: point call %q at request %q: %w", t.path, id, r.RequestID, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("callmeter store %s: point call %q at request %q: %w", t.path, id, r.RequestID, err)
		}
		pointed += n
	}
	if pointed > 0 {
		if err := t.refreshCallResults(ctx, r.RequestID); err != nil {
			return err
		}
	}
	return t.RecountRequest(ctx, r.RequestID)
}

// settleColumns is the columns settleRequest writes for r: the owner, prompt,
// ts, source and seat columns only fill, whatever the mode of the rest, and a
// store that is not complete (Store.SchemaComplete) gets none of the columns it
// may lack.
func (r Request) settleColumns(complete bool) []column {
	if !complete {
		r.ThinkingTokens, r.APIRequestID = nil, nil
		r.CostMicros, r.CostSource, r.QuerySource = nil, nil, nil
	}
	columns := r.columns()
	for i := range columns {
		switch columns[i].name {
		case "ts", "session_id", "agent_id", "prompt_id", "source", "config_dir", "seat_dir":
			columns[i] = columns[i].withMode(FillEmpty)
		}
	}
	return columns
}

// ownedBy is the condition that a stored requests row belongs to the writing
// session and agent, its columns named with prefix ("requests." inside an
// upsert): session_id NULL (not yet known) or the session's, and agent_id the
// agent's, NULL being the main chat. Its two arguments are the session id and
// the agent id, a nil one binding NULL.
func ownedBy(prefix string) string {
	return fmt.Sprintf("(%[1]ssession_id IS NULL OR %[1]ssession_id = ?) AND %[1]sagent_id IS ?", prefix)
}

const recountCallsSQL = "UPDATE requests SET calls = (SELECT COUNT(*) FROM calls WHERE request_id = ?) WHERE request_id = ?"

// RecountRequest sets requestID's calls to the number of calls rows carrying
// it, so the count is the same in any landing order and under a duplicate
// delivery. A request with no row is left absent.
func (t *Tx) RecountRequest(ctx context.Context, requestID string) error {
	if _, err := t.tx.ExecContext(
		ctx,
		recountCallsSQL,
		requestID,
		requestID,
	); err != nil {
		return fmt.Errorf("callmeter store %s: recount calls of request %q: %w", t.path, requestID, err)
	}
	return nil
}

// clearParseFaultsSQL deletes the parse faults of the call ?1 (?2 StageParse).
// It searches faults_tool_use: a report caching many calls' parts runs it once
// per call, and without the index each run read every fault.
const clearParseFaultsSQL = "DELETE FROM faults WHERE tool_use_id = ? AND stage = ?"

// ReplaceCommandParts deletes toolUseID's command_parts rows and the parse
// faults an earlier parse of it left, then inserts parts: a call's parse
// result is replaced whole.
func (t *Tx) ReplaceCommandParts(ctx context.Context, toolUseID string, parts []CommandPart) error {
	if toolUseID == "" {
		return fmt.Errorf("callmeter store %s: replace command parts without a tool_use_id", t.path)
	}
	if other, err := t.othersCall(ctx, toolUseID); other || err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, "DELETE FROM command_parts WHERE tool_use_id = ?", toolUseID); err != nil {
		return fmt.Errorf("callmeter store %s: clear command parts of %q: %w", t.path, toolUseID, err)
	}
	if _, err := t.tx.ExecContext(ctx, clearParseFaultsSQL, toolUseID, StageParse); err != nil {
		return fmt.Errorf("callmeter store %s: clear parse faults of %q: %w", t.path, toolUseID, err)
	}
	for _, part := range parts {
		args, err := jsonList(part.Args)
		if err != nil {
			return fmt.Errorf("callmeter store %s: encode args of %q part %d: %w", t.path, toolUseID, part.Seq, err)
		}
		files, err := jsonList(part.Files)
		if err != nil {
			return fmt.Errorf("callmeter store %s: encode files of %q part %d: %w", t.path, toolUseID, part.Seq, err)
		}
		if _, err := t.tx.ExecContext(
			ctx,
			"INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status, conditional, parser) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			toolUseID,
			part.Seq,
			nullString(part.Lang),
			bound{column: "command_parts.program", value: nullString(part.Program)},
			bound{column: "command_parts.args", value: args},
			bound{column: "command_parts.files", value: files},
			nullString(part.ParseStatus),
			part.Conditional,
			part.Parser,
		); err != nil {
			return fmt.Errorf("callmeter store %s: insert command part %d of %q: %w", t.path, part.Seq, toolUseID, err)
		}
	}
	return nil
}

// CallStillReads reports whether the call is stored with this input and cwd:
// false when either changed or the row is gone.
func (t *Tx) CallStillReads(ctx context.Context, toolUseID, input, cwd string) (bool, error) {
	var same bool
	if err := t.tx.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM calls WHERE tool_use_id = ? AND COALESCE(input, '') = ? AND COALESCE(cwd, '') = ?)",
		toolUseID, asStored(input), asStored(cwd),
	).Scan(&same); err != nil {
		return false, fmt.Errorf("callmeter store %s: read the input of %q again: %w", t.path, toolUseID, err)
	}
	return same, nil
}

func jsonList(values []string) (string, error) {
	if values == nil {
		values = []string{}
	}
	encoded, err := json.Marshal(values)
	return string(encoded), err
}

// UnfinishedCall is a call with neither an outcome nor a delivered size: its
// PreToolUse alone landed.
type UnfinishedCall struct {
	Tool      string
	ToolUseID string
	AgentID   *string
	AgentType *string
	NoTS      bool // ts IS NULL: stored before every hook set one
	// Delivered: bytes_delivered is set, so the batch already stored the call's
	// size; RecoverQuiet fills its real size, or its no-real-output outcome.
	Delivered bool
	// Rebuilt: a call recovery rebuilt from a transcript (source transcript)
	// that did not fail, so its real size is its result's toolUseResult.
	Rebuilt bool
}

// UnfinishedCalls lists calls still needing a real size or, for a tool with
// no separate output, an outcome: running, ended
// with no PostToolUse or PostToolUseFailure (the user interrupted a sub-agent),
// or refused by Claude Code before any PostToolUse, its batch alone landed.
func (s *Store) UnfinishedCalls(ctx context.Context, sessionID string) ([]UnfinishedCall, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT COALESCE(tool, ''), tool_use_id, agent_id, agent_type, ts IS NULL, bytes_delivered IS NOT NULL,
		COALESCE(source, '') = `+sqlText(SourceTranscript)+` AND COALESCE(failed, 0) = 0 FROM calls
		WHERE session_id = ? AND `+realSizeOpen("")+`
		ORDER BY ts, tool_use_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list unfinished calls of session %q: %w", s.path, sessionID, err)
	}
	var calls []UnfinishedCall
	for rows.Next() {
		var c UnfinishedCall
		if err := rows.Scan(&c.Tool, &c.ToolUseID, &c.AgentID, &c.AgentType, &c.NoTS, &c.Delivered, &c.Rebuilt); err != nil {
			return nil, errors.Join(
				fmt.Errorf("callmeter store %s: scan unfinished call: %w", s.path, err),
				rows.Close(),
			)
		}
		calls = append(calls, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read unfinished calls: %w", s.path, err)
	}
	return calls, nil
}

// PendingRequests lists the provisional requests of one session and agent
// (agentID "" is the main chat, agent_id IS NULL), each with its call ids.
func (s *Store) PendingRequests(ctx context.Context, sessionID, agentID string) ([]PendingRequest, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT request_id FROM requests
		WHERE pending = 1 AND session_id = ? AND ((? = '' AND agent_id IS NULL) OR agent_id = ?)
		ORDER BY ts, request_id`, sessionID, agentID, agentID)
	if err != nil {
		return nil, fmt.Errorf(
			"callmeter store %s: list pending requests of session %q agent %q: %w",
			s.path,
			sessionID,
			agentID,
			err,
		)
	}
	var pending []PendingRequest
	for rows.Next() {
		var p PendingRequest
		if err := rows.Scan(&p.RequestID); err != nil {
			return nil, errors.Join(
				fmt.Errorf("callmeter store %s: scan pending request: %w", s.path, err),
				rows.Close(),
			)
		}
		pending = append(pending, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read pending requests: %w", s.path, err)
	}
	for i := range pending {
		ids, err := s.callIDs(ctx, pending[i].RequestID)
		if err != nil {
			return nil, err
		}
		pending[i].CallIDs = ids
	}
	return pending, nil
}

// PendingAgents lists, once each, the sub-agents of one session holding a
// pending request.
func (s *Store) PendingAgents(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT agent_id FROM requests
		WHERE pending = 1 AND session_id = ? AND agent_id IS NOT NULL
		ORDER BY agent_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list agents with pending requests of session %q: %w",
			s.path, sessionID, err)
	}
	var agents []string
	for rows.Next() {
		var agentID string
		if err := rows.Scan(&agentID); err != nil {
			return nil, errors.Join(
				fmt.Errorf("callmeter store %s: scan agent with pending requests: %w", s.path, err),
				rows.Close(),
			)
		}
		agents = append(agents, agentID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read agents with pending requests: %w", s.path, err)
	}
	return agents, nil
}

// SessionFirstTS is the first recorded run of a session (sessions.first_ts);
// ok is false while the session has none.
func (s *Store) SessionFirstTS(ctx context.Context, sessionID string) (ts int64, ok bool, err error) {
	var first sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		"SELECT MIN(first_ts) FROM sessions WHERE session_id = ?", sessionID).Scan(&first); err != nil {
		return 0, false, fmt.Errorf("callmeter store %s: read the first run of session %q: %w", s.path, sessionID, err)
	}
	return first.Int64, first.Valid, nil
}

// LastAgentStopEvent is the time of agentID's latest stored SubagentStop event,
// 0 when it has none.
func (t *Tx) LastAgentStopEvent(ctx context.Context, agentID string) (int64, error) {
	var ts int64
	if err := t.tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(ts), 0) FROM events WHERE agent_id = ? AND event = ?",
		agentID, EventSubagentStop).Scan(&ts); err != nil {
		return 0, fmt.Errorf("callmeter store %s: read the last stop of agent %q: %w", t.path, agentID, err)
	}
	return ts, nil
}

// UnstoppedAgents lists the sub-agents of one session with no stop recorded:
// killed, interrupted or still running, so no SubagentStop read their
// transcript's requests.
func (s *Store) UnstoppedAgents(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT agent_id FROM agents WHERE session_id = ? AND stopped IS NULL ORDER BY agent_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list unstopped agents of session %q: %w", s.path, sessionID, err)
	}
	var agents []string
	for rows.Next() {
		var agentID string
		if err := rows.Scan(&agentID); err != nil {
			return nil, errors.Join(fmt.Errorf("callmeter store %s: scan unstopped agent: %w", s.path, err), rows.Close())
		}
		agents = append(agents, agentID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read unstopped agents: %w", s.path, err)
	}
	return agents, nil
}

// SettledAgents lists the session's agents whose last SubagentStop is no
// earlier than their last SubagentStart: that stop swept the agent's
// transcript (sweepRequests), so SessionEnd need not read it again.
func (s *Store) SettledAgents(ctx context.Context, sessionID string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.agent_id FROM agents a
		LEFT JOIN (SELECT agent_id, max(ts) AS ts FROM events WHERE session_id = ?1 AND event = ?2 GROUP BY agent_id) e
		ON e.agent_id = a.agent_id
		WHERE a.session_id = ?1 AND a.stopped IS NOT NULL AND a.stopped >= COALESCE(e.ts, 0)`,
		sessionID, EventSubagentStart)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list settled agents of session %q: %w", s.path, sessionID, err)
	}
	settled := map[string]bool{}
	for rows.Next() {
		var agentID string
		if err := rows.Scan(&agentID); err != nil {
			return nil, errors.Join(fmt.Errorf("callmeter store %s: scan settled agent: %w", s.path, err), rows.Close())
		}
		settled[agentID] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read settled agents: %w", s.path, err)
	}
	return settled, nil
}

// callIDs lists the calls carrying requestID; a provisional key's own first
// tool_use_id is always included, since that call's row may not be written yet.
func (s *Store) callIDs(ctx context.Context, requestID string) ([]string, error) {
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT tool_use_id FROM calls WHERE request_id = ? ORDER BY ts, tool_use_id",
		requestID,
	)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: list calls of request %q: %w", s.path, requestID, err)
	}
	var ids []string
	seen := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Join(
				fmt.Errorf("callmeter store %s: scan call of request %q: %w", s.path, requestID, err),
				rows.Close(),
			)
		}
		ids = append(ids, id)
		seen[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read calls of request %q: %w", s.path, requestID, err)
	}
	if first, ok := strings.CutPrefix(requestID, PendingPrefix); ok && first != "" && !seen[first] {
		ids = append([]string{first}, ids...)
	}
	return ids, nil
}

// nullable is s as a bound value: NULL when it is empty.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// KnownMarks is the set of entry ids of sessionID's compactions, Stop-hook
// summaries and turn durations already stored: the marks a transcript pass
// need not write again (TranscriptMarks.Since). It reads outside any
// transaction; a store whose schema is incomplete holds no mark, so its set is
// empty.
func (s *Store) KnownMarks(ctx context.Context, sessionID string) (map[string]bool, error) {
	known := map[string]bool{}
	if !s.complete {
		return known, nil
	}
	for _, table := range []string{"compactions", "stop_hooks", "turn_durations"} {
		rows, err := s.db.QueryContext(ctx, "SELECT entry_id FROM "+table+" WHERE session_id = ?", sessionID)
		if err != nil {
			return nil, fmt.Errorf("callmeter store %s: read known %s of %q: %w", s.path, table, sessionID, err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, errors.Join(fmt.Errorf("callmeter store %s: read known %s of %q: %w", s.path, table, sessionID, err), rows.Close())
			}
			known[id] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("callmeter store %s: read known %s of %q: %w", s.path, table, sessionID, err)
		}
	}
	return known, nil
}

// Since is the marks a sweep with first-run time since writes: the compactions,
// Stop-hook summaries and turn durations older than since are dropped (the
// requests sweep's rule: what predates callmeter's first sight of the session
// is not back-filled; a mark whose time is unknown, TS 0, cannot be judged and
// stays), and so is each whose entry id is known (KnownMarks).
// The cost-state stays: it is cumulative, so the last one read is the one to
// write whenever it is read.
func (m TranscriptMarks) Since(since int64, known map[string]bool) TranscriptMarks {
	keep := func(ts int64, id string) bool { return (ts == 0 || ts >= since) && !known[id] }
	out := TranscriptMarks{Cost: m.Cost}
	for _, c := range m.Compactions {
		if keep(c.TS, c.EntryID) {
			out.Compactions = append(out.Compactions, c)
		}
	}
	for _, h := range m.StopHooks {
		if keep(h.TS, h.EntryID) {
			out.StopHooks = append(out.StopHooks, h)
		}
	}
	for _, d := range m.TurnDurations {
		if keep(d.TS, d.EntryID) {
			out.TurnDurations = append(out.TurnDurations, d)
		}
	}
	return out
}

// Empty reports whether m holds nothing to write.
func (m TranscriptMarks) Empty() bool {
	return len(m.Compactions) == 0 && len(m.StopHooks) == 0 && len(m.TurnDurations) == 0 && m.Cost == nil
}

// markTS is a mark's ts column: NULL for TS 0, a time the transcript did not
// give.
func markTS(ts int64) any {
	if ts == 0 {
		return nil
	}
	return ts
}

// PutMarks writes the marks a transcript pass read (Since having filtered
// them): each compaction, Stop-hook summary with its hook runs, and turn
// duration once by its entry id, and, for the main chat (agentID ""), the
// session's cost-state over the stored one, stamped now (Unix ms): the
// cost-state is cumulative and async hooks land in any order, so an arrival
// that read an earlier state (a smaller wall_ms) leaves the stored one, and
// among equal states ts keeps the latest stamp. agentID is
// NULL for the main chat. A store whose schema is incomplete holds none of the
// tables: PutMarks writes nothing there.
func (t *Tx) PutMarks(ctx context.Context, sessionID, agentID, seatDir string, now int64, m TranscriptMarks) error {
	if !t.complete || sessionID == "" {
		return nil
	}
	fail := func(what string, err error) error {
		return fmt.Errorf("callmeter store %s: write %s of %q: %w", t.path, what, sessionID, err)
	}
	seat := bound{column: "sessions.seat_dir", value: nullable(seatDir)}
	prepare := func(query string) (*doorStmt, error) { return t.tx.PrepareContext(ctx, query) }
	if len(m.Compactions) > 0 {
		stmt, err := prepare(`INSERT OR IGNORE INTO compactions
			(entry_id, session_id, agent_id, ts, trigger, pre_tokens, post_tokens, cumulative_dropped_tokens, duration_ms, seat_dir)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fail("compactions", err)
		}
		for _, c := range m.Compactions {
			_, err := stmt.ExecContext(ctx, c.EntryID, sessionID, nullable(agentID), markTS(c.TS), nullable(c.Trigger),
				c.PreTokens, c.PostTokens, c.CumulativeDroppedTokens, c.DurationMS, seat)
			if err != nil {
				return errors.Join(fail("compactions", err), stmt.Close())
			}
		}
		if err := stmt.Close(); err != nil {
			return fail("compactions", err)
		}
		if err := t.dropSupersededCompactions(ctx, sessionID, agentID); err != nil {
			return err
		}
	}
	if len(m.StopHooks) > 0 {
		hooks, err := prepare(`INSERT OR IGNORE INTO stop_hooks
			(entry_id, session_id, agent_id, prompt_id, ts, hook_count, hook_errors, seat_dir)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fail("stop hooks", err)
		}
		runs, err := prepare(`INSERT OR IGNORE INTO stop_hook_runs (entry_id, seq, ts, name, command_bytes, duration_ms)
			VALUES (?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return errors.Join(fail("stop hooks", err), hooks.Close())
		}
		writeAll := func() error {
			for _, h := range m.StopHooks {
				if _, err := hooks.ExecContext(ctx, h.EntryID, sessionID, nullable(agentID), nullable(h.PromptID), markTS(h.TS),
					h.HookCount, h.HookErrors, seat); err != nil {
					return err
				}
				for i, run := range h.Hooks {
					if _, err := runs.ExecContext(ctx, h.EntryID, i+1, markTS(h.TS), bound{"stop_hook_runs.name", hookRow(h.EntryID, i+1), run.Name}, run.CommandBytes, run.DurationMS); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := errors.Join(writeAll(), runs.Close(), hooks.Close()); err != nil {
			return fail("stop hooks", err)
		}
	}
	if len(m.TurnDurations) > 0 {
		stmt, err := prepare(`INSERT OR IGNORE INTO turn_durations
			(entry_id, session_id, agent_id, prompt_id, ts, duration_ms, message_count, background_agents, seat_dir)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fail("turn durations", err)
		}
		for _, d := range m.TurnDurations {
			_, err := stmt.ExecContext(ctx, d.EntryID, sessionID, nullable(agentID), nullable(d.PromptID), markTS(d.TS),
				d.DurationMS, d.MessageCount, d.BackgroundAgents, seat)
			if err != nil {
				return errors.Join(fail("turn durations", err), stmt.Close())
			}
		}
		if err := stmt.Close(); err != nil {
			return fail("turn durations", err)
		}
	}
	if m.Cost != nil && agentID == "" {
		var modelCosts any
		if len(m.Cost.ModelCosts) > 0 {
			encoded, err := json.Marshal(m.Cost.ModelCosts)
			if err != nil {
				return fail("session cost", err)
			}
			modelCosts = string(encoded)
		}
		if _, err := t.tx.ExecContext(ctx, `INSERT INTO session_costs
			(session_id, ts, started, cost_usd, api_ms, api_no_retry_ms, tool_ms, wall_ms, model_costs, seat_dir)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET ts = MAX(session_costs.ts, excluded.ts), started = excluded.started,
				cost_usd = excluded.cost_usd, api_ms = excluded.api_ms, api_no_retry_ms = excluded.api_no_retry_ms,
				tool_ms = excluded.tool_ms, wall_ms = excluded.wall_ms, model_costs = excluded.model_costs,
				seat_dir = COALESCE(excluded.seat_dir, session_costs.seat_dir)
			WHERE excluded.wall_ms IS NULL OR session_costs.wall_ms IS NULL OR excluded.wall_ms >= session_costs.wall_ms`,
			sessionID, now, m.Cost.Started, m.Cost.CostUSD, m.Cost.APIMS, m.Cost.APINoRetryMS, m.Cost.ToolMS, m.Cost.WallMS,
			modelCosts, seat); err != nil {
			return fail("session cost", err)
		}
	}
	return nil
}

// compactionDrop is how far a stream's context may fall between two requests
// before the fall is read as a compaction: the growth of the calls' results is
// then unknown, not zero.
const compactionDrop = 5000

// previousRequestSQL and nextRequestSQL find the stream's request just before
// and just after the one at ?3: ?1 the session, ?2 the agent (NULL for the
// main chat), ?4 the request itself. A provisional request is a neighbour (it
// stands between two others until it resolves); a side call row of the cost
// ledger is not, and neither is a request of the same ts.
const (
	previousRequestSQL = `SELECT request_id FROM requests
	WHERE session_id = ?1 AND agent_id IS ?2 AND ts < ?3 AND request_id != ?4
	AND source IS NOT 'ledger' ORDER BY ts DESC LIMIT 1`
	nextRequestSQL = `SELECT request_id FROM requests
	WHERE session_id = ?1 AND agent_id IS ?2 AND ts > ?3 AND request_id != ?4
	AND source IS NOT 'ledger' ORDER BY ts ASC LIMIT 1`
)

// requestCallsSQL lists the calls a request issued by tool_use_id, the order
// the split hands out its rounding in, which no later column fill can move.
const requestCallsSQL = `SELECT tool_use_id, bytes_delivered FROM calls WHERE request_id = ?1 ORDER BY tool_use_id`

// streamRow is the stored row of a request as its stream's call results
// read it.
type streamRow struct {
	id                                                                  string
	session, agent, model, source                                       sql.NullString
	ts, context, output, input, read, create, write5m, write1h, pending sql.NullInt64
	cost                                                                sql.NullInt64
}

// inStream reports whether the request belongs to a stream: a session and a
// ts, and no side call row of the cost ledger.
func (r streamRow) inStream() bool {
	return r.session.Valid && r.ts.Valid && r.source.String != SourceLedger
}

// settled reports whether the request is a resolved one: not provisional.
func (r streamRow) settled() bool {
	return r.pending.Int64 == 0 && !strings.HasPrefix(r.id, PendingPrefix)
}

// streamRowOf reads request requestID, ok false when it has no row.
func (t *Tx) streamRowOf(ctx context.Context, requestID string) (streamRow, bool, error) {
	r := streamRow{id: requestID}
	err := t.tx.QueryRowContext(ctx,
		`SELECT session_id, agent_id, ts, model, context_tokens, output_tokens, input_tokens, cache_read_tokens, cache_creation_tokens,
			cache_creation_5m_tokens, cache_creation_1h_tokens, pending, source, cost_usd_micros
		FROM requests WHERE request_id = ?`, requestID).
		Scan(&r.session, &r.agent, &r.ts, &r.model, &r.context, &r.output, &r.input, &r.read, &r.create,
			&r.write5m, &r.write1h, &r.pending, &r.source, &r.cost)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, fmt.Errorf("callmeter store %s: read request %q for its stream's call results: %w", t.path, requestID, err)
	}
	return r, true, nil
}

// neighbour is the stream request next to r, before it (previousRequestSQL)
// or after it (nextRequestSQL), ok false at the stream's end.
func (t *Tx) neighbour(ctx context.Context, r streamRow, query string) (streamRow, bool, error) {
	var id string
	err := t.tx.QueryRowContext(ctx, query, r.session.String, nullableString(r.agent), r.ts.Int64, r.id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return streamRow{}, false, nil
	}
	if err != nil {
		return streamRow{}, false, fmt.Errorf("callmeter store %s: find the request next to %q: %w", t.path, r.id, err)
	}
	return t.streamRowOf(ctx, id)
}

// writeCallResults, run when request requestID is written, sets what the
// results of the calls on both sides of it cost the context: the calls of the
// stream's previous request, which this one follows, and its own calls, which
// the stream's next request follows (fillCallResults). Both sides are written
// because async hooks store a stream's requests in any order: whichever of two
// neighbours lands last fills the pair, so the values are those of the stored
// rows, never of their arrival. A request outside a stream writes nothing.
func (t *Tx) writeCallResults(ctx context.Context, requestID string) error {
	if !t.complete {
		return nil
	}
	r, ok, err := t.streamRowOf(ctx, requestID)
	if err != nil || !ok || !r.inStream() {
		return err
	}
	previous, ok, err := t.neighbour(ctx, r, previousRequestSQL)
	if err != nil {
		return err
	}
	if ok {
		if err := t.fillCallResults(ctx, previous, &r); err != nil {
			return err
		}
	}
	return t.callResultsOf(ctx, r)
}

// refreshCallResults, run when a call of request requestID gains or loses its
// link to it or its delivered size, sets the results of that request's calls
// again from the stream's next request.
func (t *Tx) refreshCallResults(ctx context.Context, requestID string) error {
	if !t.complete || requestID == "" {
		return nil
	}
	r, ok, err := t.streamRowOf(ctx, requestID)
	if err != nil || !ok || !r.inStream() {
		return err
	}
	return t.callResultsOf(ctx, r)
}

// callResultsOf sets the results of r's calls from the stream's request after r.
func (t *Tx) callResultsOf(ctx context.Context, r streamRow) error {
	next, ok, err := t.neighbour(ctx, r, nextRequestSQL)
	if err != nil {
		return err
	}
	if !ok {
		return t.fillCallResults(ctx, r, nil)
	}
	return t.fillCallResults(ctx, r, &next)
}

// fillCallResults gives the calls request r issued what their results cost the
// context, read from next, the stream's request after r: result_tokens, the
// growth of the context from r to next past r's output (clamped at 0; NULL
// when the context fell by more than compactionDrop, a compaction, or a count
// is unknown), result_basis ('exact' when r issued one call; 'split' when it
// issued several, the tokens divided by each call's bytes_delivered, NULL
// tokens when a size is unknown), and result_write_micros, those tokens at
// next's average cache-write price (NULL when next carries no price). With no
// next yet, or either request provisional, the growth is not known and all
// three are NULL: a provisional request stands between the two it will
// separate once resolved. Indexed lookups only, since a hook runs this under
// the store's write lock.
func (t *Tx) fillCallResults(ctx context.Context, r streamRow, next *streamRow) error {
	type issued struct {
		id        string
		delivered sql.NullInt64
	}
	var calls []issued
	rows, err := t.tx.QueryContext(ctx, requestCallsSQL, r.id)
	if err != nil {
		return fmt.Errorf("callmeter store %s: list the calls of request %q: %w", t.path, r.id, err)
	}
	for rows.Next() {
		var c issued
		if err := rows.Scan(&c.id, &c.delivered); err != nil {
			return errors.Join(fmt.Errorf("callmeter store %s: read a call of request %q: %w", t.path, r.id, err), rows.Close())
		}
		calls = append(calls, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("callmeter store %s: list the calls of request %q: %w", t.path, r.id, err)
	}
	if len(calls) == 0 {
		return nil
	}
	shares := make([]*int64, len(calls))
	var basis any
	var perToken float64
	priced := false
	if next != nil && r.settled() && next.settled() {
		var growth *int64
		if next.context.Valid && r.context.Valid && r.output.Valid {
			if delta := next.context.Int64 - r.context.Int64 - r.output.Int64; delta >= -compactionDrop {
				growth = Ptr(max(delta, 0))
			}
		}
		if next.cost.Valid && next.model.Valid && next.input.Valid {
			var w5, w1 *int64
			if next.write5m.Valid {
				w5 = &next.write5m.Int64
			}
			if next.write1h.Valid {
				w1 = &next.write1h.Int64
			}
			perToken, priced = WritePriceMicros(next.model.String, next.input.Int64, next.read.Int64, next.create.Int64, w5, w1)
		}
		if len(calls) == 1 {
			basis, shares[0] = "exact", growth
		} else {
			basis = "split"
			var total int64
			known := true
			for _, c := range calls {
				known = known && c.delivered.Valid
				total += c.delivered.Int64
			}
			if growth != nil && known && total > 0 {
				var seen, given int64
				for i, c := range calls {
					seen += c.delivered.Int64
					upTo := int64(math.Round(float64(*growth) * float64(seen) / float64(total)))
					shares[i] = Ptr(upTo - given)
					given = upTo
				}
			}
		}
	}
	for i, c := range calls {
		var micros any
		if shares[i] != nil && priced {
			micros = int64(math.Round(float64(*shares[i]) * perToken))
		}
		var tokens any
		if shares[i] != nil {
			tokens = *shares[i]
		}
		if _, err := t.tx.ExecContext(ctx,
			`UPDATE calls SET result_tokens = ?1, result_basis = ?2, result_write_micros = ?3 WHERE tool_use_id = ?4
			AND (result_tokens IS NOT ?1 OR result_basis IS NOT ?2 OR result_write_micros IS NOT ?3)`,
			tokens, basis, micros, c.id); err != nil {
			return fmt.Errorf("callmeter store %s: give call %q the cost of its result: %w", t.path, c.id, err)
		}
	}
	return nil
}

// nullableString is a nullable string column as a bound value.
func nullableString(s sql.NullString) any {
	if !s.Valid {
		return nil
	}
	return s.String
}
