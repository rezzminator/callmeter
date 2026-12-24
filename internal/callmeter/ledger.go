package callmeter

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// The cost ledger is another tool's optional data: a directory of
// `{session_id}.jsonl` files, one JSON line per API call, each with Claude
// Code's own price of the call. callmeter reads it and never writes there; a
// missing directory is "no ledger", never an error and never a smaller number.
// A call the ledger holds and no transcript records (a side call: a WebSearch
// or WebFetch helper, an agent summary, a prompt suggestion) becomes a requests
// row with source 'ledger'; a call a transcript records keeps its own row,
// priced by the ledger. docs/design.md § The cost ledger.

// ledgerFields are the keys of a ledger line callmeter reads (parseLedgerLine
// names each); a line's other keys are ignored and never stored. Every one but
// RequestID is nil when the line did not carry it in a form callmeter reads.
type ledgerFields struct {
	RequestID     *string
	TS            *string
	AgentID       *string
	QuerySource   *string
	Model         *string
	Input         *int64
	Output        *int64
	CacheRead     *int64
	CacheCreation *int64
	Cost          *int64
	Join          *string
}

// ledgerRow is one ledger line naming a request id: the file's session and the
// line's fields; at is zero when the line's ts is unknown.
type ledgerRow struct {
	ledgerFields
	id      string
	session string
	at      time.Time
	rank    int
	partial bool  // a field of the line was unknown (parseLedgerLine)
	file    int64 // the ledger_files row of its file
	start   int64 // the byte its line starts at
}

// keeps reports whether r takes the place of prior, an earlier line of the same
// request id: a better join does, and at the same join a later line does unless
// it is partial and prior is not, so no unknown field takes a known one back.
func (r ledgerRow) keeps(prior ledgerRow) bool {
	return r.rank > prior.rank || r.rank == prior.rank && (!r.partial || prior.partial)
}

// inWindow reports whether r is inside a retention window starting at cutoff:
// at or after it, or of an unknown ts, which no window can judge.
func (r ledgerRow) inWindow(cutoff time.Time) bool { return r.at.IsZero() || !r.at.Before(cutoff) }

// UnknownLedgerAgent is the agent_id a ledger row carries when its log half
// arrived and its agent could not be learned.
const UnknownLedgerAgent = "?"

// The largest count and price a ledger line may carry. Real calls are far
// below them (a million-token context is 1e6; a 1e9 USD call is not a call),
// and they keep every sum and conversion of one line inside int64: the three
// counts of context_tokens add to at most 3e12, a count times the dearest rate
// per token stays near 1e14 micros, and no price reaches the range where
// PriceMicros's float64 to int64 conversion is implementation-defined. A sum
// over many lines is not bounded by them (about 9,000 lines at the price bound
// fill an int64). A value past either is unknown: the line is kept with that
// field NULL and counted in Partial.
const (
	maxLedgerTokens = 1_000_000_000_000
	maxLedgerMicros = 1_000_000_000_000_000
)

// joinRank orders the ledger's joins: the row with the best one wins a request
// id (a log+span line is the exact one).
func joinRank(join string) int {
	switch join {
	case "log+span":
		return 3
	case "log":
		return 2
	case "span":
		return 1
	}
	return 0
}

// LedgerSummary is what the ledger holds after one IngestLedger run, for the
// report to name: its counts cover the whole ledger, not what this run read.
type LedgerSummary struct {
	Dir     string // the directory read; "" when none could be resolved
	Present bool   // the directory exists
	// Err is why the ledger could not be read; set by the caller that ran the
	// ingest, which reports it and goes on.
	Err string
	// SchemaIncomplete: the store lacks the cost columns, so nothing was ingested.
	SchemaIncomplete bool
	Files            int   // ledger files in the directory; touched inside the retention window when one is set
	Rows             int   // distinct calls read; inside the retention window when one is set
	Faults           int   // lines skipped: not a JSON object, or naming no request_id
	Partial          int   // lines kept with a field unknown: absent, of another JSON type, past its bound, or a ts that does not parse
	SkipCause        error // why the first of the skipped files could not be read
	FilesSkipped     int   // ledger files that could not be read whole (stat, open or read failed, or no regular file): their unread calls are not counted
	Held             int   // calls a transcript of their session records
	HeldUnrecorded   int   // of Held, those the store has no request for yet: their cost is unwritten until a hook or recovery writes the request
	Side             int   // calls no transcript records: ingested as source 'ledger' requests
	Unreadable       int   // sessions whose transcripts could not be read whole (none named, a file unread, a requestId line not JSON): their unknown calls count as side calls
	// What the scope's bound left for the next run: ledger files with lines not
	// read, transcripts not read, and calls not decided for want of either.
	FilesLeft, TranscriptsLeft, CallsLeft int
	FilesRead                             int   // ledger files this run read to their end
	BytesRead                             int64 // bytes of ledger files this run read
}

// IngestLedger is IngestLedgerScoped with no bound.
func (s *Store) IngestLedger(ctx context.Context, dir string, now time.Time) (LedgerSummary, error) {
	return s.IngestLedgerScoped(ctx, dir, now, LedgerScope{})
}

// IngestLedgerScoped brings what is new in the cost ledger in dir into the
// store within scope, idempotently, each ledger line and each transcript read
// once (ledgerRun):
//  1. the lines added since the last run are read: a call a stored transcript
//     request holds takes the ledger's price, and a ledger row it holds is
//     dropped; a call the store does not know waits;
//  2. the transcripts, new or changed since they were read, of every session
//     with a call no transcript request holds are read for their requestIds;
//  3. a call they hold for a stored request gives it its requestId and price;
//     one no transcript holds is written as a 'ledger' request, at the ledger's
//     price (the table's when its cost has not arrived yet).
//
// With a retention set (SetRetention) only calls inside its window are taken, so
// the prune never takes one out for the next run to bring back. dir "" and a
// missing dir are "no ledger"; a dir that cannot be read is an error.
func (s *Store) IngestLedgerScoped(ctx context.Context, dir string, now time.Time, scope LedgerScope) (LedgerSummary, error) {
	sum := LedgerSummary{Dir: dir}
	if dir == "" {
		return sum, nil
	}
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return sum, nil
	}
	if err != nil {
		return sum, fmt.Errorf("callmeter ledger: stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return sum, fmt.Errorf("callmeter ledger: %s is not a directory", dir)
	}
	sum.Present = true
	if !s.complete {
		sum.SchemaIncomplete = true
		return sum, nil
	}
	bounded, cancel := ctx, context.CancelFunc(func() {})
	if scope.Limit > 0 {
		bounded, cancel = context.WithTimeout(ctx, scope.Limit)
	}
	defer cancel()
	r := &ledgerRun{s: s, dir: dir, cutoff: s.retentionFloor(now), scope: scope, sum: &sum, bounded: bounded, started: clock.Real.Now(),
		unscanned: map[int64]bool{}}
	if err := r.run(ctx); err != nil {
		return sum, err
	}
	left := sum.FilesLeft + sum.TranscriptsLeft + sum.CallsLeft
	if sum.BytesRead > 0 || left > 0 {
		pluginlog.From(ctx).Record(pluginlog.Row{Level: "info", Event: "ledger-end", Msg: "the cost ledger was brought in as far as this run came",
			Where: "internal/callmeter/ledger.go#IngestLedgerScoped",
			Detail: pluginlog.Fields{pluginlog.FieldBytes: sum.BytesRead, pluginlog.FieldLeft: left,
				pluginlog.FieldDurMS: clock.Real.Now().Sub(r.started).Milliseconds()}})
	}
	return sum, nil
}

// applyReportLedger is a report run's applyLedger, and keeps where each call
// stands. Its side calls were decided before the write lock, so they are
// decided again under it: a call a request of another source holds by now (a
// hook wrote it in between) is held, priced like any held call.
func (t *Tx) applyReportLedger(ctx context.Context, fills []ledgerFill, overlay, side []ledgerRow) error {
	known, err := t.knownLedgerRequests(ctx, side)
	if err != nil {
		return err
	}
	stillSide := side[:0:0]
	for _, r := range side {
		if stored, isKnown := known[r.id]; isKnown && stored.source != SourceLedger {
			overlay = append(overlay, r)
			continue
		}
		stillSide = append(stillSide, r)
	}
	if err := t.applyLedger(ctx, fills, overlay, stillSide); err != nil {
		return err
	}
	for _, r := range stillSide {
		if err := t.keepLedgerCall(ctx, r, callSide); err != nil {
			return err
		}
	}
	for _, r := range overlay {
		if r.lesser() {
			err = t.keepLedgerCall(ctx, r, callHeld)
		} else {
			_, err = t.exec(ctx, "forget a held ledger call", "DELETE FROM ledger_calls WHERE request_id = ?", r.id)
		}
		if err != nil {
			return err
		}
	}
	for _, f := range fills {
		if _, err := t.exec(ctx, "forget a requestId a request now has", "DELETE FROM ledger_holds WHERE request_id = ?", f.apiID); err != nil {
			return err
		}
	}
	return nil
}

// ledgerFill gives the stored transcript request messageID the requestId apiID.
type ledgerFill struct{ apiID, messageID string }

// applyLedger writes what an ingest decided, in the order the report run
// settled on: the requestIds of the transcript requests that lack theirs, the
// ledger price (and the drop of a ledger row a transcript request now holds)
// for each held call, and each side call as a 'ledger' request. Each statement
// is prepared once per applyLedger, however many rows it writes: a report run
// applies hundreds of thousands of calls, and parsing each statement again for
// each row was most of the step's time.
func (t *Tx) applyLedger(ctx context.Context, fills []ledgerFill, overlay, side []ledgerRow) (err error) {
	prepare := func(query, what string) *sql.Stmt {
		if err != nil {
			return nil
		}
		stmt, prepErr := t.tx.PrepareContext(ctx, query)
		if prepErr != nil {
			err = fmt.Errorf("callmeter store %s: prepare to %s: %w", t.path, what, prepErr)
			return nil
		}
		return stmt
	}
	fill := prepare(`UPDATE requests SET api_request_id = ?1 WHERE request_id = ?2 AND api_request_id IS NULL AND source IS NOT ?3`,
		"give requests their requestId")
	drop := prepare(`DELETE FROM requests WHERE request_id = ?1 AND source = ?2
			AND EXISTS (SELECT 1 FROM requests t WHERE t.api_request_id = ?1 AND t.source IS NOT ?2)`,
		"drop ledger rows held by a transcript")
	price := prepare(`UPDATE requests SET cost_usd_micros = ?1, cost_source = ?2, query_source = ?3
			WHERE api_request_id = ?4 AND source IS NOT ?2
			AND (cost_source IS NOT ?2 OR cost_usd_micros IS NOT ?1 OR query_source IS NOT ?3)`,
		"price requests from the ledger")
	upsert := prepare(upsertSideCallSQL, "write ledger requests")
	defer func() {
		for _, stmt := range []*sql.Stmt{fill, drop, price, upsert} {
			if stmt == nil {
				continue
			}
			if closeErr := stmt.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("callmeter store %s: close a ledger statement: %w", t.path, closeErr))
			}
		}
	}()
	if err != nil {
		return err
	}
	for _, f := range fills {
		if _, err := fill.ExecContext(ctx, f.apiID, f.messageID, SourceLedger); err != nil {
			return fmt.Errorf("callmeter store %s: give request %q its requestId: %w", t.path, f.messageID, err)
		}
	}
	for _, r := range overlay {
		if _, err := drop.ExecContext(ctx, r.id, SourceLedger); err != nil {
			return fmt.Errorf("callmeter store %s: drop ledger row %q held by a transcript: %w", t.path, r.id, err)
		}
		if r.Cost == nil {
			continue
		}
		if _, err := price.ExecContext(ctx, *r.Cost, SourceLedger, nullablePtr(r.QuerySource), r.id); err != nil {
			return fmt.Errorf("callmeter store %s: price request of %q from the ledger: %w", t.path, r.id, err)
		}
	}
	for _, r := range side {
		if err := t.upsertSideCall(ctx, upsert, r); err != nil {
			return err
		}
	}
	return nil
}

// nullablePtr is an optional string as a bound value: NULL when it is absent or empty.
func nullablePtr(s *string) any {
	if s == nil {
		return nil
	}
	return nullable(*s)
}

// upsertSideCallSQL is upsertSideCall's statement.
const upsertSideCallSQL = `INSERT INTO requests (request_id, session_id, agent_id, ts, model, input_tokens, cache_read_tokens,
			cache_creation_tokens, context_tokens, output_tokens, pending, source, api_request_id, query_source,
			cost_usd_micros, cost_source)
		SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, 0, ?11, ?1, ?12, ?13, ?14
		WHERE NOT EXISTS (SELECT 1 FROM requests t WHERE t.api_request_id = ?1 AND t.source IS NOT ?11)
		ON CONFLICT(request_id) DO UPDATE SET session_id = excluded.session_id, agent_id = excluded.agent_id,
			ts = excluded.ts, model = excluded.model, input_tokens = excluded.input_tokens,
			cache_read_tokens = excluded.cache_read_tokens, cache_creation_tokens = excluded.cache_creation_tokens,
			context_tokens = excluded.context_tokens, output_tokens = excluded.output_tokens,
			query_source = excluded.query_source, cost_usd_micros = excluded.cost_usd_micros,
			cost_source = excluded.cost_source
		WHERE requests.source = ?11 AND ` + sideCallDiffers

// sideCallDiffers is the condition that a stored requests row is not the side
// call bound as sideCallArgs.
const sideCallDiffers = `(requests.session_id IS NOT ?2 OR requests.agent_id IS NOT ?3 OR requests.ts IS NOT ?4
			OR requests.model IS NOT ?5 OR requests.input_tokens IS NOT ?6 OR requests.cache_read_tokens IS NOT ?7
			OR requests.cache_creation_tokens IS NOT ?8 OR requests.output_tokens IS NOT ?10 OR requests.query_source IS NOT ?12
			OR requests.cost_usd_micros IS NOT ?13 OR requests.cost_source IS NOT ?14)`

// upsertSideCall writes a ledger row no transcript holds as a requests row,
// keyed by its request id; a row already there (a source 'ledger' one) is
// brought up to date, any other row is left alone. The caller decided that no
// transcript holds the call before it took the write lock, so the statement
// decides again under it: nothing is written (inserted or updated) while a
// request of another source holds the call's requestId, the guard the overlay
// DELETE of applyLedger shares, so a hook that gave a transcript request the
// call in between leaves it counted once.
func (t *Tx) upsertSideCall(ctx context.Context, upsert *sql.Stmt, r ledgerRow) error {
	if _, err := upsert.ExecContext(ctx, r.sideCallArgs()...); err != nil {
		return fmt.Errorf("callmeter store %s: write ledger request %q: %w", t.path, r.id, err)
	}
	return nil
}

// sideCallArgs is r as upsertSideCallSQL's arguments, in their order.
func (r ledgerRow) sideCallArgs() []any {
	var agent any
	if r.AgentID != nil && *r.AgentID != "" {
		agent = *r.AgentID
	}
	model := ""
	if r.Model != nil {
		model = *r.Model
	}
	// A field the line did not carry readably is NULL, and so is what needs it.
	counted := r.Input != nil && r.Output != nil && r.CacheRead != nil && r.CacheCreation != nil
	var cost, source, contextTokens, ts any
	switch {
	case r.Cost != nil:
		cost, source = *r.Cost, SourceLedger
	case counted:
		if micros, ok := PriceMicros(model, *r.Input, *r.Output, *r.CacheRead, *r.CacheCreation, nil, nil); ok {
			cost, source = micros, CostSourceTable
		}
	}
	if r.Input != nil && r.CacheRead != nil && r.CacheCreation != nil {
		contextTokens = *r.Input + *r.CacheRead + *r.CacheCreation
	}
	if !r.at.IsZero() {
		ts = r.at.UnixMilli()
	}
	return []any{
		r.id, r.session, agent, ts, nullablePtr(r.Model), r.Input, r.CacheRead, r.CacheCreation,
		contextTokens, r.Output, SourceLedger, nullablePtr(r.QuerySource), cost, source,
	}
}

// skip counts a ledger file that could not be read whole, keeping the first
// cause.
func (sum *LedgerSummary) skip(err error) {
	sum.FilesSkipped++
	if sum.SkipCause == nil {
		sum.SkipCause = err
	}
}

// parseLedgerLine reads one ledger line; ok is false only for a line that is
// not a JSON object or names no request_id, the one field a row is keyed by.
// Every other field is read on its own: one absent where the contract requires
// it (ts and the four counts), of another JSON type, or past its bound (a
// count above maxLedgerTokens, a price above maxLedgerMicros), and a ts that is
// no RFC 3339 time, is kept unknown (nil; at zero) and partial says so, the
// rest of the line standing.
func parseLedgerLine(line []byte, session string) (row ledgerRow, partial, ok bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(line), &raw); err != nil || raw == nil {
		return ledgerRow{}, false, false
	}
	var f ledgerFields
	if f.RequestID = ledgerField[string](raw, "request_id", true, &partial); f.RequestID == nil || *f.RequestID == "" {
		return ledgerRow{}, false, false
	}
	bounded := func(key string, bound int64) *int64 {
		value := ledgerField[int64](raw, key, true, &partial)
		if value != nil && (*value < 0 || *value > bound) {
			partial = true
			return nil
		}
		return value
	}
	f.TS = ledgerField[string](raw, "ts", true, &partial)
	f.AgentID = ledgerField[string](raw, "agent_id", false, &partial)
	f.QuerySource = ledgerField[string](raw, "query_source", false, &partial)
	f.Model = ledgerField[string](raw, "model", false, &partial)
	f.Input = bounded("input_tokens", maxLedgerTokens)
	f.Output = bounded("output_tokens", maxLedgerTokens)
	f.CacheRead = bounded("cache_read_tokens", maxLedgerTokens)
	f.CacheCreation = bounded("cache_creation_tokens", maxLedgerTokens)
	f.Join = ledgerField[string](raw, "join", false, &partial)
	if f.Cost = ledgerField[int64](raw, "cost_usd_micros", false, &partial); f.Cost != nil && (*f.Cost < 0 || *f.Cost > maxLedgerMicros) {
		f.Cost, partial = nil, true
	}
	var at time.Time
	if f.TS != nil {
		parsed, err := time.Parse(time.RFC3339Nano, *f.TS)
		if err != nil {
			partial = true
		} else {
			at = parsed
		}
	}
	join := ""
	if f.Join != nil {
		join = *f.Join
	}
	return ledgerRow{ledgerFields: f, id: *f.RequestID, session: session, at: at, rank: joinRank(join), partial: partial}, partial, true
}

// ledgerField is key of a ledger line's fields decoded as a T (decodeField):
// nil when absent, null or of another JSON type. bad is set for a value there
// that is not a T, and, when required, for an absent or null one.
func ledgerField[T any](raw map[string]json.RawMessage, key string, required bool, bad *bool) *T {
	var mistyped []error
	out := decodeField[*T](raw, key, &mistyped)
	if len(mistyped) > 0 || (out == nil && required) {
		*bad = true
	}
	return out
}

// transcriptScan is one transcript's scanRequestIDs: what to read, then what
// the scan found.
type transcriptScan struct {
	path string
	info fs.FileInfo // taken before the read
	kept *ledgerFile // what an earlier run kept of it; nil for none

	found map[string]string
	next  ledgerFile // its row after this scan
	fresh bool       // read from its start
	done  bool       // read to its end, or never will be (err)
	cut   bool       // the run's time ended first: next says how far it came
	err   error
}

// scan reads the transcript's lines past the ones read before, all of them
// when it was replaced.
func (scan *transcriptScan) scan(ctx context.Context) {
	scan.next = ledgerFile{path: scan.path, kind: transcriptKind, size: -1}
	file, err := openRegular(scan.path)
	if err != nil {
		scan.err, scan.done = err, true
		return
	}
	defer file.Close()
	scan.fresh = true
	if scan.kept != nil {
		same, err := scan.kept.continues(file, scan.info)
		if err != nil {
			scan.err, scan.done = err, true
			return
		}
		if same {
			scan.fresh, scan.next.readTo, scan.next.faults = false, scan.kept.readTo, scan.kept.faults
		}
	}
	var bad int
	scan.found, scan.next.readTo, bad, scan.err = scanRequestIDs(ctx, file, scan.next.readTo)
	scan.next.faults += int64(bad)
	if scan.cut = scan.err != nil && ctx.Err() != nil; scan.err != nil && !scan.cut {
		scan.done = true
		return
	}
	tail, err := keptHash(file, scan.next.readTo)
	if err != nil {
		scan.err, scan.cut, scan.done = err, false, true
		return
	}
	scan.next.tail = tail
	if !scan.cut {
		scan.done = true
		scan.next.size, scan.next.mtime = scan.info.Size(), scan.info.ModTime().UnixNano()
	}
}

// scanRequestIDs reads a transcript from byte from, the start of a line, for
// the requestId of each assistant message it records, mapped to the message's
// id. Nothing else of a line is kept. bad counts the lines naming a requestId
// that are not JSON (a torn or malformed line): their calls, if any, are not
// among found. A final line with no newline is a writer mid-append (readLines),
// never a torn one, and lies past readTo, the end of the last complete line.
// ctx's end stops the read with its error; what was read until then stands.
func scanRequestIDs(ctx context.Context, file *os.File, from int64) (found map[string]string, readTo int64, bad int, err error) {
	found, readTo = map[string]string{}, from
	marker := []byte(`"requestId"`)
	lines, err := readLines(ctxReader{ctx, io.NewSectionReader(file, from, 1<<62)}, file.Name(), from, false, func(line []byte) error {
		if bytes.HasSuffix(line, []byte("\n")) {
			readTo += int64(len(line))
		}
		if !bytes.Contains(line, marker) {
			return nil
		}
		var entry struct {
			Type      string `json:"type"`
			RequestID string `json:"requestId"`
			Message   struct {
				ID string `json:"id"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return err
		}
		if entry.Type == "assistant" && entry.RequestID != "" && entry.Message.ID != "" {
			found[entry.RequestID] = entry.Message.ID
		}
		return nil
	})
	if lines != nil {
		bad = lines.Count
	}
	if err != nil {
		return found, readTo, bad, fmt.Errorf("callmeter ledger: %w", err)
	}
	return found, readTo, bad, nil
}

// ctxReader reads r until ctx ends, then fails with ctx's error.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// PriceUnpriced prices from the table every settled request that has no price
// yet (a row stored before the price columns existed), and counts the settled
// requests of a model the table does not list, which stay unpriced. It never
// prices a GPT row (neither counts it): the price is forward only, and every
// GPT request stored before the list named its models keeps its NULL.
func (s *Store) PriceUnpriced(ctx context.Context) (priced, unpriced int, err error) {
	if !s.complete {
		return 0, 0, nil
	}
	type unpricedRow struct {
		id                          string
		model                       string
		input, output, read, create int64
		write5m, write1h            sql.NullInt64
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT request_id, model, input_tokens, output_tokens, COALESCE(cache_read_tokens, 0), COALESCE(cache_creation_tokens, 0),
			cache_creation_5m_tokens, cache_creation_1h_tokens
		FROM requests WHERE cost_source IS NULL AND COALESCE(pending, 0) = 0 AND model IS NOT NULL AND model != '' AND lower(model) NOT LIKE 'gpt-%'
		AND input_tokens IS NOT NULL AND output_tokens IS NOT NULL`)
	if err != nil {
		return 0, 0, fmt.Errorf("callmeter store %s: list requests to price: %w", s.path, err)
	}
	var todo []unpricedRow
	for rows.Next() {
		var r unpricedRow
		if err := rows.Scan(&r.id, &r.model, &r.input, &r.output, &r.read, &r.create, &r.write5m, &r.write1h); err != nil {
			return 0, 0, errors.Join(fmt.Errorf("callmeter store %s: read a request to price: %w", s.path, err), rows.Close())
		}
		todo = append(todo, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, 0, fmt.Errorf("callmeter store %s: list requests to price: %w", s.path, err)
	}
	type price struct {
		id     string
		micros int64
	}
	var prices []price
	for _, r := range todo {
		var w5, w1 *int64
		if r.write5m.Valid {
			w5 = &r.write5m.Int64
		}
		if r.write1h.Valid {
			w1 = &r.write1h.Int64
		}
		if micros, ok := PriceMicros(r.model, r.input, r.output, r.read, r.create, w5, w1); ok {
			prices = append(prices, price{r.id, micros})
		} else {
			unpriced++
		}
	}
	if len(prices) == 0 {
		return 0, unpriced, nil
	}
	err = inBatches(ctx, s, prices, func(tx *Tx, batch []price) error {
		for _, p := range batch {
			if _, err := tx.tx.ExecContext(ctx,
				"UPDATE requests SET cost_usd_micros = ?, cost_source = ? WHERE request_id = ? AND cost_source IS NULL",
				p.micros, CostSourceTable, p.id); err != nil {
				return fmt.Errorf("callmeter store %s: price request %q: %w", s.path, p.id, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, unpriced, err
	}
	return len(prices), unpriced, nil
}
