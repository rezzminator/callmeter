package callmeter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
)

// scanGroup is how many bytes of transcripts are read before what they hold is
// kept, so a run cut or killed loses no more than one group.
const scanGroup = 64 << 20

// dropAdopted forgets each side call whose 'ledger' request is gone: a
// transcript request took it over (Tx.priceRequest), or the prune took it.
func (r *ledgerRun) dropAdopted(ctx context.Context) error {
	var ids []string
	if err := r.s.each(ctx, "find side calls taken over", `SELECT request_id FROM ledger_calls c WHERE state = '`+callSide+`'
		AND NOT EXISTS (SELECT 1 FROM requests r WHERE r.request_id = c.request_id)`, func(scan func(...any) error) error {
		var id string
		err := scan(&id)
		ids = append(ids, id)
		return err
	}); err != nil {
		return err
	}
	return ledgerBatches(ctx, r, ids, ledgerBatch, func(tx *Tx, batch []string) error {
		for _, id := range batch {
			if _, err := tx.exec(ctx, "forget a side call taken over", "DELETE FROM ledger_calls WHERE request_id = ? AND state = '"+callSide+"'", id); err != nil {
				return err
			}
		}
		return nil
	})
}

// openLedger is one ledger file with a call no transcript request holds, and
// the transcripts of its session.
type openLedger struct {
	id    int64
	files transcriptFiles
	scans []*transcriptScan // those new or changed since they were read
	whole bool              // every transcript could be read whole
}

// readTranscripts reads the transcripts, new or changed since they were read,
// of every session with a call no transcript request holds, and counts the
// sessions whose transcripts could not be read whole: no main transcript
// named, a file unread, or a line naming a requestId that is not JSON.
func (r *ledgerRun) readTranscripts(ctx context.Context) error {
	open := map[int64]bool{}
	if err := r.s.each(ctx, "list the sessions with open ledger calls",
		"SELECT DISTINCT file_id FROM ledger_calls WHERE state != '"+callHeld+"'", func(scan func(...any) error) error {
			var id int64
			err := scan(&id)
			open[id] = true
			return err
		}); err != nil {
		return err
	}
	var sessions []*openLedger
	var ids, paths []string
	for _, l := range r.listed {
		if f := r.files[l.path]; f != nil && open[f.id] {
			sessions = append(sessions, &openLedger{id: f.id})
			ids = append(ids, l.session())
		}
	}
	transcripts, err := r.s.sessionTranscripts(ctx, ids)
	if err != nil {
		return err
	}
	for i, o := range sessions {
		o.files = transcripts[i]
		o.whole = o.files.main != ""
		paths = append(paths, o.files.files...)
	}
	// A sub-agent's transcript no table names is no longer listed once deleted:
	// what it held is asked after by the file that held it.
	holding := map[int64]bool{}
	if err := r.s.each(ctx, "list the transcripts that hold open calls", "SELECT DISTINCT file_id FROM ledger_holds", func(scan func(...any) error) error {
		var id int64
		err := scan(&id)
		holding[id] = true
		return err
	}); err != nil {
		return err
	}
	for path, f := range r.files {
		if holding[f.id] {
			paths = append(paths, path)
		}
	}
	stats := statAll(paths)
	var gone []*ledgerFile
	for path, f := range r.files {
		if f.kind == transcriptKind && errors.Is(stats[path].err, fs.ErrNotExist) {
			gone = append(gone, f)
			delete(r.files, path)
		}
	}
	byPath := map[string]*transcriptScan{} // a transcript two sessions name is read once
	for _, o := range sessions {
		for _, path := range o.files.files {
			stat, f := stats[path], r.files[path]
			switch {
			case errors.Is(stat.err, fs.ErrNotExist):
				// A sub-agent that wrote no transcript holds no request.
				o.whole = o.whole && path != o.files.main
			case stat.err != nil:
				o.whole = false
			case f.unchanged(stat.info):
				o.whole = o.whole && f.faults == 0
			default:
				scan := byPath[path]
				if scan == nil {
					scan = &transcriptScan{path: path, info: stat.info, kept: f}
					byPath[path] = scan
				}
				o.scans = append(o.scans, scan)
			}
		}
	}
	if err := ledgerBatches(ctx, r, gone, 20, func(tx *Tx, files []*ledgerFile) error {
		return tx.forgetLedgerFiles(ctx, files)
	}); err != nil {
		return err
	}
	if err := r.scanGroups(ctx, sessions); err != nil {
		return err
	}
	left := map[*transcriptScan]bool{}
	for _, o := range sessions {
		for _, scan := range o.scans {
			if !scan.done {
				left[scan], r.unscanned[o.id] = true, true
				continue
			}
			o.whole = o.whole && scan.err == nil && scan.next.faults == 0
		}
		if !o.whole {
			r.sum.Unreadable++
		}
	}
	r.sum.TranscriptsLeft = len(left)
	return nil
}

// scanGroups reads the transcripts of sessions, about scanGroup bytes at a
// time, and keeps what each group held before the next; it begins no group
// once the budget is spent, the first excepted.
func (r *ledgerRun) scanGroups(ctx context.Context, sessions []*openLedger) error {
	var group []*transcriptScan
	var bytes int64
	begun := map[*transcriptScan]bool{}
	first := true
	flush := func() error {
		if len(group) == 0 || !first && r.spent() {
			return nil
		}
		first = false
		eachParallel(group, func(scan *transcriptScan) struct{} { // cut by the bound where it ends
			scan.scan(r.bounded)
			return struct{}{}
		})
		err := r.keepScans(ctx, group)
		group, bytes = nil, 0
		return err
	}
	for _, o := range sessions {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("callmeter store %s: read transcripts for the ledger: %w", r.s.path, err)
		}
		if !first && r.spent() {
			return nil
		}
		for _, scan := range o.scans {
			if begun[scan] {
				continue
			}
			begun[scan] = true
			group = append(group, scan)
			bytes += scan.info.Size()
			if scan.kept != nil {
				bytes -= min(scan.kept.readTo, scan.info.Size())
			}
		}
		if bytes >= scanGroup {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// keepScans keeps how far each transcript was read, and each requestId it
// records that no stored transcript request holds.
func (r *ledgerRun) keepScans(ctx context.Context, scans []*transcriptScan) error {
	var ids []string
	for _, scan := range scans {
		for id := range scan.found {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	stored, err := knownLedgerRequests(ctx, r.s.db, r.s.path, slices.Compact(ids))
	if err != nil {
		return err
	}
	return ledgerBatches(ctx, r, scans, ledgerBatch, func(tx *Tx, batch []*transcriptScan) error {
		for _, scan := range batch {
			if scan.err != nil && !scan.cut {
				continue // unread: tried again by the next run
			}
			if scan.kept != nil && scan.fresh {
				if _, err := tx.exec(ctx, "forget what a replaced transcript held", "DELETE FROM ledger_holds WHERE file_id = ?", scan.kept.id); err != nil {
					return err
				}
			}
			if err := tx.keepLedgerFile(ctx, &scan.next); err != nil {
				return err
			}
			for id, message := range scan.found {
				if known, ok := stored[id]; ok && known.source != SourceLedger {
					continue
				}
				if _, err := tx.exec(ctx, "keep a requestId a transcript records",
					"INSERT OR REPLACE INTO ledger_holds (request_id, file_id, message_id) VALUES (?, ?, ?)", id, scan.next.id, message); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// settle decides every waiting call whose session's transcripts are read, and
// every side call a transcript now holds for a stored request: held by that
// request, or a side call. A call a transcript holds for a request not stored
// yet goes on waiting (or stays the side call the hooks made it).
func (r *ledgerRun) settle(ctx context.Context) error {
	const stored = `EXISTS (SELECT 1 FROM ledger_holds h JOIN requests m ON m.request_id = h.message_id WHERE h.request_id = c.request_id)`
	type openCall struct {
		id          string
		file, start int64
	}
	calls := map[int64][]openCall{}
	total := 0
	if err := r.s.each(ctx, "list the ledger calls to settle", `SELECT c.request_id, c.file_id, c.line_start,
			EXISTS (SELECT 1 FROM requests t WHERE t.api_request_id = c.request_id) OR `+stored+`
		FROM ledger_calls c WHERE c.state = '`+callWaiting+`' AND (NOT EXISTS (SELECT 1 FROM ledger_holds h WHERE h.request_id = c.request_id)
			OR EXISTS (SELECT 1 FROM requests t WHERE t.api_request_id = c.request_id) OR `+stored+`)
		UNION
		SELECT c.request_id, c.file_id, c.line_start, 1 FROM ledger_holds h CROSS JOIN ledger_calls c ON c.request_id = h.request_id
			JOIN requests m ON m.request_id = h.message_id WHERE c.state = '`+callSide+`'
		ORDER BY 2, 3`, func(scan func(...any) error) error {
		var c openCall
		var held bool
		if err := scan(&c.id, &c.file, &c.start, &held); err != nil {
			return err
		}
		if held || !r.unscanned[c.file] {
			calls[c.file] = append(calls[c.file], c)
			total++
		}
		return nil
	}); err != nil || total == 0 {
		return err
	}
	for _, l := range r.listed {
		f := r.files[l.path]
		if f == nil || len(calls[f.id]) == 0 {
			continue
		}
		file, err := openRegular(l.path)
		if err != nil {
			r.sum.skip(err)
			continue
		}
		for batch := range slices.Chunk(calls[f.id], 5*ledgerBatch) {
			if r.cut() {
				break
			}
			var rows []ledgerRow
			for _, c := range batch {
				row, ok, err := ledgerLineAt(file, l.session(), c.start)
				if err != nil {
					r.sum.skip(err)
					break
				}
				if ok && row.id == c.id {
					row.file = c.file
					rows = append(rows, row)
				}
			}
			if err := r.settleRows(ctx, rows); err != nil {
				return errors.Join(err, file.Close())
			}
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("callmeter ledger: close %s: %w", l.path, err)
		}
	}
	return nil
}

// ledgerLineAt parses the ledger line starting at byte start.
func ledgerLineAt(file *os.File, session string, start int64) (row ledgerRow, ok bool, err error) {
	line, err := bufio.NewReaderSize(io.NewSectionReader(file, start, 1<<62), 1<<10).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return row, false, fmt.Errorf("callmeter ledger: read %s: %w", file.Name(), err)
	}
	row, _, ok = parseLedgerLine(bytes.TrimSpace(line), session)
	row.start = start
	return row, ok, nil
}

func (r *ledgerRun) settleRows(ctx context.Context, rows []ledgerRow) error {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}
	known, err := knownLedgerRequests(ctx, r.s.db, r.s.path, ids)
	if err != nil {
		return err
	}
	held := map[string]string{} // the stored message holding each call, "" for one not stored
	if err := r.s.eachOf(ctx, "find the requests of transcript messages", `SELECT request_id, message_id,
			EXISTS (SELECT 1 FROM requests m WHERE m.request_id = h.message_id)
		FROM ledger_holds h WHERE request_id IN (%s) ORDER BY file_id`, nil, ids, func(scan func(...any) error) error {
		var id, message string
		var isStored bool
		if err := scan(&id, &message, &isStored); err != nil {
			return err
		}
		if isStored {
			held[id] = message
		} else if _, ok := held[id]; !ok {
			held[id] = ""
		}
		return nil
	}); err != nil {
		return err
	}
	var moves []ledgerMove
	for _, row := range rows {
		stored, isKnown := known[row.id]
		message, isHeld := held[row.id]
		switch {
		case isKnown && stored.source != SourceLedger, message != "":
			moves = append(moves, ledgerMove{row: row, state: callHeld, message: message})
		case isKnown || !isHeld:
			moves = append(moves, ledgerMove{row: row, state: callSide})
		}
	}
	return r.apply(ctx, moves)
}

// count fills the summary from what is kept, so it covers the whole ledger
// however little this run read. With a retention set the calls in its window
// are counted by the hour the window starts in.
func (r *ledgerRun) count(ctx context.Context) error {
	from := r.cutoff.UnixMilli() / hourMS * hourMS
	for _, l := range r.listed {
		f := r.files[l.path]
		if f == nil {
			continue
		}
		r.sum.Faults += int(f.faults)
		r.sum.Partial += int(f.partial)
		if r.cutoff.IsZero() {
			r.sum.Rows += int(f.calls)
			continue
		}
		for hour, calls := range f.hours {
			if hour == unknownHour || hour >= from {
				r.sum.Rows += int(calls)
			}
		}
	}
	if err := r.s.each(ctx, "count the open ledger calls", `SELECT state, COUNT(*),
			SUM(state = '`+callWaiting+`' AND EXISTS (SELECT 1 FROM ledger_holds h WHERE h.request_id = c.request_id))
		FROM ledger_calls c GROUP BY state`, func(scan func(...any) error) error {
		var state string
		var n, held int
		if err := scan(&state, &n, &held); err != nil {
			return err
		}
		switch state {
		case callSide:
			r.sum.Side = n
		case callWaiting:
			r.sum.HeldUnrecorded, r.sum.CallsLeft = held, n-held
		}
		return nil
	}); err != nil {
		return err
	}
	r.sum.Held = max(0, r.sum.Rows-r.sum.Side-r.sum.CallsLeft)
	return nil
}

// transcriptFiles are the transcripts of one session: its main chat's and each
// sub-agent's the store or the disk names.
type transcriptFiles struct {
	main  string
	files []string
}

// sessionTranscripts lists the transcripts of each session, in their order.
func (s *Store) sessionTranscripts(ctx context.Context, sessions []string) ([]transcriptFiles, error) {
	main, agents := map[string]string{}, map[string][]string{}
	for _, q := range []struct {
		what, query string
		take        func(session, path string)
	}{
		{"read the transcripts of sessions", `SELECT session_id, transcript_path FROM sessions
			WHERE transcript_path IS NOT NULL AND session_id IN (%s)`,
			func(session, path string) { main[session] = path }},
		{"list the sub-agent transcripts of sessions", `SELECT session_id, transcript_path FROM agents
			WHERE transcript_path != '' AND session_id IN (%s)`,
			func(session, path string) { agents[session] = append(agents[session], path) }},
	} {
		if err := s.eachOf(ctx, q.what, q.query, nil, sessions, func(scan func(...any) error) error {
			var session, path string
			err := scan(&session, &path)
			q.take(session, path)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return eachParallel(sessions, func(session string) transcriptFiles {
		path := main[session]
		out := transcriptFiles{main: path}
		files := []string{path}
		if path != "" {
			for _, id := range SubagentTranscripts(path) {
				files = append(files, SubagentTranscriptPath(path, id))
			}
		}
		seen := map[string]bool{"": true}
		for _, file := range append(files, agents[session]...) {
			if !seen[file] {
				seen[file] = true
				out.files = append(out.files, file)
			}
		}
		return out
	}), nil
}

// fileStat is one os.Stat.
type fileStat struct {
	info fs.FileInfo
	err  error
}

// statAll stats every path once, in parallel: a report asks after the
// transcripts of a thousand sessions.
func statAll(paths []string) map[string]fileStat {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	found := eachParallel(paths, func(path string) fileStat {
		info, err := os.Stat(path)
		return fileStat{info, err}
	})
	stats := make(map[string]fileStat, len(paths))
	for i, path := range paths {
		stats[path] = found[i]
	}
	return stats
}
