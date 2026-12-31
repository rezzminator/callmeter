package callmeter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// A report run reads each ledger line and each transcript once. What it needs
// again lies in three bookkeeping tables: ledger_files, how far each file was
// read and what its lines counted; ledger_calls, the calls a later transcript
// or a better line can still change, each with where its line starts; and
// ledger_holds, the requestIds transcripts record that no stored request holds
// yet. docs/design.md § The cost ledger.

// LedgerScope bounds one ledger ingest. The zero value reads everything new,
// however long it takes.
type LedgerScope struct {
	// Budget is how long after the start no further file is begun, and Limit
	// when the one in hand is cut; 0 is unbounded. What is left is counted in
	// the summary's FilesLeft, TranscriptsLeft and CallsLeft.
	Budget, Limit time.Duration
	Files         int                                          // at most this many ledger files are read; 0 is every one
	Write         func(context.Context, func(*Tx) error) error // how a transaction runs; nil is Store.Batch
}

const (
	ledgerKind     = "ledger"     // ledger_files.kind of a cost-ledger file
	transcriptKind = "transcript" // ledger_files.kind of a transcript

	callSide    = "side"    // ledger_calls.state: a 'ledger' request holds the call
	callWaiting = "waiting" // no request holds the call: its transcripts were not read, or hold it for a request not stored yet
	callHeld    = "held"    // a transcript request holds the call, whose line is lesser: a better one can still come
)

// ledgerBatch is how many calls one write of an ingest changes, so a hook
// waits for one short transaction at most.
const ledgerBatch = 200

// ledgerTail is how many bytes at a file's start, and as many before the kept
// offset, tell a file that grew from one that was replaced.
const ledgerTail = 512

// hourMS is the unit retention counts a file's calls by; unknownHour is the
// bucket of the calls whose ts is unknown, which every window holds.
const (
	hourMS      = int64(time.Hour / time.Millisecond)
	unknownHour = -1
)

// ledgerFile is one ledger_files row: a ledger file or a transcript.
type ledgerFile struct {
	id          int64
	path, kind  string
	size, mtime int64           // the file's, when it was read to its end; size -1 when it was not
	readTo      int64           // the end of the last complete line read
	tail        int64           // keptHash at readTo
	calls       int64           // distinct calls of the lines read
	faults      int64           // lines skipped
	partial     int64           // lines kept with a field unknown
	skipped     int64           // ts of the newest call left out as older than the retention, 0 none
	hours       map[int64]int64 // calls by the hour of their ts, in ms
}

// unchanged reports whether the file was read to its end as info shows it.
func (f *ledgerFile) unchanged(info fs.FileInfo) bool {
	return f != nil && f.size == info.Size() && f.mtime == info.ModTime().UnixNano()
}

// continues reports whether file, as info shows it, still holds what was read
// of it: it grew, or was not read to its end, and its first bytes and those
// before the kept offset are the same, which a shorter file has not. Else it was replaced or
// truncated, and is read from its start.
func (f *ledgerFile) continues(file io.ReaderAt, info fs.FileInfo) (bool, error) {
	if info.Size() <= f.size && !f.unchanged(info) {
		return false, nil
	}
	tail, err := keptHash(file, f.readTo)
	return err == nil && tail == f.tail, err
}

// keptHash is a hash of what was read of file up to offset: its first
// ledgerTail bytes and the ledgerTail bytes before offset.
func keptHash(file io.ReaderAt, offset int64) (int64, error) {
	data := make([]byte, min(offset, ledgerTail))
	if len(data) == 0 {
		return 0, nil
	}
	hash := fnv.New64a()
	for _, at := range []int64{0, offset - int64(len(data))} {
		n, err := file.ReadAt(data, at)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("callmeter ledger: read %d bytes at byte %d: %w", len(data), at, err)
		}
		hash.Write(data[:n])
	}
	return int64(hash.Sum64()), nil
}

// ledgerRun is one report run's ingest.
type ledgerRun struct {
	s       *Store
	dir     string
	cutoff  time.Time
	scope   LedgerScope
	sum     *LedgerSummary
	bounded context.Context // ends at the scope's Limit
	started time.Time
	held    time.Duration // how long its writes held the store since the last pause

	files     map[string]*ledgerFile // every ledger_files row, by path
	listed    []listedLedger         // the directory's files inside the retention, newest first
	unscanned map[int64]bool         // ledger files whose session still has a transcript to read
}

// listedLedger is one ledger file of the directory.
type listedLedger struct {
	path string
	info fs.FileInfo
}

// session is the session a ledger file belongs to.
func (l listedLedger) session() string { return strings.TrimSuffix(filepath.Base(l.path), ".jsonl") }

// cut reports whether the run's Limit has passed.
func (r *ledgerRun) cut() bool { return r.bounded.Err() != nil }

// spent reports whether the run begins nothing more.
func (r *ledgerRun) spent() bool {
	return r.cut() || r.scope.Budget > 0 && clock.Real.Now().Sub(r.started) >= r.scope.Budget
}

// write runs one transaction. An ingest is hundreds of writes of a few
// milliseconds between its reads, so it leaves the store free for WritePause by
// the time they held it, where inBatches does after every write.
func (r *ledgerRun) write(ctx context.Context, fn func(*Tx) error) error {
	if r.scope.Write != nil {
		return r.scope.Write(ctx, fn)
	}
	var locked time.Time
	if err := r.s.BatchHeld(ctx, func() { locked = clock.Real.Now() }, fn); err != nil {
		return err
	}
	if r.held += clock.Real.Now().Sub(locked); r.held < ShortWrite {
		return nil
	}
	r.held = 0
	if err := pauseClock.Sleep(ctx, WritePause); err != nil {
		return fmt.Errorf("callmeter store %s: pause between two ledger writes: %w", r.s.path, err)
	}
	return nil
}

// ledgerBatches runs fn over items, size of them to a write.
func ledgerBatches[T any](ctx context.Context, r *ledgerRun, items []T, size int, fn func(*Tx, []T) error) error {
	for batch := range slices.Chunk(items, size) {
		if err := r.write(ctx, func(tx *Tx) error { return fn(tx, batch) }); err != nil {
			return err
		}
	}
	return nil
}

// run is the whole ingest, in the order that lets a killed run go on: a file's
// offset moves in the last write of the lines before it, and every write is
// one a second run repeats without changing anything. A run that failed or was
// cut still counts what the store holds of it.
func (r *ledgerRun) run(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, r.count(context.WithoutCancel(ctx))) }()
	if err := r.load(ctx); err != nil {
		return err
	}
	if err := r.list(ctx); err != nil {
		return err
	}
	if err := r.readFiles(ctx); err != nil {
		return err
	}
	if err := r.dropAdopted(ctx); err != nil {
		return err
	}
	if err := r.readTranscripts(ctx); err != nil {
		return err
	}
	return r.settle(ctx)
}

// load reads every ledger_files row.
func (r *ledgerRun) load(ctx context.Context) error {
	r.files = map[string]*ledgerFile{}
	rows, err := r.s.db.QueryContext(ctx,
		"SELECT file_id, path, kind, size, mtime, read_to, tail, calls, faults, partial, skipped_ts, hours FROM ledger_files")
	if err != nil {
		return fmt.Errorf("callmeter store %s: list the ledger files read: %w", r.s.path, err)
	}
	for rows.Next() {
		f := &ledgerFile{}
		var hours string
		err := rows.Scan(&f.id, &f.path, &f.kind, &f.size, &f.mtime, &f.readTo, &f.tail, &f.calls, &f.faults, &f.partial, &f.skipped, &hours)
		if err == nil && hours != "" {
			err = json.Unmarshal([]byte(hours), &f.hours)
		}
		if err != nil {
			return errors.Join(fmt.Errorf("callmeter store %s: read a ledger file's row: %w", r.s.path, err), rows.Close())
		}
		r.files[f.path] = f
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("callmeter store %s: list the ledger files read: %w", r.s.path, err)
	}
	return nil
}

// list names the directory's ledger files touched inside the retention, newest
// first, and forgets what was kept of every other: a file gone, past the
// retention, or of a directory no longer read.
func (r *ledgerRun) list(ctx context.Context) error {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return fmt.Errorf("callmeter ledger: read %s: %w", r.dir, err)
	}
	present := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(r.dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil {
			r.sum.skip(err)
			continue
		}
		if info.ModTime().Before(r.cutoff) {
			continue
		}
		present[path] = true
		r.listed = append(r.listed, listedLedger{path, info})
	}
	slices.SortStableFunc(r.listed, func(a, b listedLedger) int { return b.info.ModTime().Compare(a.info.ModTime()) })
	r.sum.Files = len(r.listed)
	var gone []*ledgerFile
	for path, f := range r.files {
		if f.kind == ledgerKind && !present[path] {
			gone = append(gone, f)
			delete(r.files, path)
		}
	}
	return ledgerBatches(ctx, r, gone, 20, func(tx *Tx, files []*ledgerFile) error {
		return tx.forgetLedgerFiles(ctx, files)
	})
}

// errLedgerCut says the run's Limit passed inside a file: the rest of it is
// the next run's.
var errLedgerCut = errors.New("callmeter ledger: out of time")

// readFiles reads what is new in each listed file. A file that cannot be read
// is counted (LedgerSummary.skip) and costs the others nothing.
func (r *ledgerRun) readFiles(ctx context.Context) error {
	read := 0
	for _, l := range r.listed {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("callmeter ledger: read %s: %w", r.dir, err)
		}
		if f := r.files[l.path]; f.unchanged(l.info) && !r.widened(f) {
			continue
		}
		if read > 0 && r.spent() || r.scope.Files > 0 && read >= r.scope.Files {
			r.sum.FilesLeft++
			continue
		}
		read++
		unread, err := r.readFile(ctx, l)
		switch {
		case err != nil:
			return err
		case errors.Is(unread, errLedgerCut):
			r.sum.FilesLeft++
		case unread != nil:
			r.sum.skip(unread) // the lines read before the failure stand
		}
	}
	return nil
}

// widened reports whether the retention now holds a call it left out when f was read.
func (r *ledgerRun) widened(f *ledgerFile) bool {
	return f.skipped > 0 && r.cutoff.UnixMilli() <= f.skipped
}

// readFile reads the complete lines of a ledger file past the ones read
// before, LedgerReadCap bytes at a time, and brings their calls in. A last
// line without its newline is a writer mid-append: it waits, no fault. unread
// is why the file could not be read to its end, err a store failure.
func (r *ledgerRun) readFile(ctx context.Context, l listedLedger) (unread, err error) {
	file, err := openRegular(l.path)
	if err != nil {
		return err, nil
	}
	defer file.Close()
	f := r.files[l.path]
	same := false
	if f != nil && !r.widened(f) {
		if same, unread = f.continues(file, l.info); unread != nil {
			return unread, nil
		}
	}
	if !same {
		fresh := &ledgerFile{path: l.path, kind: ledgerKind, size: -1}
		if err := r.write(ctx, func(tx *Tx) error {
			if f != nil {
				if err := tx.forgetLedgerFiles(ctx, []*ledgerFile{f}); err != nil {
					return err
				}
			}
			return tx.keepLedgerFile(ctx, fresh)
		}); err != nil {
			return nil, err
		}
		f, r.files[l.path] = fresh, fresh
	}
	lines := &ledgerLines{file: file, session: l.session(), from: f.readTo, seen: map[string]ledgerRow{}}
	for size := LedgerReadCap; ; {
		if r.cut() {
			return errLedgerCut, nil
		}
		data := make([]byte, size)
		n, readErr := file.ReadAt(data, f.readTo)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("callmeter ledger: read %s: %w", l.path, readErr), nil
		}
		whole := n < size
		end := bytes.LastIndexByte(data[:n], '\n') + 1
		if end == 0 && !whole {
			size *= 2 // a line longer than the read
			continue
		}
		next := *f
		next.hours = maps.Clone(f.hours)
		next.readTo, next.size = f.readTo+int64(end), -1
		if next.tail, readErr = keptHash(file, next.readTo); readErr != nil {
			return readErr, nil
		}
		if whole {
			// Taken before the read: a file that grew since is read on next time.
			next.size, next.mtime = l.info.Size(), l.info.ModTime().UnixNano()
		}
		if unread, err = r.takeLines(ctx, lines, data[:end], f.readTo, &next); unread != nil || err != nil {
			return unread, err
		}
		*f = next
		r.sum.BytesRead += int64(end)
		if whole {
			r.sum.FilesRead++
			return nil, nil
		}
	}
}

// ledgerLines is what one run read of one ledger file: the best line of each
// call since from, where the run began.
type ledgerLines struct {
	file    *os.File
	session string
	from    int64
	seen    map[string]ledgerRow
}

// takeLines brings the calls of data, complete lines starting at byte at, into
// the store and, in the last write, keeps next, the file's row with them
// counted. A call counts once however many lines name it.
//
// shortcut: a whole line repeating, in a later run, a call an earlier whole line
// named counts that call twice in Rows, never in a request; upgrade when a
// ledger writer repeats whole lines.
func (r *ledgerRun) takeLines(ctx context.Context, lines *ledgerLines, data []byte, at int64, next *ledgerFile) (unread, err error) {
	var rows []ledgerRow
	var ids []string
	lesser := map[string]bool{} // lesser lines of a call no line of this run named before
	in := map[string]bool{}
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n') + 1
		line, start := data[:end], at
		data, at = data[end:], at+int64(end)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		row, partial, ok := parseLedgerLine(line, lines.session)
		if !ok {
			next.faults++
			continue
		}
		if partial {
			next.partial++
		}
		row.file, row.start = next.id, start
		rows = append(rows, row)
		if _, seen := lines.seen[row.id]; !in[row.id] {
			in[row.id] = true
			ids = append(ids, row.id)
			if !seen && row.lesser() {
				lesser[row.id] = true
			}
		}
	}
	repeated := map[string]bool{}
	if lines.from > 0 {
		if len(lesser) > 0 {
			// A lesser line never takes a better one's place: what the file
			// said of its call before is looked up there.
			earlier, unread := earlierLines(lines, lesser, next.id)
			if unread != nil {
				return unread, nil
			}
			for id, row := range earlier {
				lines.seen[id], repeated[id] = row, true
			}
		}
		if err := r.s.eachOf(ctx, "find ledger calls read before",
			"SELECT request_id FROM ledger_calls WHERE line_start < ? AND request_id IN (%s)", []any{lines.from}, ids,
			func(scan func(...any) error) error {
				var id string
				if err := scan(&id); err != nil {
					return err
				}
				repeated[id] = true
				return nil
			}); err != nil {
			return nil, err
		}
	}
	for _, row := range rows {
		prior, seen := lines.seen[row.id]
		if !seen && !repeated[row.id] {
			hour := int64(unknownHour)
			if !row.at.IsZero() {
				hour = row.at.UnixMilli() / hourMS * hourMS
			}
			if next.hours == nil {
				next.hours = map[int64]int64{}
			}
			next.calls++
			next.hours[hour]++
		}
		if !seen || row.keeps(prior) {
			lines.seen[row.id] = row
		}
	}
	stored, err := knownLedgerRequests(ctx, r.s.db, r.s.path, ids)
	if err != nil {
		return nil, err
	}
	var moves []ledgerMove
	for _, id := range ids {
		row := lines.seen[id]
		if !row.inWindow(r.cutoff) {
			next.skipped = max(next.skipped, row.at.UnixMilli())
			continue
		}
		known, isKnown := stored[id]
		switch {
		case !isKnown:
			moves = append(moves, ledgerMove{row: row, state: callWaiting})
		case known.source == SourceLedger:
			moves = append(moves, ledgerMove{row: row, state: callSide})
		case known.twin || !known.pricedBy(row) || row.lesser() || repeated[id]:
			moves = append(moves, ledgerMove{row: row, state: callHeld})
		}
	}
	last := len(moves) / ledgerBatch * ledgerBatch
	if err := r.apply(ctx, moves[:last]); err != nil {
		return nil, err
	}
	return nil, r.write(ctx, func(tx *Tx) error {
		if err := tx.moveLedgerCalls(ctx, moves[last:]); err != nil {
			return err
		}
		return tx.keepLedgerFile(ctx, next)
	})
}

// lesser reports whether another line of r's call can still be better.
func (r ledgerRow) lesser() bool { return r.partial || r.rank < joinRank("log+span") }

// earlierLines is the best line of each id among the lines before lines.from.
func earlierLines(lines *ledgerLines, ids map[string]bool, file int64) (map[string]ledgerRow, error) {
	best := map[string]ledgerRow{}
	reader := bufio.NewReaderSize(io.NewSectionReader(lines.file, 0, lines.from), 1<<16)
	key := []byte(`"request_id"`)
	for at := int64(0); at < lines.from; {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("callmeter ledger: read %s: %w", lines.file.Name(), err)
		}
		if len(line) == 0 {
			break
		}
		start := at
		at += int64(len(line))
		// Only a line that can name one of the ids is parsed.
		if i := bytes.Index(line, key); i >= 0 {
			value := bytes.TrimLeft(line[i+len(key):], " \t:")
			if end := bytes.IndexByte(value[min(1, len(value)):], '"'); end >= 0 && !ids[string(value[1:1+end])] && bytes.IndexByte(value[1:1+end], '\\') < 0 {
				continue
			}
		}
		row, _, ok := parseLedgerLine(line, lines.session)
		if !ok || !ids[row.id] {
			continue
		}
		row.file, row.start = file, start
		if prior, seen := best[row.id]; !seen || row.keeps(prior) {
			best[row.id] = row
		}
	}
	return best, nil
}

// ledgerMove is one call on its way into a state: its best line, and the
// transcript message to give its requestId, "" for none.
type ledgerMove struct {
	row     ledgerRow
	state   string
	message string
}

// apply writes moves, ledgerBatch to a transaction.
func (r *ledgerRun) apply(ctx context.Context, moves []ledgerMove) error {
	return ledgerBatches(ctx, r, moves, ledgerBatch, func(tx *Tx, batch []ledgerMove) error {
		return tx.moveLedgerCalls(ctx, batch)
	})
}

// moveLedgerCalls writes the requests of moves and where each call stands.
func (t *Tx) moveLedgerCalls(ctx context.Context, moves []ledgerMove) error {
	if len(moves) == 0 {
		return nil
	}
	var fills []ledgerFill
	var overlay, side []ledgerRow
	for _, m := range moves {
		switch m.state {
		case callWaiting:
			if err := t.keepLedgerCall(ctx, m.row, callWaiting); err != nil {
				return err
			}
			continue
		case callSide:
			side = append(side, m.row)
			continue
		}
		overlay = append(overlay, m.row)
		if m.message != "" {
			fills = append(fills, ledgerFill{m.row.id, m.message})
		}
	}
	return t.applyReportLedger(ctx, fills, overlay, side)
}

// keepLedgerCall keeps where the call of row stands and where its line starts.
func (t *Tx) keepLedgerCall(ctx context.Context, row ledgerRow, state string) error {
	if _, err := t.tx.ExecContext(ctx, `INSERT INTO ledger_calls (request_id, file_id, line_start, state) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT (request_id) DO UPDATE SET file_id = excluded.file_id, line_start = excluded.line_start, state = excluded.state`,
		row.id, row.file, row.start, state); err != nil {
		return fmt.Errorf("callmeter store %s: keep ledger call %q: %w", t.path, row.id, err)
	}
	return nil
}

// keepLedgerFile writes f's row and gives f its id.
func (t *Tx) keepLedgerFile(ctx context.Context, f *ledgerFile) error {
	hours := ""
	if len(f.hours) > 0 {
		text, err := json.Marshal(f.hours)
		if err != nil {
			return fmt.Errorf("callmeter store %s: encode the hours of %s: %w", t.path, f.path, err)
		}
		hours = string(text)
	}
	if err := t.tx.QueryRowContext(ctx, `INSERT INTO ledger_files (path, kind, size, mtime, read_to, tail, calls, faults, partial, skipped_ts, hours)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11)
		ON CONFLICT (path) DO UPDATE SET kind = excluded.kind, size = excluded.size, mtime = excluded.mtime, read_to = excluded.read_to,
			tail = excluded.tail, calls = excluded.calls, faults = excluded.faults, partial = excluded.partial,
			skipped_ts = excluded.skipped_ts, hours = excluded.hours
		RETURNING file_id`,
		bound{column: "ledger_files.path", value: f.path}, f.kind, f.size, f.mtime, f.readTo, f.tail, f.calls, f.faults, f.partial, f.skipped, hours).Scan(&f.id); err != nil {
		return fmt.Errorf("callmeter store %s: keep how far %s was read: %w", t.path, f.path, err)
	}
	return nil
}

// forgetLedgerFiles drops files' rows and what was kept of their lines. No
// request goes with them.
func (t *Tx) forgetLedgerFiles(ctx context.Context, files []*ledgerFile) error {
	ids := make([]any, len(files))
	for i, f := range files {
		ids[i] = f.id
	}
	in := " WHERE file_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	for _, table := range []string{"ledger_calls", "ledger_holds", "ledger_files"} {
		if _, err := t.tx.ExecContext(ctx, "DELETE FROM "+table+in, ids...); err != nil {
			return fmt.Errorf("callmeter store %s: forget ledger files in %s: %w", t.path, table, err)
		}
	}
	return nil
}

// eachOf runs query, whose %s takes the marks of up to 500 of ids at a time
// after args, and hands each row's scan to take.
func (s *Store) eachOf(ctx context.Context, what, query string, args []any, ids []string, take func(scan func(...any) error) error) error {
	return eachOf(ctx, s.db, s.path, what, query, args, ids, take)
}

func eachOf(ctx context.Context, q queryer, path, what, query string, args []any, ids []string, take func(scan func(...any) error) error) error {
	for chunk := range slices.Chunk(ids, 500) {
		bound := slices.Clone(args)
		for _, id := range chunk {
			bound = append(bound, id)
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		if err := each(ctx, q, path, what, fmt.Sprintf(query, marks), bound, take); err != nil {
			return err
		}
	}
	return nil
}

// each runs query and hands each row's scan to take.
func (s *Store) each(ctx context.Context, what, query string, take func(scan func(...any) error) error) error {
	return each(ctx, s.db, s.path, what, query, nil, take)
}

func each(ctx context.Context, q queryer, path, what, query string, args []any, take func(scan func(...any) error) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("callmeter store %s: %s: %w", path, what, err)
	}
	for rows.Next() {
		if err := take(rows.Scan); err != nil {
			return errors.Join(fmt.Errorf("callmeter store %s: %s: %w", path, what, err), rows.Close())
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("callmeter store %s: %s: %w", path, what, err)
	}
	return nil
}
