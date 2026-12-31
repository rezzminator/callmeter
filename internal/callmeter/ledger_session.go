package callmeter

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// The hooks bring the cost ledger in as a session settles, so a request carries
// Claude Code's own price when the next hook runs and not only at a report run:
// IngestLedgerSession reads the new bytes of one session's file from a byte
// offset the store keeps (sessions.ledger_offset), and does for those lines
// what IngestLedger does for the whole directory. docs/design.md § The cost
// ledger.

// LedgerReadCap bounds the bytes one IngestLedgerSession reads: the rest of a
// larger ledger file waits for the session's next hook.
const LedgerReadCap = 4 << 20

// maxLedgerSessionID bounds a session id used as a file name, as the ledger's
// writer bounds it.
const maxLedgerSessionID = 128

// errLedgerRaced says another hook of the session moved the offset first: its
// run read the same bytes, so this one leaves them.
var errLedgerRaced = errors.New("callmeter ledger: another run moved the offset")

// LedgerSessionSummary is what one IngestLedgerSession run found.
type LedgerSessionSummary struct {
	Present bool  // the session's ledger file exists
	Bytes   int64 // bytes read this run
	Offset  int64 // the offset kept after this run
	Lines   int   // complete lines read
	Faults  int   // lines skipped: not a JSON object, naming no request_id, or longer than the cap
	Partial int   // lines kept with a field unknown (parseLedgerLine)
	Held    int   // calls a stored transcript request holds: priced from the ledger
	Side    int   // calls no stored transcript request holds: ingested as source 'ledger' requests
	More    bool  // bytes remain beyond this run's cap
	Reset   bool  // the file was shorter than the kept offset, or had no line end before it (or the offset no file position): read again from its start
}

// validLedgerSessionID reports whether id may name a ledger file: 1..128
// characters of [A-Za-z0-9._-], neither "." nor "..". A session id is joined
// into a path, so it is checked first.
func validLedgerSessionID(id string) bool {
	if id == "" || len(id) > maxLedgerSessionID || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// IngestLedgerSession brings the new lines of session's file in dir into the
// store, idempotently and incrementally:
//  1. it reads at most LedgerReadCap bytes from the offset the session's row
//     keeps, only complete lines (a torn last line waits for the next run),
//     and only from a regular file; the offset is the end of a complete line,
//     so a file shorter than it, or with no line end just before it, is a
//     replaced one and is read from its start (the reset is kept even when that
//     read holds no complete line);
//  2. a call a stored transcript request holds gives it the ledger's price and
//     query source; every other call is stored as a 'ledger' request, which the
//     transcript request, once written, takes over (Tx.priceRequest);
//  3. the offset moves past the lines read in the same transaction, so a run
//     that lost the race to another hook of the session writes nothing.
//
// dir "" and a missing dir or file are "no ledger"; a path that is no regular
// file, an id that is no file name or a file that cannot be read is an error
// the caller says as a fault: the ledger is optional data, never a failed hook.
// A session the store has no row for, and a store that has not gained its
// columns yet, are left alone.
func (s *Store) IngestLedgerSession(ctx context.Context, dir, session string, now time.Time) (LedgerSessionSummary, error) {
	return s.ingestLedgerSession(ctx, dir, session, now, LedgerReadCap)
}

func (s *Store) ingestLedgerSession(ctx context.Context, dir, session string, now time.Time, limit int64) (LedgerSessionSummary, error) {
	var sum LedgerSessionSummary
	if dir == "" {
		return sum, nil
	}
	if !validLedgerSessionID(session) {
		return sum, fmt.Errorf("callmeter ledger: session id %q is not 1..%d characters of [A-Za-z0-9._-]", session, maxLedgerSessionID)
	}
	path := filepath.Join(dir, session+".jsonl")
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sum, nil
	}
	if err != nil {
		return sum, fmt.Errorf("callmeter ledger: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return sum, fmt.Errorf("callmeter ledger: %s is not a regular file", path)
	}
	sum.Present = true
	if !s.complete {
		return sum, nil
	}
	var kept sql.NullInt64
	err = s.db.QueryRowContext(ctx, "SELECT ledger_offset FROM sessions WHERE session_id = ?", session).Scan(&kept)
	if errors.Is(err, sql.ErrNoRows) {
		return sum, nil
	}
	if err != nil {
		return sum, fmt.Errorf("callmeter store %s: read the ledger offset of session %q: %w", s.path, session, err)
	}
	offset, size := kept.Int64, info.Size()
	if size < offset || offset < 0 {
		offset, sum.Reset = 0, true
	}
	sum.Offset = offset
	if size == offset && !sum.Reset {
		return sum, nil
	}
	// The kept offset is the end of a complete line, so the byte before it is a
	// newline; it is read with the new bytes, inside the same cap. When it is
	// not, the file is not the one the offset was kept for (replaced, then grown
	// past it): it is read again from its start.
	lookback := int64(0)
	if offset > 0 {
		lookback = 1
	}
	data, err := readLedgerSlice(path, offset-lookback, min(size-offset+lookback, limit))
	if err != nil {
		return sum, err
	}
	if lookback == 1 && (len(data) == 0 || data[0] != '\n') {
		offset, lookback, sum.Reset, sum.Offset = 0, 0, true, 0
		if data, err = readLedgerSlice(path, 0, min(size, limit)); err != nil {
			return sum, err
		}
	}
	data = data[lookback:]
	sum.Bytes = int64(len(data))
	end := int64(bytes.LastIndexByte(data, '\n')) + 1
	if end == 0 && int64(len(data)) >= limit-lookback {
		// A line longer than the cap is no ledger line: counted, passed to its
		// end (the offset stays at a line end). One whose end is not written yet
		// waits like any torn line.
		if lineEnd, found, err := lineEndAfter(ctx, path, offset+int64(len(data)), size); err != nil {
			return sum, err
		} else if found {
			end, sum.Faults = lineEnd-offset, 1
			data = nil
		}
	}
	sum.More = offset+end < size
	if end == 0 {
		// Only a torn line is new: nothing to apply and no offset to move, so
		// the hook takes no write lock; a reset is kept all the same.
		if sum.Reset {
			err = s.batchWithin(ctx, func(tx *Tx) error { return tx.moveLedgerOffset(ctx, session, kept.Int64, 0) })
			if errors.Is(err, errLedgerRaced) {
				return LedgerSessionSummary{Present: true}, nil
			}
			return sum, err
		}
		return sum, nil
	}
	best := map[string]ledgerRow{}
	for _, line := range bytes.Split(data[:min(end, int64(len(data)))], []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		sum.Lines++
		row, partial, ok := parseLedgerLine(line, session)
		switch {
		case !ok:
			sum.Faults++
			continue
		case partial:
			sum.Partial++
		}
		if prior, seen := best[row.id]; !seen || row.keeps(prior) {
			best[row.id] = row
		}
	}
	cutoff := s.retentionFloor(now)
	rows := make([]ledgerRow, 0, len(best))
	for _, r := range best {
		if r.inWindow(cutoff) {
			rows = append(rows, r)
		}
	}
	sum.Offset = offset + end
	err = s.batchWithin(ctx, func(tx *Tx) error {
		if err := tx.moveLedgerOffset(ctx, session, kept.Int64, sum.Offset); err != nil {
			return err
		}
		// Which calls the store holds is read under the write lock, so a report
		// run's ingest committing first cannot leave a side row beside the
		// transcript request that now holds the call.
		known, err := tx.knownLedgerRequests(ctx, rows)
		if err != nil {
			return err
		}
		var overlay, side []ledgerRow
		for _, r := range rows {
			stored, isKnown := known[r.id]
			switch {
			case isKnown && r.Cost == nil && stored.costSource == SourceLedger:
				// A half-joined line after the joined one never takes Claude Code's price back.
			case isKnown && stored.source != SourceLedger:
				sum.Held++
				overlay = append(overlay, r)
			default:
				side = append(side, r)
			}
		}
		sum.Side = len(side)
		return tx.applyLedger(ctx, nil, overlay, side)
	})
	if errors.Is(err, errLedgerRaced) {
		return LedgerSessionSummary{Present: true}, nil
	}
	return sum, err
}

// batchWithin is Batch for a ctx that may carry a deadline (SessionEnd's
// budget): the wait for a busy store's write lock ends at that deadline, since
// the store's own busy wait does not stop at it. A lock not free by then ends in
// ctx's deadline error, not IsBusy, and nothing is written; a busy answer that
// leaves the budget unspent stays IsBusy.
func (s *Store) batchWithin(ctx context.Context, fn func(*Tx) error) (err error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return s.Batch(ctx, fn)
	}
	// Deferred first, so it judges the run's whole error once the connection is
	// back. SQLite counts its wait in whole milliseconds and can give up within
	// the last one: that wait was the budget's, so it ends as ctx's deadline.
	defer func() {
		if IsBusy(err) && time.Until(deadline) <= time.Millisecond {
			<-ctx.Done()
			err = fmt.Errorf("callmeter store %s: the budget ran out waiting for the busy store (%v): %w", s.path, err, ctx.Err())
		}
	}()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("callmeter store %s: take its connection: %w", s.path, err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("callmeter store %s: release its connection: %w", s.path, closeErr))
		}
	}()
	restore, err := s.shortenBusyWait(ctx, conn, time.Until(deadline).Milliseconds())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, restore()) }()
	// BeginTx is the wait for the write lock. SQLite counts the sleeps it asked
	// for, not the time they took, and an interrupted sleep ends early: ask again,
	// with what is left, until the budget is spent.
	tx, err := conn.BeginTx(ctx, nil)
	for IsBusy(err) && time.Until(deadline) > time.Millisecond {
		// The first restore puts the store's own wait back.
		if _, err := s.shortenBusyWait(ctx, conn, time.Until(deadline).Milliseconds()); err != nil {
			return err
		}
		tx, err = conn.BeginTx(ctx, nil)
	}
	if err != nil {
		return fmt.Errorf("callmeter store %s: begin transaction: %w", s.path, err)
	}
	if err := fn(&Tx{tx: door{tx}, path: s.path, complete: s.SchemaComplete()}); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("callmeter store %s: commit: %w", s.path, err)
	}
	return nil
}

// moveLedgerOffset moves session's kept offset from old to new by a
// compare-and-swap, the first statement of a run's transaction: errLedgerRaced
// when another hook moved it first.
func (t *Tx) moveLedgerOffset(ctx context.Context, session string, old, new int64) error {
	moved, err := t.tx.ExecContext(ctx,
		"UPDATE sessions SET ledger_offset = ?1 WHERE session_id = ?2 AND COALESCE(ledger_offset, 0) IS ?3",
		new, session, old)
	if err != nil {
		return fmt.Errorf("callmeter store %s: keep the ledger offset of session %q: %w", t.path, session, err)
	}
	if n, err := moved.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, errLedgerRaced)
	}
	return nil
}

// ledgerScanChunk is the piece lineEndAfter reads at a time.
const ledgerScanChunk = 64 << 10

// lineEndAfter returns the offset just past the first newline at or after from
// in the regular file at path, looking no further than size; found is false when
// the line has no end yet. It reads in pieces and keeps nothing, so a line far
// past the cap costs time, not memory, and it stops at ctx's end (a SessionEnd
// budget) with ctx's error.
func lineEndAfter(ctx context.Context, path string, from, size int64) (end int64, found bool, err error) {
	file, err := openRegular(path)
	if err != nil {
		return 0, false, err
	}
	defer file.Close()
	chunk := make([]byte, ledgerScanChunk)
	for pos := from; pos < size; {
		if err := ctx.Err(); err != nil {
			return 0, false, fmt.Errorf("callmeter ledger: read %s for a line end: %w", path, err)
		}
		n, err := file.ReadAt(chunk[:min(int64(len(chunk)), size-pos)], pos)
		if i := bytes.IndexByte(chunk[:n], '\n'); i >= 0 {
			return pos + int64(i) + 1, true, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, false, fmt.Errorf("callmeter ledger: read %s: %w", path, err)
		}
		if n == 0 {
			break
		}
		pos += int64(n)
	}
	return 0, false, nil
}

// openRegular opens the file at path for reading and returns it only when it is
// a regular file. The open is non-blocking and the check runs on the open
// descriptor, so a path that is, or becomes after any earlier stat, a pipe, a
// device or a socket stalls nothing: it is refused with an error naming it.
func openRegular(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("callmeter ledger: open %s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("callmeter ledger: stat %s: %w", path, err), file.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("callmeter ledger: %s is not a regular file", path), file.Close())
	}
	return file, nil
}

// readLedgerSlice reads size bytes of the regular file at path from offset; a
// file that shrank since the stat gives the bytes it still has.
func readLedgerSlice(path string, offset, size int64) ([]byte, error) {
	file, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data := make([]byte, size)
	n, err := file.ReadAt(data, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("callmeter ledger: read %s: %w", path, err)
	}
	return data[:n], nil
}

// knownLedgerRequest is what the store holds of a requestId a ledger line
// names: a transcript's request before a ledger row's.
type knownLedgerRequest struct {
	source     string
	costSource string
	twin       bool          // a ledger row holds it beside a transcript request
	prices     []ledgerPrice // of each request that is no ledger row
}

// ledgerPrice is a request's price and where it came from.
type ledgerPrice struct {
	micros              sql.NullInt64
	source, querySource string
}

// pricedBy reports whether every transcript request of the call has r's price
// and query source, or r has none to give.
func (k knownLedgerRequest) pricedBy(r ledgerRow) bool {
	if r.Cost == nil {
		return true
	}
	want := ledgerPrice{micros: sql.NullInt64{Int64: *r.Cost, Valid: true}, source: SourceLedger}
	if r.QuerySource != nil {
		want.querySource = *r.QuerySource
	}
	return !slices.ContainsFunc(k.prices, func(p ledgerPrice) bool { return p != want })
}

// knownLedgerRequests is the package's knownLedgerRequests for the ids of rows,
// inside the transaction.
func (t *Tx) knownLedgerRequests(ctx context.Context, rows []ledgerRow) (map[string]knownLedgerRequest, error) {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.id
	}
	return knownLedgerRequests(ctx, t.tx, t.path, ids)
}

// knownLedgerRequests maps each requestId of ids the store holds to what it
// holds of it, through the requestId index.
func knownLedgerRequests(ctx context.Context, q queryer, path string, ids []string) (map[string]knownLedgerRequest, error) {
	known := map[string]knownLedgerRequest{}
	err := eachOf(ctx, q, path, "find the requests of ledger calls", `SELECT api_request_id, COALESCE(source, ''), cost_usd_micros,
		COALESCE(cost_source, ''), COALESCE(query_source, '') FROM requests WHERE api_request_id IN (%s)`, nil, ids, func(scan func(...any) error) error {
		var id, source string
		var price ledgerPrice
		if err := scan(&id, &source, &price.micros, &price.source, &price.querySource); err != nil {
			return err
		}
		prior, seen := known[id]
		merged := prior
		if !seen || prior.source == SourceLedger {
			merged.source, merged.costSource = source, price.source
		}
		merged.twin = seen && (prior.twin || (prior.source == SourceLedger) != (source == SourceLedger))
		if source != SourceLedger {
			merged.prices = append(merged.prices, price)
		}
		known[id] = merged
		return nil
	})
	return known, err
}
