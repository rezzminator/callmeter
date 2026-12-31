package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// An unhooked home is a Claude Code config home whose runs load no callmeter
// hook: a sandbox's, a test's, a headless run's. Its transcripts spend the
// account it is signed in to all the same. IngestUnhooked finds those homes on
// disk and keeps the usage of their requests in unhooked_requests, apart from
// the hooks' own requests table, so no other topic's numbers move and the usage
// outlives a home that is deleted. An omp home is found the same way, by its
// sessions directory and agent.db, and gives the chats `callmeter omp ingest`
// never read.

// unhookedDepth is how many directories below a root a home is looked for.
const unhookedDepth = 8

// unhookedBatch is how many transcripts are read before their requests are
// stored (inBatches).
const unhookedBatch = 200

// unhookedSkip are directory names never entered in the search: they hold many
// files and no config home.
var unhookedSkip = map[string]bool{
	"node_modules": true, ".git": true, ".cache": true, "Library": true, ".Trash": true, ".cargo": true, ".rustup": true,
	".venv": true, "site-packages": true,
}

// UnhookedSearch says where and how far IngestUnhooked looks.
type UnhookedSearch struct {
	Roots  []string      // directories searched; one absent is skipped
	Named  []string      // roots the user named: one that cannot be opened is reported
	Since  time.Time     // transcripts last written before it are left out
	Budget time.Duration // the search for homes stops after it; the reading of those found does not
}

// UnhookedSummary is what an ingest found and what it could not see.
type UnhookedSummary struct {
	Homes      int      // unhooked homes found
	Files      int      // transcripts read this time: new or grown since the last
	Unreadable int      // transcripts, project directories or account files that could not be read
	Closed     int      // directories the search for homes could not list
	Partial    int      // transcripts read but for a line or more that did not decode
	Stopped    bool     // the budget ran out before every directory was seen
	Missing    []string // named roots that could not be opened
	// Unrecorded counts the chats of homes the hooks do cover that the store
	// holds no request of and whose account is unknown, since several accounts
	// share the transcripts: not read.
	Unrecorded int
}

// configHome is one Claude Code config home, or omp home, found on disk.
type configHome struct {
	dir         string
	projects    string // its projects directory, omp's sessions one, symlinks resolved
	accountFile string
	omp         bool // each request of its files names its own account
}

// homeAt is the config home at dir, whose entries are names; false when dir is
// none. Claude Code keeps the account file inside a CLAUDE_CONFIG_DIR, and
// beside the .claude of a user home.
func homeAt(dir string, names map[string]bool) (configHome, bool) {
	if names["sessions"] && names[filepath.Base(omp.AgentDB(dir))] {
		sessions, err := filepath.EvalSymlinks(filepath.Join(dir, "sessions"))
		return configHome{dir: dir, projects: sessions, omp: true}, err == nil
	}
	if !names["projects"] {
		return configHome{}, false
	}
	accountFile := filepath.Join(dir, ".claude.json")
	if !names[".claude.json"] {
		if filepath.Base(dir) != ".claude" {
			return configHome{}, false
		}
		accountFile = filepath.Join(filepath.Dir(dir), ".claude.json")
	}
	if info, err := os.Stat(accountFile); err != nil || !info.Mode().IsRegular() {
		return configHome{}, false
	}
	projects, err := filepath.EvalSymlinks(filepath.Join(dir, "projects"))
	if err != nil {
		return configHome{}, false // a dangling link holds no transcript
	}
	return configHome{dir: dir, projects: projects, accountFile: accountFile}, true
}

// findHomes searches the roots level by level, never through a symlink, for
// config homes; stopped tells whether the budget ended it early.
func findHomes(ctx context.Context, search UnhookedSearch) (homes []configHome, stopped bool, missing []string, closed int) {
	seen := map[string]bool{}
	var level []string
	add := func(root string) error {
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		if _, err := os.ReadDir(real); err != nil {
			return err
		}
		if !seen[real] {
			seen[real] = true
			level = append(level, real)
		}
		return nil
	}
	for _, root := range search.Named {
		if add(root) != nil {
			missing = append(missing, root)
		}
	}
	for _, root := range search.Roots {
		// A default root this host lacks is no loss; one not listed is.
		if err := add(root); err != nil && !errors.Is(err, fs.ErrNotExist) {
			closed++
		}
	}
	ctx, cancel := context.WithTimeout(ctx, search.Budget)
	defer cancel()
	for depth := 0; depth <= unhookedDepth && len(level) > 0; depth++ {
		type found struct {
			home   *configHome
			next   []string
			closed bool
		}
		results := eachParallel(level, func(dir string) (out found) {
			if ctx.Err() != nil {
				return out
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				out.closed = !errors.Is(err, fs.ErrNotExist) // another user's or a protected directory
				return out
			}
			names := make(map[string]bool, len(entries))
			for _, entry := range entries {
				names[entry.Name()] = true
			}
			home, isHome := homeAt(dir, names)
			if isHome {
				out.home = &home
			}
			for _, entry := range entries {
				if name := entry.Name(); entry.IsDir() && !unhookedSkip[name] && !(isHome && name == filepath.Base(home.projects)) {
					out.next = append(out.next, filepath.Join(dir, name))
				}
			}
			return out
		})
		if ctx.Err() != nil {
			stopped = true
		}
		level = nil
		for _, result := range results {
			if result.closed {
				closed++
			}
			if result.home != nil {
				homes = append(homes, *result.home)
			}
			for _, dir := range result.next {
				if !seen[dir] {
					seen[dir] = true
					level = append(level, dir)
				}
			}
		}
		if stopped {
			break
		}
	}
	return homes, stopped, missing, closed
}

// eachParallel runs fn over items on a few goroutines, results in item order.
// A panic of fn is raised again in the caller, with the worker's stack, once
// every worker has ended: left in a goroutine it would end the process past
// the panic net of the report (runReport).
func eachParallel[T, R any](items []T, fn func(T) R) []R {
	results := make([]R, len(items))
	var next atomic.Int64
	var crash atomic.Pointer[string]
	var wait sync.WaitGroup
	for range min(len(items), 2*runtime.NumCPU()) {
		wait.Go(func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					said := fmt.Sprintf("%v (in a worker goroutine)\n%s", recovered, debug.Stack())
					crash.CompareAndSwap(nil, &said)
				}
			}()
			for i := next.Add(1) - 1; i < int64(len(items)); i = next.Add(1) - 1 {
				results[i] = fn(items[i])
			}
		})
	}
	wait.Wait()
	if said := crash.Load(); said != nil {
		panic(*said)
	}
	return results
}

// unhookedFile is one transcript to read.
type unhookedFile struct {
	path, session, home, account string
	size, written                int64
	omp                          bool
}

// unhookedRequest is one request of such a transcript; an omp one names its own
// account and price.
type unhookedRequest struct {
	RequestUsage
	account *string // nil: the file's
	micros  *int64
	again   bool // an answer omp took back, its usage written again under this id
}

// IngestUnhooked finds the config homes under the search's roots and stores
// the usage of every request in their transcripts that the store does not hold
// yet. A home the hooks cover (its transcripts are a recorded seat's) gives
// only the chats the store has no request of. A request belongs to the account
// its home was signed in to when it was first read; a home with no signed-in
// account leaves it NULL. A transcript unchanged since it was last read is not
// read again. The limits each omp home keeps are stored too (ImportUsageHistory).
func (s *Store) IngestUnhooked(ctx context.Context, search UnhookedSearch) (summary UnhookedSummary, err error) {
	if !s.complete {
		return summary, fmt.Errorf("callmeter store %s: unhooked homes not read: the schema is incomplete", s.path)
	}
	homes, stopped, missing, closed := findHomes(ctx, search)
	summary.Stopped, summary.Missing, summary.Closed = stopped, missing, closed
	recorded := map[string]bool{} // projects directories of the seats the hooks recorded
	seats, err := s.stringsOf(ctx, "SELECT DISTINCT seat_dir FROM requests WHERE seat_dir IS NOT NULL")
	if err != nil {
		return summary, err
	}
	for seat := range seats {
		for _, name := range []string{"projects", "sessions"} {
			if projects, err := filepath.EvalSymlinks(filepath.Join(seat, name)); err == nil {
				recorded[projects] = true
			}
		}
	}
	sessions, err := s.stringsOf(ctx, "SELECT DISTINCT session_id FROM requests WHERE session_id IS NOT NULL AND source IS NOT '"+SourceLedger+"'")
	if err != nil {
		return summary, err
	}
	// Homes sharing one projects directory share its transcripts.
	shared := map[string][]configHome{}
	var order []string
	for _, home := range homes {
		if shared[home.projects] == nil {
			order = append(order, home.projects)
		}
		shared[home.projects] = append(shared[home.projects], home)
	}
	var files []unhookedFile
	for _, projects := range order {
		group := shared[projects]
		if group[0].omp {
			if !recorded[projects] {
				summary.Homes++
			}
			for _, home := range group {
				if _, err := s.ImportUsageHistory(ctx, home.dir, thisHost()); err != nil {
					pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "unhooked-failed",
						Where: "internal/callmeter/unhooked.go#IngestUnhooked"}, err, nil)
					summary.Unreadable++
				}
			}
			found, unreadable := ompChats(group[0].dir, search.Since)
			summary.Unreadable += unreadable
			for _, file := range found {
				if !sessions[file.session] {
					files = append(files, file)
				}
			}
			continue
		}
		var accounts []string
		unread := false
		for _, home := range group {
			account, err := ReadAccount(home.accountFile)
			if err != nil {
				summary.Unreadable++
				unread = true
				continue
			}
			if !slices.Contains(accounts, account.UUID) {
				accounts = append(accounts, account.UUID)
			}
		}
		if unread {
			continue // whose they are cannot be told now: the next run reads them
		}
		account := ""
		if len(accounts) == 1 {
			account = accounts[0]
		}
		if !recorded[projects] {
			summary.Homes++
		}
		found, unreadable := transcriptsUnder(projects, search.Since)
		summary.Unreadable += unreadable
		chats := map[string]bool{}
		for _, file := range found {
			if recorded[projects] && sessions[file.session] {
				continue
			}
			if recorded[projects] && len(accounts) > 1 {
				chats[file.session] = true
				continue
			}
			file.home, file.account = group[0].dir, account
			files = append(files, file)
		}
		summary.Unrecorded += len(chats)
	}
	return summary, s.readUnhooked(ctx, files, &summary)
}

// thisHost is the machine's name, nil when it cannot be read.
func thisHost() *string {
	if name, err := os.Hostname(); err == nil {
		return &name
	}
	return nil
}

// ompChats lists the chats of an omp home written at or after since, each its
// main file with the size and time of all its files: a sub-agent's may be the
// one that grew.
func ompChats(home string, since time.Time) (files []unhookedFile, unreadable int) {
	mains, err := omp.SessionFiles(home)
	if err != nil {
		return nil, 1
	}
	for _, main := range mains {
		name := strings.TrimSuffix(filepath.Base(main), ".jsonl")
		file := unhookedFile{path: main, home: home, omp: true, session: name[strings.LastIndex(name, "_")+1:]}
		paths := []string{main}
		for _, agent := range omp.Agents(main) {
			paths = append(paths, agent.Path)
		}
		for _, path := range paths {
			info, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue // removed since it was listed
			}
			if err != nil {
				unreadable++
				continue
			}
			file.size += info.Size()
			file.written = max(file.written, info.ModTime().UnixMilli())
		}
		if file.written >= since.UnixMilli() {
			files = append(files, file)
		}
	}
	return files, unreadable
}

// requestsOf reads one file's requests; partial says some of it could not be
// read, failed that none could.
func requestsOf(file unhookedFile) (requests []unhookedRequest, partial, failed bool) {
	if !file.omp {
		read, _, err := ReadRequests(file.path)
		for _, request := range read {
			requests = append(requests, unhookedRequest{RequestUsage: request.RequestUsage})
		}
		return requests, LinesSkipped(err), err != nil && !LinesSkipped(err)
	}
	read, err := omp.Requests(file.home, file.path)
	if errors.Is(err, omp.ErrNoHeader) {
		return nil, false, false // no chat, or none yet
	}
	for _, r := range read {
		requests = append(requests, unhookedRequest{account: &r.Account, micros: r.CostMicros, again: r.Purpose == omp.PurposeDiscarded, RequestUsage: RequestUsage{
			MessageID: r.ID, APIRequestID: r.APIRequestID, TS: r.TS, Model: r.Model, InputTokens: r.Input, CacheReadTokens: r.CacheRead,
			CacheCreationTokens: r.CacheWrite, CacheCreation5m: r.CacheWrite5m, CacheCreation1h: r.CacheWrite1h, OutputTokens: r.Output,
		}})
	}
	return requests, err != nil && len(requests) > 0, err != nil && len(requests) == 0
}

// transcriptsUnder lists the transcripts of a projects directory written at or
// after since: {project}/{session}.jsonl and what lies under {project}/{session}/.
func transcriptsUnder(projects string, since time.Time) (files []unhookedFile, unreadable int) {
	walkErr := filepath.WalkDir(projects, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			unreadable++
			return nil
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // removed since it was listed
		}
		if err != nil {
			unreadable++
			return nil
		}
		relative, err := filepath.Rel(projects, path)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(since) {
			return nil
		}
		parts := strings.Split(relative, string(filepath.Separator))
		session := parts[min(1, len(parts)-1)]
		files = append(files, unhookedFile{path: path, session: strings.TrimSuffix(session, ".jsonl"),
			size: info.Size(), written: info.ModTime().UnixMilli()})
		return nil
	})
	if walkErr != nil {
		unreadable++
	}
	return files, unreadable
}

// readUnhooked reads the files not yet read at their size and time, a batch at
// a time, and stores their requests.
func (s *Store) readUnhooked(ctx context.Context, files []unhookedFile, summary *UnhookedSummary) error {
	rows, err := s.db.QueryContext(ctx, "SELECT path, ts, size FROM unhooked_files")
	if err != nil {
		return fmt.Errorf("callmeter store %s: list the unhooked transcripts read: %w", s.path, err)
	}
	type stamp struct{ written, size int64 }
	read := map[string]stamp{}
	for rows.Next() {
		var path string
		var at stamp
		if err := rows.Scan(&path, &at.written, &at.size); err != nil {
			return errors.Join(fmt.Errorf("callmeter store %s: read an unhooked transcript's row: %w", s.path, err), rows.Close())
		}
		read[path] = at
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("callmeter store %s: list the unhooked transcripts read: %w", s.path, err)
	}
	files = slices.DeleteFunc(files, func(f unhookedFile) bool { return read[f.path] == stamp{f.written, f.size} })
	type parsed struct {
		requests []unhookedRequest
		partial  bool // some of it did not decode
		failed   bool // none of it could: read again next time
	}
	for batch := range slices.Chunk(files, unhookedBatch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		results := eachParallel(batch, func(file unhookedFile) parsed {
			requests, partial, failed := requestsOf(file)
			return parsed{requests: requests, partial: partial, failed: failed}
		})
		// A file is marked read after its last request, so one cut short is read
		// again; one that failed is never marked.
		var writes []func(*Tx) error
		for i, file := range batch {
			for _, request := range results[i].requests {
				writes = append(writes, func(tx *Tx) error { return tx.insertUnhooked(ctx, file, request) })
			}
			if results[i].failed {
				summary.Unreadable++
				continue
			}
			partial := results[i].partial
			writes = append(writes, func(tx *Tx) error {
				tx.OnCommit(func() {
					summary.Files++
					if partial {
						summary.Partial++
					}
				})
				return tx.markUnhookedRead(ctx, file)
			})
		}
		if err := inBatches(ctx, s, writes, func(tx *Tx, batch []func(*Tx) error) error {
			for _, write := range batch {
				if err := write(tx); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// insertUnhooked stores one request of a transcript. A request already there
// keeps its account and takes the usage of the read that holds more output: a
// copied transcript may stop early. An omp request takes the account of the
// latest read that names one: the pin that says who paid follows the answer.
func (t *Tx) insertUnhooked(ctx context.Context, file unhookedFile, request unhookedRequest) error {
	at := request.TS
	if at == 0 {
		at = file.written // no readable time of its own
	}
	row := Request{}
	ApplyUsage(&row, request.RequestUsage)
	account, engine := file.account, EngineClaude
	if request.account != nil {
		account = *request.account
	}
	if file.omp {
		engine = EngineOmp
	}
	if _, err := t.tx.ExecContext(ctx, `INSERT INTO unhooked_requests (request_id, session_id, ts, model, input_tokens,
				cache_read_tokens, cache_creation_tokens, cache_creation_5m_tokens, cache_creation_1h_tokens, output_tokens,
				account_uuid, home_dir, api_request_id, engine, cost_usd_micros) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (request_id) DO UPDATE SET model = excluded.model, input_tokens = excluded.input_tokens,
				cache_read_tokens = excluded.cache_read_tokens, cache_creation_tokens = excluded.cache_creation_tokens,
				cache_creation_5m_tokens = excluded.cache_creation_5m_tokens,
				cache_creation_1h_tokens = excluded.cache_creation_1h_tokens, output_tokens = excluded.output_tokens,
				engine = excluded.engine, cost_usd_micros = excluded.cost_usd_micros,
				api_request_id = COALESCE(excluded.api_request_id, api_request_id)
			WHERE excluded.output_tokens > COALESCE(output_tokens, -1)`,
		request.MessageID, file.session, at, row.Model, row.InputTokens, row.CacheReadTokens, row.CacheCreationTokens,
		row.CacheCreation5mTokens, row.CacheCreation1hTokens, row.OutputTokens, nullable(account), bound{column: "unhooked_requests.home_dir", value: file.home}, row.APIRequestID,
		engine, request.micros); err != nil {
		return fmt.Errorf("callmeter store %s: insert unhooked request %q: %w", t.path, request.MessageID, err)
	}
	if request.again {
		if _, err := t.tx.ExecContext(ctx, `DELETE FROM unhooked_requests WHERE session_id = ? AND request_id != ? AND ts = ? AND model IS ?
				AND input_tokens IS ? AND output_tokens IS ? AND cache_read_tokens IS ? AND cache_creation_tokens IS ?`,
			file.session, request.MessageID, at, row.Model, row.InputTokens, row.OutputTokens, row.CacheReadTokens, row.CacheCreationTokens); err != nil {
			return fmt.Errorf("callmeter store %s: drop the answer unhooked request %q stands for: %w", t.path, request.MessageID, err)
		}
	}
	if !file.omp || account == "" {
		return nil
	}
	if _, err := t.tx.ExecContext(ctx, "UPDATE unhooked_requests SET account_uuid = ?1 WHERE request_id = ?2 AND account_uuid IS NOT ?1",
		account, request.MessageID); err != nil {
		return fmt.Errorf("callmeter store %s: name the account of unhooked request %q: %w", t.path, request.MessageID, err)
	}
	return nil
}

// markUnhookedRead records that the transcript was read at its size and time.
func (t *Tx) markUnhookedRead(ctx context.Context, file unhookedFile) error {
	if _, err := t.tx.ExecContext(ctx, "INSERT OR REPLACE INTO unhooked_files (path, ts, size) VALUES (?, ?, ?)",
		bound{column: "unhooked_files.path", value: file.path}, file.written, file.size); err != nil {
		return fmt.Errorf("callmeter store %s: mark an unhooked transcript read: %w", t.path, err)
	}
	return nil
}

// stringsOf is the set of a one-column query's values.
func (s *Store) stringsOf(ctx context.Context, statement string) (set map[string]bool, err error) {
	rows, err := s.db.QueryContext(ctx, statement)
	if err != nil {
		return nil, fmt.Errorf("callmeter store %s: %s: %w", s.path, statement, err)
	}
	set = map[string]bool{}
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			return nil, errors.Join(fmt.Errorf("callmeter store %s: %s: %w", s.path, statement, err), rows.Close())
		}
		set[value.String] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("callmeter store %s: %s: %w", s.path, statement, err)
	}
	return set, nil
}
