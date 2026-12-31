// Package callmeter owns the callmeter store: one SQLite file recording every
// tool call a Claude chat or sub-agent makes, the model request that grouped
// it and the sub-agent that made it (docs/design.md § The store), plus the
// input sanitizer and the transcript readers the hook entry and the reports
// share. Every row comes from a hook event, or from the transcript of a
// session gone quiet (RecoverQuiet).
package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	modernsqlite "modernc.org/sqlite"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// SchemaVersion is the store schema this binary writes and reads, kept in
// PRAGMA user_version.
const SchemaVersion = 1

// BusyTimeout is how long a statement waits on a concurrent writer when the
// caller sets no tighter bound (OpenDBWaiting).
const BusyTimeout = 5 * time.Second

// AsyncBusyTimeout is how long a statement of a recorded async hook waits on a
// concurrent writer: Claude Code never waits on such a hook, and a report's
// write transaction on a large store can hold the lock for longer than
// BusyTimeout, so a hook that gave up at BusyTimeout lost its event. A sync
// hook, or an event no hook of the plugin is known to run, keeps BusyTimeout
// or the tighter bound its own timeout sets (hookentry.storeWait).
const AsyncBusyTimeout = 120 * time.Second

// SourceHook is the source a hook's write sets: the hook wrote the row.
const SourceHook = "hook"

// SourceTranscript is the source of a row the quiet-session recovery wrote
// from a transcript, no hook (RecoverQuiet).
const SourceTranscript = "transcript"

// SourceLedger is the source of a requests row that is a side call, no part of
// the conversation: one ingested from the cost ledger, which no transcript
// records, priced by Claude Code itself, or one of omp's own (CostSourceOmp).
const SourceLedger = "ledger"

// The cost_source of a request: CostSourceTable for one priced from the embedded
// price table, CostSourceOmp for one omp priced itself; SourceLedger is that of
// one Claude Code priced itself.
const (
	CostSourceTable = "table"
	CostSourceOmp   = "omp"
)

// The sessions.engine of a chat: the program it ran in.
const (
	EngineClaude = "claude"
	EngineOmp    = "omp"
)

// Fault stages: where a failure to record or parse happened. StageBinary and
// StageTerminated rows come only from ingesting missed.log (IngestMissed):
// binary from a wrapper line, terminated from a line the binary itself wrote
// (a signal, a busy or unavailable store, a panic: missedStage).
// IngestMissed writes such a row only beyond the identical rows already
// stored, so a missed.log claim ingested again adds none.
const (
	StagePayload    = "payload"
	StageStore      = "store"
	StageTranscript = "transcript"
	StageParse      = "parse"
	StageBinary     = "binary"
	StageTerminated = "terminated"
	StageRecovered  = "recovered" // work a transcript shows whose hook left nothing, rebuilt from it (RecoverQuiet)
)

// LossCause is the cause, in SQL, of a loss from before runs were counted: its
// fault row names none. A busy store stops a run under the same stage as a
// signal: its text tells.
const LossCause = `CASE WHEN stage = '` + StageBinary + `' THEN '` + string(outcome.BinaryMissing) + `'
	WHEN instr(error, ': ` + outcome.TerminatedByStoreBusy + `') > 0 THEN '` + string(outcome.StoreBusy) + `' ELSE '` + string(outcome.Signal) + `' END`

// ArchiveFile is the archive database's name, kept in the store file's own
// directory.
const ArchiveFile = "archive.db"

// schema is the one store DDL (docs/design.md § The store). Every column line
// is one tab, `name TYPE`, and one trailing comma but the table's last line,
// with no SQL comment: deriveTables derives the archive's tables and the
// columns completeSchema adds to an older store from this text. A column added
// after version 1 goes last in its table, so a store that gained it by ALTER
// has the order of one created fresh. A view's lines are indented by spaces,
// never a tab, its first line ending in `-- version N` (viewVersion; any change
// to a view's SQL raises N), its last line alone ending in `;` (deriveViews);
// a view reads only this store's own tables, never an attached database, so
// the file works opened alone, and uses no window function: a reader whose
// SQLite cannot parse a view (before 3.25 for window functions) cannot read
// the store at all.
const schema = `
CREATE TABLE IF NOT EXISTS calls (
	tool_use_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_id TEXT,
	agent_type TEXT,
	request_id TEXT,
	prompt_id TEXT,
	ts INTEGER,
	tool TEXT,
	input TEXT,
	cwd TEXT,
	duration_ms INTEGER,
	failed INTEGER,
	is_interrupt INTEGER,
	error TEXT,
	bytes_real INTEGER,
	bytes_delivered INTEGER,
	persisted_path TEXT,
	file_path TEXT,
	file_bytes INTEGER,
	file_bytes_before INTEGER,
	read_start INTEGER,
	read_lines INTEGER,
	read_total_lines INTEGER,
	effort TEXT,
	permission_mode TEXT,
	lines_added INTEGER,
	lines_removed INTEGER,
	commit_sha TEXT,
	commit_branch TEXT,
	test_runner TEXT,
	source TEXT,
	config_dir TEXT,
	seat_dir TEXT,
	result_tokens INTEGER,
	result_basis TEXT,
	result_write_micros INTEGER
);
CREATE INDEX IF NOT EXISTS calls_session_agent_ts ON calls(session_id, agent_id, ts);
CREATE INDEX IF NOT EXISTS calls_ts ON calls(ts);
CREATE INDEX IF NOT EXISTS calls_file_path ON calls(file_path);
CREATE INDEX IF NOT EXISTS calls_prompt ON calls(prompt_id);
CREATE INDEX IF NOT EXISTS calls_request ON calls(request_id);
CREATE TABLE IF NOT EXISTS requests (
	request_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_id TEXT,
	prompt_id TEXT,
	ts INTEGER,
	model TEXT,
	stop_reason TEXT,
	input_tokens INTEGER,
	cache_read_tokens INTEGER,
	cache_creation_tokens INTEGER,
	cache_creation_5m_tokens INTEGER,
	cache_creation_1h_tokens INTEGER,
	context_tokens INTEGER,
	output_tokens INTEGER,
	calls INTEGER,
	pending INTEGER,
	source TEXT,
	config_dir TEXT,
	seat_dir TEXT,
	thinking_tokens INTEGER,
	api_request_id TEXT,
	cost_usd_micros INTEGER,
	cost_source TEXT,
	query_source TEXT,
	account_uuid TEXT,
	unknowable INTEGER
);
CREATE INDEX IF NOT EXISTS requests_session_agent_pending ON requests(session_id, agent_id, pending);
CREATE INDEX IF NOT EXISTS requests_session_agent_ts ON requests(session_id, agent_id, ts);
CREATE INDEX IF NOT EXISTS requests_api_request_id ON requests(api_request_id);
CREATE INDEX IF NOT EXISTS requests_account_ts ON requests(account_uuid, ts) WHERE account_uuid IS NOT NULL;
CREATE TABLE IF NOT EXISTS agents (
	agent_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_type TEXT,
	prompt_id TEXT,
	parent_tool_use_id TEXT,
	started INTEGER,
	stopped INTEGER,
	transcript_path TEXT,
	total_tokens INTEGER,
	tool_uses INTEGER,
	model TEXT,
	source TEXT,
	config_dir TEXT,
	seat_dir TEXT,
	verdict TEXT,
	stop_source TEXT
);
CREATE INDEX IF NOT EXISTS agents_session ON agents(session_id);
CREATE TABLE IF NOT EXISTS agent_turns (
	agent_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	session_id TEXT,
	agent_type TEXT,
	prompt_id TEXT,
	started INTEGER,
	stopped INTEGER,
	start_event_id TEXT,
	stop_event_id TEXT,
	PRIMARY KEY (agent_id, seq)
);
CREATE TABLE IF NOT EXISTS turns (
	event_id TEXT PRIMARY KEY,
	event TEXT,
	session_id TEXT,
	agent_id TEXT,
	agent_type TEXT,
	prompt_id TEXT,
	ts INTEGER,
	effort TEXT,
	permission_mode TEXT,
	background_tasks TEXT,
	session_crons TEXT,
	last_assistant_message_bytes INTEGER,
	stop_hook_active INTEGER,
	seat_dir TEXT,
	origin TEXT
);
CREATE INDEX IF NOT EXISTS turns_session_ts ON turns(session_id, ts);
CREATE TABLE IF NOT EXISTS events (
	event_id TEXT PRIMARY KEY,
	event TEXT,
	ts INTEGER,
	session_id TEXT,
	agent_id TEXT,
	agent_type TEXT,
	prompt_id TEXT,
	effort TEXT,
	permission_mode TEXT,
	source TEXT,
	model TEXT,
	reason TEXT,
	trigger TEXT,
	error_type TEXT,
	load_reason TEXT,
	memory_type TEXT,
	file_path TEXT,
	tool_name TEXT,
	command_name TEXT,
	task_id TEXT,
	prompt_bytes INTEGER,
	detail TEXT,
	seat_dir TEXT,
	origin TEXT
);
CREATE INDEX IF NOT EXISTS events_session_ts ON events(session_id, ts);
CREATE INDEX IF NOT EXISTS events_event_ts ON events(event, ts);
CREATE INDEX IF NOT EXISTS events_agent_ts ON events(agent_id, ts);
CREATE TABLE IF NOT EXISTS sessions (
	session_id TEXT PRIMARY KEY,
	first_ts INTEGER,
	last_ts INTEGER,
	engine TEXT,
	model TEXT,
	start_source TEXT,
	end_reason TEXT,
	cwd TEXT,
	transcript_path TEXT,
	seat_dir TEXT,
	config_dir TEXT,
	host TEXT,
	tz_name TEXT,
	tz_offset_minutes INTEGER,
	cwd_ts INTEGER,
	transcript_path_ts INTEGER,
	seat_dir_ts INTEGER,
	config_dir_ts INTEGER,
	host_ts INTEGER,
	tz_name_ts INTEGER,
	tz_offset_minutes_ts INTEGER,
	ledger_offset INTEGER,
	transcript_state TEXT,
	transcript_state_count INTEGER,
	transcript_state_first_ts INTEGER,
	transcript_state_last_ts INTEGER,
	attended INTEGER
);
CREATE TABLE IF NOT EXISTS command_parts (
	tool_use_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	lang TEXT,
	program TEXT,
	args TEXT,
	files TEXT,
	parse_status TEXT,
	conditional INTEGER NOT NULL DEFAULT 0,
	parser INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (tool_use_id, seq)
);
CREATE TABLE IF NOT EXISTS faults (
	fault_id INTEGER PRIMARY KEY AUTOINCREMENT,
	ts INTEGER,
	session_id TEXT,
	tool_use_id TEXT,
	stage TEXT,
	error TEXT,
	op TEXT,
	outcome TEXT,
	cause TEXT,
	agent_id TEXT
);
CREATE INDEX IF NOT EXISTS faults_session_stage ON faults(session_id, stage);
CREATE INDEX IF NOT EXISTS faults_tool_use ON faults(tool_use_id);
CREATE TABLE IF NOT EXISTS compactions (
	entry_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_id TEXT,
	ts INTEGER,
	trigger TEXT,
	pre_tokens INTEGER,
	post_tokens INTEGER,
	cumulative_dropped_tokens INTEGER,
	duration_ms INTEGER,
	seat_dir TEXT,
	source TEXT
);
CREATE INDEX IF NOT EXISTS compactions_session_ts ON compactions(session_id, ts);
CREATE TABLE IF NOT EXISTS session_costs (
	session_id TEXT PRIMARY KEY,
	ts INTEGER,
	started INTEGER,
	cost_usd REAL,
	api_ms INTEGER,
	api_no_retry_ms INTEGER,
	tool_ms INTEGER,
	wall_ms INTEGER,
	model_costs TEXT,
	seat_dir TEXT
);
CREATE TABLE IF NOT EXISTS stop_hooks (
	entry_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_id TEXT,
	prompt_id TEXT,
	ts INTEGER,
	hook_count INTEGER,
	hook_errors INTEGER,
	seat_dir TEXT
);
CREATE INDEX IF NOT EXISTS stop_hooks_session_ts ON stop_hooks(session_id, ts);
CREATE TABLE IF NOT EXISTS stop_hook_runs (
	entry_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	ts INTEGER,
	name TEXT,
	command_bytes INTEGER,
	duration_ms INTEGER,
	PRIMARY KEY (entry_id, seq)
);
CREATE TABLE IF NOT EXISTS turn_durations (
	entry_id TEXT PRIMARY KEY,
	session_id TEXT,
	agent_id TEXT,
	prompt_id TEXT,
	ts INTEGER,
	duration_ms INTEGER,
	message_count INTEGER,
	background_agents INTEGER,
	seat_dir TEXT
);
CREATE INDEX IF NOT EXISTS turn_durations_session_ts ON turn_durations(session_id, ts);
CREATE TABLE IF NOT EXISTS meter_readings (
	reading_id TEXT PRIMARY KEY,
	ts INTEGER,
	meter TEXT,
	used_percentage REAL,
	resets_at INTEGER,
	account_uuid TEXT,
	organization_uuid TEXT,
	rate_limit_tier TEXT,
	seat_dir TEXT,
	host TEXT,
	session_id TEXT
);
CREATE INDEX IF NOT EXISTS meter_readings_account_window ON meter_readings(account_uuid, meter, resets_at);
CREATE TABLE IF NOT EXISTS unhooked_requests (
	request_id TEXT PRIMARY KEY,
	session_id TEXT,
	ts INTEGER,
	model TEXT,
	input_tokens INTEGER,
	cache_read_tokens INTEGER,
	cache_creation_tokens INTEGER,
	cache_creation_5m_tokens INTEGER,
	cache_creation_1h_tokens INTEGER,
	output_tokens INTEGER,
	account_uuid TEXT,
	home_dir TEXT,
	api_request_id TEXT,
	engine TEXT,
	cost_usd_micros INTEGER
);
CREATE INDEX IF NOT EXISTS unhooked_requests_api_request_id ON unhooked_requests(api_request_id);
CREATE TABLE IF NOT EXISTS unhooked_files (
	path TEXT PRIMARY KEY,
	ts INTEGER,
	size INTEGER
);
CREATE TABLE IF NOT EXISTS call_files (
	tool_use_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	ts INTEGER,
	tool TEXT,
	file_path TEXT,
	file_bytes INTEGER,
	file_bytes_before INTEGER,
	lines_added INTEGER,
	lines_removed INTEGER,
	PRIMARY KEY (tool_use_id, seq)
);
CREATE INDEX IF NOT EXISTS call_files_path ON call_files(file_path);
CREATE TABLE IF NOT EXISTS call_commits (
	tool_use_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	ts INTEGER,
	commit_sha TEXT,
	commit_branch TEXT,
	PRIMARY KEY (tool_use_id, seq)
);
CREATE TABLE IF NOT EXISTS omp_files (
	file_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	path TEXT NOT NULL,
	size INTEGER NOT NULL,
	mtime INTEGER NOT NULL,
	read_to INTEGER NOT NULL,
	last_entry TEXT NOT NULL,
	state TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS omp_files_session ON omp_files(session_id);
CREATE TABLE IF NOT EXISTS request_iterations (
	request_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	ts INTEGER,
	type TEXT,
	model TEXT,
	input_tokens INTEGER,
	cache_read_tokens INTEGER,
	cache_creation_tokens INTEGER,
	cache_creation_5m_tokens INTEGER,
	cache_creation_1h_tokens INTEGER,
	output_tokens INTEGER,
	PRIMARY KEY (request_id, seq)
);
CREATE TABLE IF NOT EXISTS run_counts (
	hour INTEGER NOT NULL,
	op TEXT NOT NULL,
	outcome TEXT NOT NULL,
	cause TEXT NOT NULL,
	n INTEGER NOT NULL,
	ms_sum INTEGER NOT NULL,
	ms_max INTEGER NOT NULL,
	hold_ms_max INTEGER NOT NULL,
	first_ts INTEGER NOT NULL,
	last_ts INTEGER NOT NULL,
	PRIMARY KEY (hour, op, outcome, cause)
);
CREATE TABLE IF NOT EXISTS missed_counters (
	path TEXT PRIMARY KEY,
	raised INTEGER NOT NULL,
	read INTEGER NOT NULL,
	unnamed INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS ledger_files (
	file_id INTEGER PRIMARY KEY,
	path TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	size INTEGER NOT NULL,
	mtime INTEGER NOT NULL,
	read_to INTEGER NOT NULL,
	tail INTEGER NOT NULL,
	calls INTEGER NOT NULL,
	faults INTEGER NOT NULL,
	partial INTEGER NOT NULL,
	skipped_ts INTEGER NOT NULL,
	hours TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ledger_calls (
	request_id TEXT PRIMARY KEY,
	file_id INTEGER NOT NULL,
	line_start INTEGER NOT NULL,
	state TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ledger_holds (
	request_id TEXT NOT NULL,
	file_id INTEGER NOT NULL,
	message_id TEXT NOT NULL,
	PRIMARY KEY (request_id, file_id)
);
CREATE VIEW IF NOT EXISTS recording_loss AS -- version 3
  WITH counted AS (
    SELECT hour - hour % 86400000 AS day, op, outcome, cause, n, last_ts FROM run_counts WHERE op LIKE 'hook.%'
    UNION ALL
    SELECT ts - ts % 86400000, NULL, 'failed', ` + LossCause + `, 1, ts
    FROM faults WHERE op IS NULL AND stage IN ('binary', 'terminated') AND ts IS NOT NULL
  ),
  days AS (
    SELECT day, SUM(CASE WHEN op IS NOT NULL THEN n END) AS runs,
      SUM(CASE WHEN outcome = 'failed' THEN n ELSE 0 END) AS failed,
      SUM(CASE WHEN outcome = 'cut' THEN n ELSE 0 END) AS cut,
      SUM(CASE WHEN outcome = 'lost' THEN n ELSE 0 END) AS lost,
      0 AS chats, MAX(last_ts) AS last_ts
    FROM counted GROUP BY day
    UNION ALL
    SELECT s.first_ts - s.first_ts % 86400000, NULL, 0, 0, 0, COUNT(*), NULL
    FROM sessions s WHERE s.first_ts IS NOT NULL
      AND EXISTS (SELECT 1 FROM requests r WHERE r.session_id = s.session_id AND r.pending = 1)
      AND NOT EXISTS (SELECT 1 FROM requests r WHERE r.session_id = s.session_id AND r.pending IS NOT 1)
    GROUP BY 1
  )
  SELECT date(d.day / 1000, 'unixepoch') AS day, SUM(d.runs) AS runs, SUM(d.failed) AS failed, SUM(d.cut) AS cut,
    SUM(d.lost) AS lost,
    (SELECT c.cause FROM counted c WHERE c.day = d.day AND c.outcome IN ('failed', 'cut')
      GROUP BY c.cause ORDER BY SUM(c.n) DESC, c.cause LIMIT 1) AS cause,
    SUM(d.chats) AS chats_without_cost, MAX(d.last_ts) AS last_ts
  FROM days d GROUP BY d.day;
CREATE VIEW IF NOT EXISTS request_cache AS -- version 2
  WITH party AS (
    SELECT r.request_id, r.session_id, r.agent_id, r.ts, r.model, r.cache_read_tokens,
      v.ts AS previous_ts, v.context_tokens AS expected_read, v.model AS previous_model
    FROM requests r LEFT JOIN requests v ON v.request_id = (SELECT e.request_id FROM requests e
        WHERE e.session_id IS r.session_id AND e.agent_id IS r.agent_id AND e.pending IS NOT 1 AND e.source IS NOT 'ledger'
          AND e.ts <= r.ts AND (e.ts < r.ts OR e.request_id < r.request_id)
        ORDER BY e.ts DESC, e.request_id DESC LIMIT 1)
    WHERE r.pending IS NOT 1 AND r.source IS NOT 'ledger' AND r.ts IS NOT NULL
  ),
  judged AS (
    SELECT p.*, p.ts - p.previous_ts AS gap_ms,
      (SELECT CASE
          WHEN e.cache_creation_5m_tokens > 0 AND e.cache_creation_1h_tokens > 0 THEN 'mixed'
          WHEN e.cache_creation_1h_tokens > 0 THEN '1h'
          WHEN e.cache_creation_5m_tokens > 0 THEN '5m'
        END
        FROM requests e
        WHERE e.session_id IS p.session_id AND e.agent_id IS p.agent_id AND e.pending IS NOT 1 AND e.source IS NOT 'ledger'
          AND e.ts <= p.ts AND (e.ts < p.ts OR e.request_id < p.request_id) AND e.cache_creation_tokens > 0
        ORDER BY e.ts DESC, e.request_id DESC LIMIT 1) AS entry_ttl,
      CASE
        WHEN p.previous_ts IS NULL THEN 'first'
        WHEN p.expected_read IS NULL OR p.cache_read_tokens IS NULL THEN NULL
        WHEN p.cache_read_tokens * 100 >= p.expected_read * 95 THEN 'hit'
        WHEN p.cache_read_tokens * 100 >= p.expected_read * 50 THEN 'partial'
        ELSE 'miss'
      END AS outcome
    FROM party p
  )
  SELECT j.request_id, j.gap_ms, j.entry_ttl, j.expected_read, j.outcome,
    CASE
      WHEN j.outcome NOT IN ('partial', 'miss') OR j.outcome IS NULL THEN NULL
      WHEN j.model IS NOT NULL AND j.previous_model IS NOT NULL AND j.model <> j.previous_model THEN 'model_changed'
      WHEN EXISTS (SELECT 1 FROM compactions c WHERE c.session_id IS j.session_id AND c.agent_id IS j.agent_id
          AND c.ts > j.previous_ts AND c.ts <= j.ts) THEN 'compacted'
      WHEN j.gap_ms > CASE j.entry_ttl WHEN '1h' THEN 3600000 WHEN '5m' THEN 300000 WHEN 'mixed' THEN 300000 END
        THEN 'expired'
      ELSE 'unknown'
    END AS cause
  FROM judged j;
`

// Store is an open callmeter database.
type Store struct {
	db       *sql.DB
	path     string
	complete bool // every table, column and index of schema is present
	// schemaErr is why an open could not complete the schema (completeSchema);
	// nil when complete.
	schemaErr error
	// retention is how long the store keeps rows; 0 keeps them forever (SetRetention).
	retention time.Duration
	owner     string // OnlyFor
}

// OnlyFor binds every batch from here on to the calls and requests of session:
// one that is another session's stays as it is. A program that can take over
// another's chat, ids and all, writes under it (omp). It is not for a store
// used by several goroutines.
func (s *Store) OnlyFor(session string) { s.owner = session }

// SchemaComplete reports whether every table, column and index of schema is
// present; false only when an open could not add them (a busy store), and a
// later open tries again (SchemaError says why).
func (s *Store) SchemaComplete() bool { return s.complete }

// SchemaError is why the open could not complete the store's schema, nil when
// it is complete: what a report names when Prune leaves the store alone.
func (s *Store) SchemaError() error { return s.schemaErr }

// ViewVersions is the version marker (viewVersion) of the store's view name
// and of the one this callmeter ships: a stored version above the shipped one
// is a newer release's view, which an open leaves in place (missingFromSchema)
// and a report must not read as its own.
func (s *Store) ViewVersions(ctx context.Context, name string) (stored, shipped int, err error) {
	var text string
	if err := s.db.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'view' AND name = ?", name).Scan(&text); err != nil {
		return 0, 0, fmt.Errorf("callmeter store %s: read the %s view: %w", s.path, name, err)
	}
	return viewVersion(text), viewVersion(schemaViews[name]), nil
}

// OpenDB opens the store at path with the default wait (OpenDBWaiting).
func OpenDB(ctx context.Context, path string) (*Store, error) {
	return OpenDBWaiting(ctx, path, clock.Bound(BusyTimeout))
}

// OpenDBWaiting opens (creating it and its directory) the store at path: WAL,
// a busy timeout of wait, foreign keys off, schema SchemaVersion. A store
// written by a newer schema is refused, never opened and misread.
//
// A store another process is creating at this instant answers SQLITE_BUSY at
// once — its switch to WAL takes no busy wait — so a busy open is retried
// until wait has passed: the first async hooks of a session all race to create
// the store, and the loser must not lose its record. wait is also the wait of
// every later statement on the store, since the driver does not stop a busy
// wait on a ctx deadline.
//
// An open of a current-version store writes nothing, except once, best effort,
// to add the tables, columns and indexes a store created before them lacks
// (completeSchema); Store.SchemaComplete tells whether it found or added them.
func OpenDBWaiting(ctx context.Context, path string, wait time.Duration) (*Store, error) {
	started := clock.Real.Now()
	deadline := started.Add(wait)
	for {
		store, err := openAndPrepare(ctx, path, wait)
		if err == nil || !IsBusy(err) || clock.Real.Now().After(deadline) {
			recordWait(ctx, "open", started, err)
			return store, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(err, fmt.Errorf("callmeter store %s: retry a busy open: %w", path, ctx.Err()))
		case <-clock.Real.After(openRetryDelay):
		}
	}
}

// recordWait writes the store-wait-end row of a wait for the store that took a
// millisecond or more.
func recordWait(ctx context.Context, step string, started time.Time, err error) {
	waited := clock.Real.Now().Sub(started).Milliseconds()
	if waited < 1 {
		return
	}
	detail := pluginlog.Fields{pluginlog.FieldStep: step, pluginlog.FieldDurMS: waited}
	if err != nil {
		detail[pluginlog.FieldErrorType] = StoreFailureClass(err)
	}
	pluginlog.From(ctx).Record(pluginlog.Row{Level: "debug", Event: "store-wait-end", Msg: "waited for the store",
		Where: "internal/callmeter/store.go#recordWait", Detail: detail})
}

// openRetryDelay spaces the retries of a busy open.
const openRetryDelay = 20 * time.Millisecond

// sqliteBusy is SQLite's primary result code SQLITE_BUSY.
const sqliteBusy = 5

// IsBusy reports whether err is SQLite answering SQLITE_BUSY.
func IsBusy(err error) bool {
	var sqliteError *modernsqlite.Error
	return errors.As(err, &sqliteError) && sqliteError.Code()&0xff == sqliteBusy
}

// ErrNewerSchema is wrapped by the refusal to open a store whose schema
// version is newer than SchemaVersion (a seat on a newer callmeter raised it):
// the hook names it `store unavailable: newer schema` (StoreFailureClass).
var ErrNewerSchema = errors.New("refusing to open it")

func openAndPrepare(ctx context.Context, path string, wait time.Duration) (*Store, error) {
	db, err := sqlitedb.OpenStore(ctx, path, wait)
	if err != nil {
		return nil, fmt.Errorf("open callmeter store: %w", err)
	}
	for _, tightenErr := range sqlitedb.Tighten(path) {
		pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "store-mode-failed", Msg: "the store stays readable by others",
			Where: "internal/callmeter/store.go#openAndPrepare"}, tightenErr, nil)
	}
	incomplete, err := prepare(ctx, db, path)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db, path: path, complete: incomplete == nil, schemaErr: incomplete}, nil
}

// prepare brings the store to SchemaVersion and returns, as incomplete, why its
// schema is not complete: nil for a fresh store, and for a current-version
// store whose missing parts completeSchema found or added. err is a store it
// cannot open.
func prepare(ctx context.Context, db *sql.DB, path string) (incomplete, err error) {
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return nil, fmt.Errorf("callmeter store %s: disable foreign keys: %w", path, err)
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, fmt.Errorf("callmeter store %s: read schema version: %w", path, err)
	}
	if version > SchemaVersion {
		return nil, fmt.Errorf(
			"callmeter store %s has schema version %d, newer than this callmeter's version %d: %w",
			path,
			version,
			SchemaVersion,
			ErrNewerSchema,
		)
	}
	if version == SchemaVersion {
		// current: an open writes nothing but, once, what a store created
		// before it lacks (best effort), so concurrent hooks never collide here
		return completeSchema(ctx, db, path), nil
	}
	started := clock.Real.Now()
	if err := createSchema(ctx, db, path); err != nil {
		return nil, err
	}
	recordSchema(ctx, "create", started)
	return nil, nil
}

// recordSchema writes the schema-end row of a store whose schema changed.
func recordSchema(ctx context.Context, step string, started time.Time) {
	pluginlog.From(ctx).Record(pluginlog.Row{Level: "info", Event: "schema-end", Msg: "the store's schema is complete",
		Where:  "internal/callmeter/store.go#recordSchema",
		Detail: pluginlog.Fields{pluginlog.FieldStep: step, pluginlog.FieldDurMS: clock.Real.Now().Sub(started).Milliseconds()}})
}

// completeSchema adds to a version-1 store whatever of schema it lacks, and
// writes again a view whose SQL is not the shipped one and whose version is
// not newer (an older binary's): a
// store created before a column, table, index or view existed has none of it,
// and the version stays 1 because every addition is only a column, a table or
// a view the store can do without (a hook then writes the old columns, and the
// prune leaves the store alone: Prune). An open that finds everything writes
// nothing, read-only queries only. An open that does not takes the write lock
// at BEGIN IMMEDIATE, works out again what is missing (a concurrent open may
// have added it), adds each missing column by ALTER TABLE and drops each such
// view, then runs schema, which creates the missing tables, indexes and views
// since every statement of it is IF NOT EXISTS, and commits. It returns nil
// when the store is complete. Any failure
// (busy included) rolls back and is returned, and the open goes on without
// (Store.SchemaError keeps it): an open must never lose a hook's record over
// it, and a later open tries again.
func completeSchema(ctx context.Context, db *sql.DB, path string) error {
	fail := func(step string, err error) error {
		return fmt.Errorf("callmeter store %s: complete the schema: %s: %w", path, step, err)
	}
	alters, schemaMissing, err := missingFromSchema(ctx, db)
	if err != nil {
		return fail("compare with the shipped schema", err)
	}
	if len(alters) == 0 && !schemaMissing {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fail("take a connection", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fail("begin", err)
	}
	started := clock.Real.Now()
	defer outcome.Locked()()
	rollback := func(step string, err error) error {
		if _, rollbackErr := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("roll back: %w", rollbackErr))
		}
		return fail(step, err)
	}
	if alters, _, err = missingFromSchema(ctx, conn); err != nil {
		return rollback("compare with the shipped schema", err)
	}
	for _, alter := range alters {
		if _, err := conn.ExecContext(ctx, alter); err != nil {
			return rollback(alter, err)
		}
	}
	if _, err := conn.ExecContext(ctx, schema); err != nil {
		return rollback("run the schema", err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return rollback("commit", err)
	}
	recordSchema(ctx, "complete", started)
	return nil
}

// queryer is what *sql.DB and *sql.Conn share for a read.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// missingFromSchema compares the store behind q with schema, writing nothing:
// the statements that bring what exists to schema before schema runs (an ALTER
// TABLE for each column missing from a table that exists, in schema order, and
// a DROP VIEW for each view whose SQL is not the shipped SQL and whose version
// marker (viewVersion) is not newer than the shipped one, so schema's CREATE
// VIEW IF NOT EXISTS writes it again; a newer release's view stays), and
// whether any table, index or view is missing as a whole.
func missingFromSchema(ctx context.Context, q queryer) (alters []string, schemaMissing bool, err error) {
	have := map[string]map[string]bool{}
	rows, err := q.QueryContext(ctx,
		"SELECT m.name, p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type = 'table'")
	if err != nil {
		return nil, false, fmt.Errorf("read the store's columns: %w", err)
	}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, false, errors.Join(fmt.Errorf("read the store's columns: %w", err), rows.Close())
		}
		if have[table] == nil {
			have[table] = map[string]bool{}
		}
		have[table][column] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, fmt.Errorf("read the store's columns: %w", err)
	}
	haveIndex := map[string]bool{}
	haveView := map[string]string{}
	rows, err = q.QueryContext(ctx,
		"SELECT type, name, COALESCE(sql, '') FROM sqlite_master WHERE type IN ('index', 'view')")
	if err != nil {
		return nil, false, fmt.Errorf("read the store's indexes and views: %w", err)
	}
	for rows.Next() {
		var kind, name, text string
		if err := rows.Scan(&kind, &name, &text); err != nil {
			return nil, false, errors.Join(fmt.Errorf("read the store's indexes and views: %w", err), rows.Close())
		}
		if kind == "index" {
			haveIndex[name] = true
		} else {
			haveView[name] = text
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, fmt.Errorf("read the store's indexes and views: %w", err)
	}
	for _, name := range sortedKeys(storeTables) {
		table := storeTables[name]
		if have[name] == nil {
			schemaMissing = true
			continue
		}
		for i, column := range table.columns {
			if !have[name][column] {
				alters = append(alters, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", name, table.definitions[i]))
			}
		}
	}
	for _, name := range schemaIndexes {
		if !haveIndex[name] {
			schemaMissing = true
		}
	}
	for _, name := range sortedKeys(schemaViews) {
		text, ok := haveView[name]
		switch {
		case !ok:
			schemaMissing = true
		case text != schemaViews[name] && viewVersion(text) <= viewVersion(schemaViews[name]):
			// a newer release's view stays: seats on two releases share the store
			alters = append(alters, "DROP VIEW "+name)
		}
	}
	return alters, schemaMissing, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// createSchema writes the schema and its version in one transaction that takes
// the write lock at BEGIN IMMEDIATE, so a concurrent writer is waited out by
// the busy timeout. A deferred transaction would read first and then fail with
// SQLITE_BUSY at its first write, no busy wait, whenever another async hook
// wrote in between — the store open that lost a hook's whole record. A failed
// create leaves the store at version 0.
func createSchema(ctx context.Context, db *sql.DB, path string) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("callmeter store %s: take a connection for the schema: %w", path, err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("callmeter store %s: release the schema connection: %w", path, closeErr))
		}
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("callmeter store %s: begin schema transaction: %w", path, err)
	}
	rollback := func(cause error) error {
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			return errors.Join(cause, fmt.Errorf("callmeter store %s: roll back schema: %w", path, err))
		}
		return cause
	}
	if _, err := conn.ExecContext(ctx, schema); err != nil {
		return rollback(fmt.Errorf("callmeter store %s: create schema: %w", path, err))
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion)); err != nil {
		return rollback(fmt.Errorf("callmeter store %s: set schema version: %w", path, err))
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return rollback(fmt.Errorf("callmeter store %s: commit schema: %w", path, err))
	}
	return nil
}

// OpenReadOnly is a handle that reads the store at path and can write nothing:
// no creation, no migration, no lock a writer waits on. A missing store is an
// error wrapping fs.ErrNotExist.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open callmeter store: %w", err)
	}
	db, err := sqlitedb.OpenReadWrite(path, clock.Bound(BusyTimeout))
	if err != nil {
		return nil, fmt.Errorf("open callmeter store: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return nil, errors.Join(fmt.Errorf("callmeter store %s: set query_only: %w", path, err), db.Close())
	}
	return &Store{db: db, path: path, complete: true}, nil
}

// Home is the directory the store lies in.
func (s *Store) Home() string { return filepath.Dir(s.path) }

// DB is the handle for read-only report queries.
func (s *Store) DB() *sql.DB { return s.db }

// Close closes the store.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close callmeter store %s: %w", s.path, err)
	}
	return nil
}

// Fault is one failure to record or parse.
type Fault struct {
	TS        int64 // Unix ms UTC
	SessionID string
	ToolUseID string
	Stage     string // one of the Stage* constants
	Error     string
	Once      bool   // write the row only when the session holds no fault of this stage and error yet (Tx.AddFault)
	AgentID   string // the sub-agent whose work it was
	Op        string // the operation (outcome.Ops) that wrote the row
	// Outcome and Cause are the run's own when the fault is what it lost; both
	// empty when the run went on with less.
	Outcome outcome.Word
	Cause   outcome.Cause
}

// AddFault records f in its own transaction; an empty id is stored as NULL.
func (s *Store) AddFault(ctx context.Context, f Fault) error {
	return s.Batch(ctx, func(tx *Tx) error { return tx.AddFault(ctx, f) })
}

// BatchIfFree is Batch only when the store's write lock is free at once.
// written is whether it committed, and stands whatever err says: err after a
// commit is only the failure to restore the store's own busy wait on its one
// connection, or to hand that connection back. Not written with no err means
// another writer holds the lock, and nothing was written.
func (s *Store) BatchIfFree(ctx context.Context, fn func(*Tx) error) (written bool, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("callmeter store %s: take its connection: %w", s.path, err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("callmeter store %s: release its connection: %w", s.path, closeErr))
		}
	}()
	restore, err := s.shortenBusyWait(ctx, conn, 0)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, restore()) }()
	tx, err := conn.BeginTx(ctx, nil)
	if IsBusy(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("callmeter store %s: begin transaction: %w", s.path, err)
	}
	defer outcome.Locked()()
	if err := fn(&Tx{tx: door{tx}, path: s.path, complete: s.SchemaComplete()}); err != nil {
		return false, errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("callmeter store %s: commit: %w", s.path, err)
	}
	return true, nil
}

// shortenBusyWait lowers conn's busy wait to at most millis milliseconds, and
// returns the call that puts the store's own wait back (a no-op when it was
// already that short); the driver does not end that wait at a ctx deadline, so
// this is how a caller bounds it.
func (s *Store) shortenBusyWait(ctx context.Context, conn *sql.Conn, millis int64) (restore func() error, err error) {
	restore = func() error { return nil }
	var wait int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&wait); err != nil {
		return restore, fmt.Errorf("callmeter store %s: read busy_timeout: %w", s.path, err)
	}
	if wait <= millis {
		return restore, nil
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", max(millis, 0))); err != nil {
		return restore, fmt.Errorf("callmeter store %s: set busy_timeout: %w", s.path, err)
	}
	return func() error {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout=%d", wait)); err != nil {
			return fmt.Errorf("callmeter store %s: restore busy_timeout: %w", s.path, err)
		}
		return nil
	}, nil
}

// AddFault records f as part of the transaction; an empty field but its stage
// and error is stored as NULL. A store without the columns after error
// (Store.SchemaComplete false) keeps the ones it has.
func (t *Tx) AddFault(ctx context.Context, f Fault) error {
	columns, values := "ts, session_id, tool_use_id, stage, error", "?1, ?2, ?3, ?4, ?5"
	args := []any{f.TS, nullString(f.SessionID), nullString(f.ToolUseID), f.Stage, bound{"faults.error", f.Stage, f.Error}}
	if t.complete {
		columns, values = columns+", op, outcome, cause, agent_id", values+", ?6, ?7, ?8, ?9"
		args = append(args, nullString(f.Op), nullString(string(f.Outcome)), nullString(string(f.Cause)), nullString(f.AgentID))
	}
	query := "INSERT INTO faults (" + columns + ") SELECT " + values
	if f.Once {
		// Decided under the write lock by the statement itself, through
		// faults_session_stage, so two hooks of a session cannot both write it;
		// the row may hold the text as an older version stored it.
		args = append(args, asStored(f.Error))
		query += fmt.Sprintf(" WHERE NOT EXISTS (SELECT 1 FROM faults WHERE session_id IS ?2 AND stage = ?4 AND error IN (?5, ?%d))", len(args))
	}
	if _, err := t.tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("callmeter store %s: add %s fault for call %q: %w", t.path, f.Stage, f.ToolUseID, err)
	}
	return nil
}

// pruneTable is one table of the prune: the predicate over its rows that have
// aged out and the columns that identify one row in the store and the archive.
type pruneTable struct {
	name     string
	verb     string   // REPLACE for aggregates, IGNORE for distinct facts
	key      []string // the row's identity, the same columns in the archive
	expired  string   // the rows that aged out; the cutoff is its one argument when it holds a ?
	archived string   // the rows phase 1 copies; empty means expired
}

// callsExpired is the calls predicate. A calls row with no ts (only its batch
// landed) ages by its request's ts, so calls is pruned before requests, while
// that request is still there.
const callsExpired = "COALESCE(ts, (SELECT r.ts FROM requests r WHERE r.request_id = calls.request_id)) < ?"

// pruneTables lists, in prune order, each table with its predicates (see
// pruneTable); any row with no timestamp has no age and stays. missed_counters
// is not one of them: it says how far missed.count was read, and never ages;
// nor are ledger_files, ledger_calls and ledger_holds, which say how far the
// cost ledger and its transcripts were read, and go with their file, nor
// omp_files, which says how far each omp session file was read: a pruned one
// would be recorded again whole.
// request_iterations follows requests, its rows aging with their request, the
// way command_parts, call_files and call_commits age with their call. command_parts goes
// last: its rows age with their call. Phase 1 copies a part whose call
// is expiring or already gone, and phase 2, running after the calls are
// deleted, removes the parts whose call is gone: an orphan has no cutoff of its
// own.
var pruneTables = []pruneTable{
	{name: "calls", verb: "REPLACE", key: []string{"tool_use_id"}, expired: callsExpired},
	{name: "requests", verb: "REPLACE", key: []string{"request_id"}, expired: "ts < ?"},
	// An iteration follows its request: phase 1 copies those of an expiring
	// request, phase 2, after the requests are deleted, removes those whose
	// request is gone.
	{
		name:     "request_iterations",
		verb:     "REPLACE",
		key:      []string{"request_id", "seq"},
		expired:  "request_id NOT IN (SELECT request_id FROM requests)",
		archived: "request_id NOT IN (SELECT request_id FROM requests) OR request_id IN (SELECT request_id FROM requests WHERE ts < ?)",
	},
	{name: "turns", verb: "IGNORE", key: []string{"event_id"}, expired: "ts < ?"},
	{name: "meter_readings", verb: "IGNORE", key: []string{"reading_id"}, expired: "ts < ?"},
	{name: "unhooked_requests", verb: "REPLACE", key: []string{"request_id"}, expired: "ts < ?"},
	{name: "unhooked_files", verb: "REPLACE", key: []string{"path"}, expired: "ts < ?"},
	{name: "events", verb: "IGNORE", key: []string{"event_id"}, expired: "ts < ?"},
	// A recreated store can reuse fault_id; inArchive checks the entire copy
	// before deletion, while phase 1 leaves the original archived fact intact.
	{name: "faults", verb: "IGNORE", key: []string{"fault_id"}, expired: "ts < ?"},
	{name: "run_counts", verb: "REPLACE", key: []string{"hour", "op", "outcome", "cause"}, expired: "hour < ?"},
	{name: "agents", verb: "REPLACE", key: []string{"agent_id"}, expired: "COALESCE(stopped, started) < ?"},
	{name: "agent_turns", verb: "IGNORE", key: []string{"agent_id", "seq"}, expired: "COALESCE(stopped, started) < ?"},
	{name: "sessions", verb: "REPLACE", key: []string{"session_id"}, expired: "last_ts < ?"},
	{name: "compactions", verb: "IGNORE", key: []string{"entry_id"}, expired: "ts < ?"},
	{name: "session_costs", verb: "REPLACE", key: []string{"session_id"}, expired: "ts < ?"},
	{name: "stop_hooks", verb: "IGNORE", key: []string{"entry_id"}, expired: "ts < ?"},
	{name: "stop_hook_runs", verb: "IGNORE", key: []string{"entry_id", "seq"}, expired: "ts < ?"},
	{name: "turn_durations", verb: "IGNORE", key: []string{"entry_id"}, expired: "ts < ?"},
	ofCalls("call_files"),
	ofCalls("call_commits"),
	ofCalls("command_parts"),
}

// ofCalls is a table whose rows are parts of a call.
func ofCalls(name string) pruneTable {
	const orphan = "tool_use_id NOT IN (SELECT tool_use_id FROM calls)"
	return pruneTable{
		name: name, verb: "IGNORE", key: []string{"tool_use_id", "seq"}, expired: orphan,
		archived: orphan + " OR tool_use_id IN (SELECT tool_use_id FROM calls WHERE " + callsExpired + ")",
	}
}

// archivePredicate is the predicate of the rows phase 1 copies.
func (t pruneTable) archivePredicate() string {
	if t.archived != "" {
		return t.archived
	}
	return t.expired
}

// inArchive requires an identical copy on every column the archive keeps.
// IS compares NULLs as well as values; omitted text is never compared.
func (t pruneTable) inArchive() string {
	return t.archiveMatch(archiveTables[t.name].columns)
}

func (t pruneTable) archiveMatch(columns []string) string {
	matches := make([]string, len(columns))
	for i, column := range columns {
		matches[i] = fmt.Sprintf("a.%s IS %s", column, t.stored(column))
	}
	return strings.Join(matches, " AND ")
}

// stored is the SQL of a column's value as the archive holds it: a text an
// older version stored goes through the door (storedText) on its way.
func (t pruneTable) stored(column string) string {
	kept := archiveTables[t.name]
	if at := slices.Index(kept.columns, column); at < 0 || !strings.Contains(kept.definitions[at], " TEXT") {
		return t.name + "." + column
	}
	return storedSQL(t.name, column)
}

func (t pruneTable) storedColumns() []string {
	var columns []string
	for _, column := range archiveTables[t.name].columns {
		columns = append(columns, t.stored(column))
	}
	return columns
}

// predicateArgs is the cutoff as the argument of a predicate that takes it, and
// no argument for one that does not.
func predicateArgs(predicate string, cutoff int64) []any {
	if strings.Contains(predicate, "?") {
		return []any{cutoff}
	}
	return nil
}

// omittedFromArchive names the text columns the archive never keeps: a
// command's sanitized input, an error text and an event's detail stay in the
// store only.
var omittedFromArchive = map[string]bool{
	"calls.input":   true,
	"calls.error":   true,
	"faults.error":  true,
	"events.detail": true,
}

// archiveTable is one table of the store's schema: its columns, with the
// definition of each, and the DDL of its archive twin.
type archiveTable struct {
	columns     []string // the kept columns, in store order
	definitions []string // the definition of each column, parallel to columns: `name TYPE`
	ddl         string   // CREATE TABLE IF NOT EXISTS archive.{table} (...)
}

// archiveTables is the archive's shape: the store schema's tables without
// their indexes and without the omittedFromArchive columns.
var archiveTables = deriveTables(schema, omittedFromArchive)

// storeTables is the store's own shape: every table of schema with every column,
// what completeSchema checks an open store against.
var storeTables = deriveTables(schema, nil)

// schemaIndexes names the indexes of schema.
var schemaIndexes = deriveIndexes(schema)

// schemaViews is each view of schema by name, as SQLite keeps its SQL in
// sqlite_master: what completeSchema compares a store's view with.
var schemaViews = deriveViews(schema)

// viewVersion is the version marker of a view's SQL, the `-- version N` that
// ends its first line; 0 when it carries none. Every release parses a stored
// view, a newer release's included, by this form.
func viewVersion(sql string) int {
	first, _, _ := strings.Cut(sql, "\n")
	_, marker, ok := strings.Cut(first, "-- version ")
	if !ok {
		return 0
	}
	version, err := strconv.Atoi(strings.TrimSpace(marker))
	if err != nil {
		return 0
	}
	return version
}

// deriveViews reads the views out of the store DDL text: each runs from its
// `CREATE VIEW IF NOT EXISTS {name} AS` line to the line ending in `;`. SQLite
// keeps a view's SQL as written, less its IF NOT EXISTS.
func deriveViews(ddl string) map[string]string {
	const create = "CREATE VIEW IF NOT EXISTS "
	views := map[string]string{}
	var name string
	var lines []string
	for _, line := range strings.Split(ddl, "\n") {
		if strings.HasPrefix(line, create) {
			name = strings.Fields(strings.TrimPrefix(line, create))[0]
			lines = []string{"CREATE VIEW " + strings.TrimPrefix(line, create)}
		} else if name != "" {
			lines = append(lines, line)
		}
		if name != "" && strings.HasSuffix(line, ";") {
			views[name] = strings.TrimSuffix(strings.Join(lines, "\n"), ";")
			name, lines = "", nil
		}
	}
	return views
}

// deriveIndexes reads the index names out of the store DDL text.
func deriveIndexes(ddl string) []string {
	const create = "CREATE INDEX IF NOT EXISTS "
	var names []string
	for _, line := range strings.Split(ddl, "\n") {
		if strings.HasPrefix(line, create) {
			names = append(names, strings.Fields(strings.TrimPrefix(line, create))[0])
		}
	}
	return names
}

// deriveTables reads the tables out of the store DDL text, one column per line
// (see schema), and rebuilds each without the columns omit names as
// `table.column`.
func deriveTables(ddl string, omit map[string]bool) map[string]archiveTable {
	const create = "CREATE TABLE IF NOT EXISTS "
	tables := map[string]archiveTable{}
	var name string
	var lines, columns, definitions []string
	for _, line := range strings.Split(ddl, "\n") {
		switch {
		case strings.HasPrefix(line, create):
			name = strings.Fields(strings.TrimPrefix(line, create))[0]
			lines, columns, definitions = nil, nil, nil
		case name != "" && strings.HasPrefix(line, "\t"):
			definition := strings.TrimSuffix(strings.TrimSpace(line), ",")
			column := strings.Fields(definition)[0]
			if omit[name+"."+column] {
				continue
			}
			lines = append(lines, definition)
			if column != "PRIMARY" {
				columns = append(columns, column)
				definitions = append(definitions, definition)
			}
		case name != "" && strings.HasPrefix(line, ")"):
			tables[name] = archiveTable{
				columns:     columns,
				definitions: definitions,
				ddl:         create + "archive." + name + " (\n\t" + strings.Join(lines, ",\n\t") + "\n)",
			}
			name = ""
		}
	}
	return tables
}

// pruneAfterArchive is the seam between the two phases of Prune: nil in
// production, a test sets it to stop the prune after phase 1 has committed (an
// error it returns ends Prune before phase 2) or to act between the phases.
var pruneAfterArchive func() error

// pruneAfterChunk runs after each committed delete chunk: nil in production, a
// test sets it to see the write lock free between chunks.
var pruneAfterChunk func()

// Prune removes every row older than before from the store and keeps its copy
// in archive.db beside the store (see archiveTables): calls, requests, turns,
// events, faults, compactions, stop_hooks, stop_hook_runs, turn_durations,
// meter_readings, unhooked_requests and unhooked_files by ts; run_counts by its hour; session_costs by the ts of its snapshot; agents and agent_turns by
// COALESCE(stopped, started); sessions by last_ts; every request_iterations
// row whose request is gone, and then every command_parts row whose call is
// gone. It returns how many store rows went.
//
// A commit spanning two WAL databases is atomic per file only, so each
// transaction writes one file. Phase 1 uses deferred archive transactions of
// at most pruneChunk rows: aggregates replace an older copy, facts retain the
// first copy of their key. Phase 2 uses short immediate store transactions and
// deletes only rows identical to their committed archive copy. A changed fact
// whose key the archive already holds stays in the store past retention.
// Committed chunks survive a failure; the next prune resumes from those copies.
//
// A store whose schema is incomplete (SchemaComplete: an open could not add
// what it lacked, SchemaError naming why) is left alone and returns 0, nil: the prune's statements name
// columns and tables it lacks. A later open that completes the store prunes it.
//
// A store with no row to archive is left alone and archive.db is never
// attached, so a prune with nothing to do creates no file beside the store.
func (s *Store) Prune(ctx context.Context, before time.Time) (removed int64, err error) {
	if !s.complete {
		return 0, nil
	}
	cutoff := before.UnixMilli()
	pending, err := s.anyToArchive(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	if !pending {
		return 0, nil
	}
	started := clock.Real.Now()
	defer func() {
		row := pluginlog.Row{Level: "info", Event: "prune-end", Msg: "old rows moved to the archive", Where: "internal/callmeter/store.go#Prune",
			Detail: pluginlog.Fields{pluginlog.FieldRows: removed, pluginlog.FieldDurMS: clock.Real.Now().Sub(started).Milliseconds()}}
		if err == nil { // else the caller says it
			pluginlog.From(ctx).Record(row)
		}
	}()
	archivePath := filepath.Join(filepath.Dir(s.path), ArchiveFile)
	if err := sqlitedb.MakePrivate(archivePath); err != nil {
		return 0, fmt.Errorf("callmeter store %s: archive: %w", s.path, err)
	}
	// ATTACH belongs to one connection and cannot run inside a transaction.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("callmeter store %s: take a connection to prune: %w", s.path, err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("callmeter store %s: release the prune connection: %w", s.path, closeErr))
		}
	}()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS archive", archivePath); err != nil {
		return 0, fmt.Errorf("callmeter store %s: archive attach %s: %w", s.path, archivePath, err)
	}
	defer func() {
		if _, detachErr := conn.ExecContext(context.WithoutCancel(ctx), "DETACH DATABASE archive"); detachErr != nil {
			err = errors.Join(err, fmt.Errorf("callmeter store %s: archive detach %s: %w", s.path, archivePath, detachErr))
		}
	}()
	if err := s.archiveExpired(ctx, conn, archivePath, cutoff); err != nil {
		return 0, err
	}
	if pruneAfterArchive != nil {
		if err := pruneAfterArchive(); err != nil {
			return 0, fmt.Errorf("callmeter store %s: prune stopped between phase 1 (archive) and phase 2 (delete): %w", s.path, err)
		}
	}
	return s.deleteArchived(ctx, conn, cutoff)
}

// pruneTransaction uses the phase's transaction mode and rolls back only the
// current chunk on failure, even when the caller's context was cancelled.
func (s *Store) pruneTransaction(ctx context.Context, conn *sql.Conn, begin, phase string, fn func() error) error {
	if _, err := conn.ExecContext(ctx, begin); err != nil {
		return fmt.Errorf("callmeter store %s: begin prune %s: %w", s.path, phase, err)
	}
	if begin != "BEGIN" { // the archive's phase leaves the store's lock free
		defer outcome.Locked()()
	}
	rollback := func(cause error) error {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
			return errors.Join(cause, fmt.Errorf("callmeter store %s: roll back prune %s: %w", s.path, phase, err))
		}
		return cause
	}
	if err := fn(); err != nil {
		return rollback(fmt.Errorf("callmeter store %s: prune %s: %w", s.path, phase, err))
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return rollback(fmt.Errorf("callmeter store %s: commit prune %s: %w", s.path, phase, err))
	}
	return nil
}

// anyToArchive reports whether any pruneTables entry holds a row phase 1 would
// copy. Every expired row is one of them, so false means the prune has nothing
// to archive and nothing to delete.
func (s *Store) anyToArchive(ctx context.Context, cutoff int64) (bool, error) {
	for _, table := range pruneTables {
		predicate := table.archivePredicate()
		var found bool
		if err := s.db.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT EXISTS (SELECT 1 FROM %s WHERE %s)", table.name, predicate,
		), predicateArgs(predicate, cutoff)...).Scan(&found); err != nil {
			return false, fmt.Errorf("callmeter store %s: look for %s rows to prune: %w", s.path, table.name, err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

const pruneChunk = 2000

// archiveExpired commits archive-only chunks without reserving the main store's
// write lock. Missing keys select facts; missing identical copies select aggregates.
func (s *Store) archiveExpired(ctx context.Context, conn *sql.Conn, archivePath string, cutoff int64) error {
	if err := s.pruneTransaction(ctx, conn, "BEGIN", "phase 1 (archive)", func() error {
		return prepareArchive(ctx, conn, archivePath)
	}); err != nil {
		return err
	}
	for _, table := range pruneTables {
		columns := strings.Join(archiveTables[table.name].columns, ", ")
		values := strings.Join(table.storedColumns(), ", ")
		predicate := table.archivePredicate()
		match := table.archiveMatch(table.key)
		if table.verb == "REPLACE" {
			match = table.inArchive()
		}
		for {
			var copied int64
			err := s.pruneTransaction(ctx, conn, "BEGIN", "phase 1 (archive)", func() error {
				result, err := conn.ExecContext(ctx, fmt.Sprintf(
					"INSERT OR %s INTO archive.%s (%s) SELECT %s FROM %s WHERE (%s) AND NOT EXISTS (SELECT 1 FROM archive.%s a WHERE %s) LIMIT %d",
					table.verb, table.name, columns, values, table.name, predicate, table.name, match, pruneChunk,
				), predicateArgs(predicate, cutoff)...)
				if err != nil {
					return fmt.Errorf("archive %s: %w", table.name, err)
				}
				copied, err = result.RowsAffected()
				if err != nil {
					return fmt.Errorf("count the archived %s: %w", table.name, err)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if copied == 0 {
				break
			}
		}
	}
	return nil
}

// deleteArchived selects candidates without the write lock, then rechecks their
// expiry and identical copies under it. A large prefix of conflicting facts
// therefore cannot turn a candidate scan into a long write transaction.
func (s *Store) deleteArchived(ctx context.Context, conn *sql.Conn, cutoff int64) (removed int64, err error) {
	for _, table := range pruneTables {
		predicate := fmt.Sprintf("(%s) AND EXISTS (SELECT 1 FROM archive.%s a WHERE %s)", table.expired, table.name, table.inArchive())
		for {
			ids, err := pruneRowIDs(ctx, conn, table.name, predicate, cutoff)
			if err != nil {
				return removed, err
			}
			if len(ids) == 0 {
				break
			}
			var deleted int64
			err = s.pruneTransaction(ctx, conn, "BEGIN IMMEDIATE", "phase 2 (delete)", func() error {
				marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
				args := append(predicateArgs(predicate, cutoff), ids...)
				result, err := conn.ExecContext(ctx, fmt.Sprintf(
					"DELETE FROM %s WHERE %s AND rowid IN (%s)", table.name, predicate, marks,
				), args...)
				if err != nil {
					return fmt.Errorf("delete %s: %w", table.name, err)
				}
				deleted, err = result.RowsAffected()
				if err != nil {
					return fmt.Errorf("count the deleted %s: %w", table.name, err)
				}
				return nil
			})
			if err != nil {
				return removed, err
			}
			removed += deleted
			if pruneAfterChunk != nil {
				pruneAfterChunk()
			}
			if deleted == 0 {
				break
			}
			// Give a waiting hook a chance to acquire the lock before the next chunk.
			if err := pauseClock.Sleep(ctx, WritePause); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

func pruneRowIDs(ctx context.Context, conn *sql.Conn, table, predicate string, cutoff int64) ([]any, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(
		"SELECT rowid FROM %s WHERE %s LIMIT %d", table, predicate, pruneChunk,
	), predicateArgs(predicate, cutoff)...)
	if err != nil {
		return nil, fmt.Errorf("select %s prune chunk: %w", table, err)
	}
	defer rows.Close()
	ids := make([]any, 0, pruneChunk)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read %s prune chunk: %w", table, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s prune chunk: %w", table, err)
	}
	return ids, nil
}

// refuseNewerArchive is an error for an archive written by a newer schema.
func refuseNewerArchive(archivePath string, version int) error {
	if version > SchemaVersion {
		return fmt.Errorf(
			"archive %s has schema version %d, newer than this callmeter's version %d: refusing to write it",
			archivePath,
			version,
			SchemaVersion,
		)
	}
	return nil
}

// OpenArchive is a handle that rewrites the archive at path in place: no
// creation, no migration, no change of journal mode. An archive a newer schema
// wrote is refused.
func OpenArchive(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open callmeter archive: %w", err)
	}
	db, err := sqlitedb.OpenImmediate(path, clock.Bound(BusyTimeout))
	if err != nil {
		return nil, fmt.Errorf("open callmeter archive: %w", err)
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, errors.Join(fmt.Errorf("archive %s: read schema version: %w", path, err), db.Close())
	}
	if err := refuseNewerArchive(path, version); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db, path: path, complete: true}, nil
}

// prepareArchive creates the archive's tables on first use, adds to a table an
// older archive wrote the kept columns it lacks, and stamps its version; an
// archive written by a newer schema is refused, never written.
func prepareArchive(ctx context.Context, conn *sql.Conn, archivePath string) error {
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA archive.user_version").Scan(&version); err != nil {
		return fmt.Errorf("archive %s: read schema version: %w", archivePath, err)
	}
	if err := refuseNewerArchive(archivePath, version); err != nil {
		return err
	}
	for _, table := range pruneTables {
		if _, err := conn.ExecContext(ctx, archiveTables[table.name].ddl); err != nil {
			return fmt.Errorf("archive %s: create the table in %s: %w", table.name, archivePath, err)
		}
		if err := addArchiveColumns(ctx, conn, table.name, archivePath); err != nil {
			return err
		}
	}
	if version == 0 {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA archive.user_version=%d", SchemaVersion)); err != nil {
			return fmt.Errorf("archive %s: set schema version: %w", archivePath, err)
		}
	}
	return nil
}

// addArchiveColumns adds to archive.{table} each kept column an archive written
// before the column existed lacks, so the prune's copy statements name only
// columns the archive has.
func addArchiveColumns(ctx context.Context, conn *sql.Conn, table, archivePath string) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA archive.table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("archive %s: read the columns of %s: %w", table, archivePath, err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return errors.Join(fmt.Errorf("archive %s: read the columns of %s: %w", table, archivePath, err), rows.Close())
		}
		have[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("archive %s: read the columns of %s: %w", table, archivePath, err)
	}
	kept := archiveTables[table]
	for i, column := range kept.columns {
		if have[column] {
			continue
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("ALTER TABLE archive.%s ADD COLUMN %s", table, kept.definitions[i])); err != nil {
			return fmt.Errorf("archive %s: add column %s in %s: %w", table, column, archivePath, err)
		}
	}
	return nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
