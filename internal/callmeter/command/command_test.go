package command

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/runner"
	"github.com/rezzminator/callmeter/internal/selfcheck"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// mapEnv is a Getenv over a fixed map.
func mapEnv(env map[string]string) paths.Getenv {
	return func(name string) string { return env[name] }
}

// lab is a scratch state home and a scratch user home with its own seat.
type lab struct {
	getenv    paths.Getenv
	userHome  string
	seat      string // the user's own Claude Code dir, $HOME/.claude
	storePath string
	logs      string // the plugin log directory: missed.log and the level files
}

func newLab(t *testing.T) lab {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	userHome := filepath.Join(root, "user")
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(userHome, 0o700); err != nil {
		t.Fatal(err)
	}
	return lab{
		getenv:    mapEnv(map[string]string{paths.EnvHome: state, "HOME": userHome}),
		userHome:  userHome,
		seat:      filepath.Join(userHome, ".claude"),
		storePath: paths.Store(state),
		logs:      filepath.Join(userHome, ".local", "state", "callmeter", "logs"),
	}
}

func (fixture lab) run(args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = CLI(args, &out, &errs, fixture.getenv)
	return code, out.String(), errs.String()
}

// seedRead records one Read call of file in session, run from seat, now.
func (fixture lab) seedRead(t *testing.T, id, session, file, seat string) {
	t.Helper()
	fixture.seedReadAt(t, id, session, file, seat, time.Now())
}

// seedReadAt records one Read call of file in session, run from seat, at ts.
func (fixture lab) seedReadAt(t *testing.T, id, session, file, seat string, ts time.Time) {
	t.Helper()
	ctx := context.Background()
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	call := callmeter.Call{
		ToolUseID: id, SessionID: callmeter.Ptr(session), AgentID: callmeter.Ptr(""),
		TS: callmeter.Ptr(ts.UnixMilli()), Tool: callmeter.Ptr("Read"),
		Cwd: callmeter.Ptr(filepath.Dir(file)), FilePath: callmeter.Ptr(file),
		// failed=0 is what PostToolUse sets on a Read that ran; with it NULL the row
		// reads as PostToolBatch-only and the report names it in a note.
		Failed:         callmeter.Ptr(false),
		BytesDelivered: callmeter.Ptr(int64(1234)), Source: callmeter.Ptr(callmeter.SourceHook),
		SeatDir: callmeter.Ptr(seat),
	}
	if err := store.UpsertCall(ctx, call, callmeter.Overwrite); err != nil {
		t.Fatalf("seed call: %v", err)
	}
	// The hook that records a call touches its chat: without one a report could
	// not look.
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO sessions (session_id, first_ts, last_ts, seat_dir) VALUES (?1, ?2, ?2, ?3)
		ON CONFLICT (session_id) DO UPDATE SET last_ts = max(COALESCE(last_ts, 0), excluded.last_ts)`, session, ts.UnixMilli(), seat); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

func TestCallmeterCLIReportOverASeededStoreRendersTheTable(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	code, stdout, stderr := fixture.run("report", "files")
	if code != 0 || stderr != "" {
		t.Fatalf("report files = %d, want 0 and a quiet stderr\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	title := belowLooked(stdout)[0]
	if !strings.HasPrefix(title, "callmeter files") || !strings.Contains(title, "window: all time") ||
		!strings.Contains(stdout, "/work/one.md") {
		t.Fatalf("report files stdout = %q, want a title naming the whole-store window and the seeded file", stdout)
	}
}

// writeConfig puts content in the lab's settings file, {CALLMETER_HOME}/config.json.
func (fixture lab) writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := paths.Config(filepath.Dir(fixture.storePath))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// storedCalls is the number of calls the lab's store holds.
func (fixture lab) storedCalls(t *testing.T) int {
	t.Helper()
	store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	var n int
	if err := store.DB().QueryRow("SELECT COUNT(*) FROM calls").Scan(&n); err != nil {
		t.Fatalf("count calls: %v", err)
	}
	return n
}

// seedAgedReads records a read from a year ago and one from now.
func (fixture lab) seedAgedReads(t *testing.T) {
	t.Helper()
	fixture.seedReadAt(t, "toolu_old", "sess-1", "/work/old.md", fixture.seat, time.Now().Add(-365*24*time.Hour))
	fixture.seedRead(t, "toolu_new", "sess-1", "/work/new.md", fixture.seat)
}

// TestCallmeterCLIReportKeepsEveryRowWithoutAConfig: with no config.json a
// report prunes nothing, however old a row is, and its window is the whole store.
func TestCallmeterCLIReportKeepsEveryRowWithoutAConfig(t *testing.T) {
	fixture := newLab(t)
	fixture.seedAgedReads(t)
	code, stdout, stderr := fixture.run("report", "files")
	if code != 0 || stderr != "" {
		t.Fatalf("report files = %d, want 0 and a quiet stderr\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	title := belowLooked(stdout)[0]
	if !strings.Contains(title, "window: all time") || !strings.Contains(stdout, "/work/old.md") || !strings.Contains(stdout, "/work/new.md") {
		t.Errorf("report files stdout = %q, want the whole-store window and both files", stdout)
	}
	if n := fixture.storedCalls(t); n != 2 {
		t.Errorf("store holds %d calls after a report with no config, want 2", n)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fixture.storePath), "archive.db")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a report with no config wrote archive.db (stat err %v)", err)
	}
}

// TestCallmeterCLIReportPrunesToTheConfiguredRetention: retention_days in
// config.json is the old behavior with a window of the user's choosing: older
// rows are archived and pruned, the default window is the retention, and a
// --since beyond it is clamped with one note.
func TestCallmeterCLIReportPrunesToTheConfiguredRetention(t *testing.T) {
	fixture := newLab(t)
	fixture.seedAgedReads(t)
	fixture.writeConfig(t, `{"retention_days": 30}`)
	code, stdout, stderr := fixture.run("report", "files")
	if code != 0 || stderr != "" {
		t.Fatalf("report files = %d, want 0 and a quiet stderr\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	title := belowLooked(stdout)[0]
	if !strings.Contains(title, "window: since ") || strings.Contains(stdout, "/work/old.md") || !strings.Contains(stdout, "/work/new.md") {
		t.Errorf("report files stdout = %q, want a retention-window title and only the new file", stdout)
	}
	if n := fixture.storedCalls(t); n != 1 {
		t.Errorf("store holds %d calls after a 30-day prune, want 1", n)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fixture.storePath), "archive.db")); err != nil {
		t.Errorf("the pruned row was not archived: %v", err)
	}
	code, _, stderr = fixture.run("report", "files", "--since", "90d")
	if code != 0 || !strings.Contains(stderr, "--since 90d is older than the 30-day retention window; clamped to ") {
		t.Errorf("report files --since 90d = %d, stderr %q, want 0 and the clamp note", code, stderr)
	}
	code, _, stderr = fixture.run("report", "files", "--since", "7d")
	if code != 0 || stderr != "" {
		t.Errorf("report files --since 7d = %d, stderr %q, want 0 and a quiet stderr: inside the window", code, stderr)
	}
}

// TestCallmeterCLIReportRefusesABadConfigBeforeTouchingTheStore: a settings
// file the report cannot trust stops it with a line naming the file, so a typo
// never silently keeps or drops rows.
func TestCallmeterCLIReportRefusesABadConfigBeforeTouchingTheStore(t *testing.T) {
	for name, content := range map[string]string{
		"malformed":        `{"retention_days": `,
		"misspelled key":   `{"retention_day": 30}`,
		"negative":         `{"retention_days": -5}`,
		"empty":            ``,
		"wrong value type": `{"retention_days": "30"}`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLab(t)
			fixture.seedAgedReads(t)
			path := fixture.writeConfig(t, content)
			code, stdout, stderr := fixture.run("report", "files")
			if code != 1 || stdout != "" || !strings.Contains(stderr, path) {
				t.Fatalf("report with a bad config = %d, stdout %q, stderr %q; want 1, no stdout, a stderr line naming %s", code, stdout, stderr, path)
			}
			if n := fixture.storedCalls(t); n != 2 {
				t.Errorf("store holds %d calls after a refused report, want 2 untouched", n)
			}
		})
	}
}

// withEnv is the lab with one more variable set.
func (fixture lab) withEnv(name, value string) lab {
	base := fixture.getenv
	fixture.getenv = func(key string) string {
		if key == name {
			return value
		}
		return base(key)
	}
	return fixture
}

// TestCallmeterCLIReportReadsRetentionFromTheEnvironment: CALLMETER_RETENTION_DAYS
// beats config.json, and a bad value is reported by its name on stderr while the
// report runs with the default, keeping every row, never with the file's window.
func TestCallmeterCLIReportReadsRetentionFromTheEnvironment(t *testing.T) {
	for name, c := range map[string]struct {
		file, env string
		calls     int
		quiet     bool
	}{
		"env prunes with no file":          {"", "30", 1, true},
		"env 0 keeps what the file prunes": {`{"retention_days": 30}`, "0", 2, true},
		"env beats the file":               {`{"retention_days": 9999}`, "30", 1, true},
		"blank env leaves the file":        {`{"retention_days": 30}`, "  ", 1, true},
		"bad env keeps every row":          {`{"retention_days": 30}`, "monthly", 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLab(t).withEnv("CALLMETER_RETENTION_DAYS", c.env)
			fixture.seedAgedReads(t)
			if c.file != "" {
				fixture.writeConfig(t, c.file)
			}
			code, stdout, stderr := fixture.run("report", "files")
			if code != 0 {
				t.Fatalf("report files = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if got := fixture.storedCalls(t); got != c.calls {
				t.Errorf("store holds %d calls, want %d (env %q, file %q)", got, c.calls, c.env, c.file)
			}
			if c.quiet && stderr != "" {
				t.Errorf("stderr = %q, want it quiet", stderr)
			}
			if !c.quiet && !strings.Contains(stderr, "CALLMETER_RETENTION_DAYS \"monthly\"") {
				t.Errorf("stderr = %q, want a line naming CALLMETER_RETENTION_DAYS and its value", stderr)
			}
			if !c.quiet && !strings.Contains(stdout, "window: all time") {
				t.Errorf("stdout = %q, want the default whole-store window after a bad variable", stdout)
			}
		})
	}
}

func TestCallmeterCLIReportWithoutStoreSaysSoAndCreatesNothing(t *testing.T) {
	fixture := newLab(t)
	code, stdout, stderr := fixture.run("report", "files")
	want := "could not look: no store at " + fixture.storePath + "\n"
	if code != 1 || stdout != want {
		t.Fatalf("report without store = %d, want 0 and %q\nstdout:\n%s\nstderr:\n%s", code, want, stdout, stderr)
	}
	if _, err := os.Stat(fixture.storePath); !os.IsNotExist(err) {
		t.Fatalf("report created the store %s (stat err %v)", fixture.storePath, err)
	}
}

func TestCallmeterCLIReportUnreadableStoreFails(t *testing.T) {
	for name, stage := range map[string]func(path string) error{
		"directory": func(path string) error { return os.MkdirAll(path, 0o700) },
		"garbage": func(path string) error {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			return os.WriteFile(path, bytes.Repeat([]byte("not a database "), 512), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLab(t)
			if err := stage(fixture.storePath); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := fixture.run("report", "files")
			if code != 1 || !strings.Contains(stderr, "callmeter: cannot open store "+fixture.storePath) {
				t.Fatalf("report over a %s store = %d\nstdout:\n%s\nstderr:\n%s", name, code, stdout, stderr)
			}
		})
	}
}

func TestCallmeterCLIUnknownTopicOrActionPrintsUsage(t *testing.T) {
	fixture := newLab(t)
	for _, args := range [][]string{{"report", "bogus"}, {"report"}, {"bogus"}, {"report", "files", "--bogus"}, {}} {
		code, _, stderr := fixture.run(args...)
		if code != 2 || !strings.Contains(stderr, "usage: callmeter report") {
			t.Fatalf("callmeter %q = %d, want 2 with usage\nstderr:\n%s", args, code, stderr)
		}
	}
}

// TestCallmeterCLIFlagsMayFollowTheTopic: a flag after the topic is read, a
// bare -- ends flag parsing so a later flag-looking word is a second topic
// word and a usage error.
func TestCallmeterCLIFlagsMayFollowTheTopic(t *testing.T) {
	fixture := newLab(t)
	for index := range 6 {
		fixture.seedRead(t, fmt.Sprintf("toolu_%d", index), "sess-1", fmt.Sprintf("/work/f%d.md", index), fixture.seat)
	}
	code, stdout, stderr := fixture.run("report", "files", "--limit", "3")
	if code != 0 {
		t.Fatalf("report files --limit 3 = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if rows := strings.Count(stdout, "/work/f"); rows != 3 {
		t.Fatalf("report files --limit 3 printed %d file rows, want 3\nstdout:\n%s", rows, stdout)
	}
	code, stdout, stderr = fixture.run("report", "--limit", "2", "files")
	if code != 0 || strings.Count(stdout, "/work/f") != 2 {
		t.Fatalf("report --limit 2 files = %d, want 2 rows\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	code, _, stderr = fixture.run("report", "files", "--", "--limit", "3")
	if code != 2 || !strings.Contains(stderr, "want one topic") {
		t.Fatalf("report files -- --limit 3 = %d, want 2 for the extra words\nstderr:\n%s", code, stderr)
	}
}

// TestCallmeterCLINamesAChatFromItsTranscript: the --session title carries the
// chat name read from the transcript under the seat the store recorded.
func TestCallmeterCLINamesAChatFromItsTranscript(t *testing.T) {
	fixture := newLab(t)
	otherSeat := filepath.Join(filepath.Dir(fixture.userHome), "seat-two")
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", otherSeat)
	writeTranscript(t, otherSeat, "-work", "sess-1",
		`{"type":"ai-title","aiTitle":"generated name","sessionId":"sess-1"}`,
		`{"type":"custom-title","customTitle":"chosen name","sessionId":"sess-1"}`)
	code, stdout, stderr := fixture.run("report", "files", "--session", "sess-1")
	title := belowLooked(stdout)[0]
	if code != 0 || !strings.Contains(title, "session=sess-1 (chosen name)") || strings.Contains(stdout, "note:") {
		t.Fatalf("report files --session = %d, want the chat name in the title and no note\nstdout:\n%s\nstderr:\n%s",
			code, stdout, stderr)
	}
}

// TestCallmeterCLIUnreadableTranscriptShowsAQuestionMarkAndOneNote: a
// transcript that exists but cannot be read is a "?" chat and one note, never
// a quiet fallback to the session id.
func TestCallmeterCLIUnreadableTranscriptShowsAQuestionMarkAndOneNote(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	unreadable := filepath.Join(fixture.seat, "projects", "-work", "sess-1.jsonl")
	if err := os.MkdirAll(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := fixture.run("report", "files", "--session", "sess-1")
	title := belowLooked(stdout)[0]
	stderrLines := strings.Split(strings.TrimSpace(stderr), "\n")
	if code != 0 || !strings.Contains(title, "session=sess-1 (?)") ||
		strings.Count(stdout, "note: chat names could not be read for 1 sessions (first: unreadable)") != 1 ||
		strings.Contains(stdout, unreadable) || len(stderrLines) != 1 ||
		!strings.HasPrefix(stderrLines[0], "callmeter: chat name: session sess-1: ") ||
		!strings.Contains(stderrLines[0], unreadable) {
		t.Fatalf("report files --session = %d, want a ? chat and one note\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

// allTopics are the 24 report topics: the six ported, the eight of 5-b, the six
// over the transcript metrics, then cache, meter and weekly-limit.
var allTopics = []string{
	"files", "writes", "commands", "context", "sequences", "faults",
	"sessions", "prompts", "effort", "tokens", "agents", "outcomes", "coverage", "events",
	"compactions", "cost", "hooks", "turns", "resumes", "waiting", "cache", "meter", "recording", "weekly-limit",
}

// seedEverything records something every one of the new topics reports, and an
// unrecorded transcript under the user's own seat for coverage, all within the
// last hours of the real clock.
func (fixture lab) seedEverything(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	ts := time.Now().Add(-time.Hour).UnixMilli()
	call := callmeter.Call{
		ToolUseID: "toolu_2", SessionID: callmeter.Ptr("sess-1"), AgentID: callmeter.Ptr("a1"), AgentType: callmeter.Ptr("Explore"),
		PromptID: callmeter.Ptr("p1"), TS: callmeter.Ptr(ts), Tool: callmeter.Ptr("Bash"), Cwd: callmeter.Ptr("/work"),
		Effort: callmeter.Ptr("high"), PermissionMode: callmeter.Ptr("default"), Failed: callmeter.Ptr(false),
		CommitSHA: callmeter.Ptr("abc1234"), CommitBranch: callmeter.Ptr("main"), TestRunner: callmeter.Ptr("go test"),
		SeatDir: callmeter.Ptr(fixture.seat),
	}
	if err := store.UpsertCall(ctx, call, callmeter.Overwrite); err != nil {
		t.Fatalf("seed call: %v", err)
	}
	if err := store.UpsertRequest(ctx, callmeter.Request{
		RequestID: "q1", SessionID: callmeter.Ptr("sess-1"), PromptID: callmeter.Ptr("p1"), TS: callmeter.Ptr(ts),
		Model: callmeter.Ptr("opus"), InputTokens: callmeter.Ptr(int64(10)), CacheReadTokens: callmeter.Ptr(int64(90)),
		CacheCreationTokens: callmeter.Ptr(int64(0)), ContextTokens: callmeter.Ptr(int64(100)), OutputTokens: callmeter.Ptr(int64(5)),
	}, callmeter.Overwrite); err != nil {
		t.Fatalf("seed request: %v", err)
	}
	if err := store.Batch(ctx, func(tx *callmeter.Tx) error {
		for _, event := range []callmeter.Event{
			{EventID: "ev1", Event: callmeter.EventSessionStart, TS: ts, SessionID: callmeter.Ptr("sess-1"), Source: callmeter.Ptr("startup")},
			{EventID: "ev2", Event: callmeter.EventSubagentStart, TS: ts, SessionID: callmeter.Ptr("sess-1"),
				AgentID: callmeter.Ptr("a1"), AgentType: callmeter.Ptr("Explore")},
		} {
			if _, err := tx.InsertEvent(ctx, event); err != nil {
				return err
			}
		}
		if err := tx.RebuildAgentTurns(ctx, "a1"); err != nil {
			return err
		}
		if _, err := tx.InsertTurn(ctx, callmeter.Turn{
			EventID: "tu1", Event: "Stop", TS: ts, SessionID: callmeter.Ptr("sess-1"), Effort: callmeter.Ptr("high"),
		}); err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, callmeter.Session{SessionID: "sess-1", TS: ts, Cwd: callmeter.Ptr("/work")}); err != nil {
			return err
		}
		return tx.RefreshSession(ctx, "sess-1")
	}); err != nil {
		t.Fatalf("seed lifecycle rows: %v", err)
	}
	// rows of the transcript-metrics tables, by plain SQL: the topics read what is stored
	for _, statement := range []string{
		`INSERT INTO compactions (entry_id, session_id, ts, trigger, pre_tokens, post_tokens) VALUES ('cp1', 'sess-1', {ts}, 'auto', 9000, 1000)`,
		`INSERT INTO session_costs (session_id, ts, cost_usd) VALUES ('sess-1', {ts}, 1.5)`,
		`INSERT INTO stop_hooks (entry_id, session_id, ts, hook_count, hook_errors) VALUES ('sh1', 'sess-1', {ts}, 1, 0)`,
		`INSERT INTO stop_hook_runs (entry_id, seq, name, command_bytes, duration_ms) VALUES ('sh1', 0, 'lint.sh', 20, 250)`,
		`INSERT INTO turn_durations (entry_id, session_id, prompt_id, ts, duration_ms) VALUES ('td1', 'sess-1', 'p1', {ts}, 4000)`,
		`INSERT INTO events (event_id, event, ts, session_id, source, detail) VALUES ('rs1', 'SessionStart', {ts}, 'sess-1', 'resume', '{}')`,
		`INSERT INTO events (event_id, event, ts, session_id, detail) VALUES ('nt1', 'Notification', {ts}, 'sess-1', '{"notification_type":"idle_prompt"}')`,
		`INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid) VALUES ('mr1', {ts}, 'five_hour', 10, {ts} + 3600000, 'acct-1')`,
		`INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid) VALUES ('mr2', {ts}, 'seven_day', 10, {ts} + 3600000, 'acct-1')`,
	} {
		if _, err := store.DB().ExecContext(ctx, strings.ReplaceAll(statement, "{ts}", fmt.Sprint(ts))); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	writeTranscript(t, fixture.seat, "-work", "sess-unrecorded", `{"type":"user"}`)
}

// seedSession records a chat whose last hook ran now: what `looked at` needs.
func (fixture lab) seedSession(t *testing.T, session string) {
	t.Helper()
	store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().UnixMilli()
	_, err = store.DB().Exec("INSERT INTO sessions (session_id, first_ts, last_ts) VALUES (?1, ?2, ?2) ON CONFLICT DO NOTHING", session, now)
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatalf("seed session %s: %v", session, err)
	}
}

// belowLooked is a report's lines below what it says it looked at, when it says so.
func belowLooked(text string) []string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if strings.HasPrefix(lines[0], "looked at: ") {
		return lines[1:]
	}
	return lines
}

// jsonReport is the --json object of a report over a store that is there.
type jsonReport struct {
	Topic   string     `json:"topic"`
	Store   string     `json:"store"`
	Looked  string     `json:"looked_at"`
	Title   string     `json:"title"`
	Path    string     `json:"path"`
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
	Notes   []string   `json:"notes"`
}

func decodeReport(t *testing.T, stdout string) jsonReport {
	t.Helper()
	var got jsonReport
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, stdout)
	}
	return got
}

// squash is s with every run of whitespace one space.
func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// TestCallmeterCLIReportJSONOnEveryTopicMatchesTheText: --json parses with
// encoding/json, carries the topic and the title the text prints, and its
// columns are the text header.
func TestCallmeterCLIReportJSONOnEveryTopicMatchesTheText(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	for _, topic := range allTopics {
		code, text, stderr := fixture.run("report", topic)
		if code != 0 {
			t.Fatalf("report %s = %d\nstderr:\n%s", topic, code, stderr)
		}
		code, stdout, stderr := fixture.run("report", topic, "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("report %s --json = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
		got := decodeReport(t, stdout)
		lines := belowLooked(text)
		if got.Topic != topic || got.Store != "present" || got.Title != lines[0] || len(got.Columns) == 0 || got.Rows == nil || got.Notes == nil {
			t.Errorf("report %s --json = %+v, want the topic, store present, the text title %q, columns and arrays", topic, got, lines[0])
		}
		if len(got.Rows) == 0 {
			continue
		}
		if squash(strings.Join(got.Columns, " ")) != squash(lines[1]) {
			t.Errorf("report %s columns %q differ from the text header %q", topic, got.Columns, lines[1])
		}
		if len(got.Rows[0]) != len(got.Columns) {
			t.Errorf("report %s row %q has %d cells for %d columns", topic, got.Rows[0], len(got.Rows[0]), len(got.Columns))
		}
	}
}

// TestCallmeterCLIReportEveryNewTopicShowsItsSeededRows: the fifteen new topics
// each print the rows the seeded store holds.
func TestCallmeterCLIReportEveryNewTopicShowsItsSeededRows(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	fixture.exec(t, `INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts) VALUES (0, 'hook.Stop', 'done', 'stored', 1, 0, 0, 0, 1000, {now})`)
	for _, topic := range allTopics[6:] {
		code, stdout, stderr := fixture.run("report", topic, "--json")
		if code != 0 {
			t.Fatalf("report %s --json = %d\nstderr:\n%s", topic, code, stderr)
		}
		if got := decodeReport(t, stdout); len(got.Rows) == 0 {
			t.Errorf("report %s has no rows over the seeded store\n%s", topic, stdout)
		}
	}
}

func TestCallmeterCLIReportJSONWithoutStoreIsAbsentAndCreatesNothing(t *testing.T) {
	fixture := newLab(t)
	for _, topic := range allTopics {
		code, stdout, stderr := fixture.run("report", topic, "--json")
		if code != 1 || stderr != "" {
			t.Fatalf("report %s --json without a store = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
		got := decodeReport(t, stdout)
		if got.Topic != topic || got.Store != "absent" || got.Path != fixture.storePath || got.Title != "" ||
			got.Columns == nil || len(got.Columns) != 0 || got.Rows == nil || len(got.Rows) != 0 || got.Notes == nil || len(got.Notes) != 0 {
			t.Errorf("report %s --json without a store = %+v, want absent, the path and three empty arrays", topic, got)
		}
	}
	if _, err := os.Stat(fixture.storePath); !os.IsNotExist(err) {
		t.Fatalf("report created the store %s (stat err %v)", fixture.storePath, err)
	}
}

// TestCallmeterCLIReportWithoutStoreCountsMissedLines: with no store, the lines
// of missed.log and of every claim missed.log.ingest-* are lost events, named
// in one failure note grouped as the store's own note groups them, never
// "nothing happened"; exit 1, no store created, no file moved or changed.
// An ingested claim missed.log.done-* is not counted: its lines went into a
// store. The lines are derived from the wrapper's and the binary's own shapes.
func TestCallmeterCLIReportWithoutStoreCountsMissedLines(t *testing.T) {
	const session = "0b5e1c2a-7d4f-4e8b-9a61-3f2c8d9e0a17"
	for name, tc := range map[string]struct {
		files map[string]string // file name in the plugin log directory → content
		note  string
	}{
		"missed.log only": {
			files: map[string]string{
				"missed.log": "1700000000\tStop\tdownload failed\n" +
					"1700000001\tPreToolUse\tdownload failed\t" + session + "\n" +
					"1700000002\tPostToolUse\tstore unavailable: open\t" + session + "\n" +
					"not a missed line\n",
			},
			note: "4 events unrecorded: binary unavailable: 3, hook terminated before recording: 1",
		},
		"with a claim": {
			files: map[string]string{
				"missed.log": "1700000003\tStop\tlock wait timed out\n",
				"missed.log.ingest-4242": "1700000000\tSessionStart\tdownload failed\n" +
					"1700000001\tPostToolUse\tterminated by SIGTERM\t" + session + "\n" +
					"1700000002\tStop\tpanic\t" + session + "\n",
				"missed.log.done-40-4241": "1699999999\tStop\tdownload failed\n",
			},
			note: "4 events unrecorded: binary unavailable: 2, hook terminated before recording: 2",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLab(t)
			home := fixture.logs
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			for file, content := range tc.files {
				if err := os.WriteFile(filepath.Join(home, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			code, stdout, stderr := fixture.run("report", "files")
			want := "could not look: no store at " + fixture.storePath + "\nnote: " + tc.note + "\n"
			if code != 1 || stderr != "" || stdout != want {
				t.Errorf("report files without a store = %d, want 0\nstdout:\n%s\nwant:\n%s\nstderr:\n%s", code, stdout, want, stderr)
			}
			code, stdout, stderr = fixture.run("report", "files", "--json")
			if code != 1 || stderr != "" {
				t.Fatalf("report files --json without a store = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			got := decodeReport(t, stdout)
			if got.Store != "absent" || got.Path != fixture.storePath || len(got.Columns) != 0 || len(got.Rows) != 0 ||
				!slices.Equal(got.Notes, []string{tc.note}) {
				t.Errorf("report files --json without a store = %+v, want absent and the note %q", got, tc.note)
			}
			if _, err := os.Stat(fixture.storePath); !os.IsNotExist(err) {
				t.Errorf("report created the store %s (stat err %v)", fixture.storePath, err)
			}
			entries, err := os.ReadDir(home)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != len(tc.files) {
				t.Errorf("the plugin log directory holds %d entries after the report, want the %d staged", len(entries), len(tc.files))
			}
			for file, content := range tc.files {
				if data, err := os.ReadFile(filepath.Join(home, file)); err != nil || string(data) != content {
					t.Errorf("report changed %s (err %v)", file, err)
				}
			}
		})
	}
}

func TestCallmeterCLIReportEmptyWindowIsOneLineAndEmptyRows(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	fixture.seedSession(t, "sess-1")
	for topic, empty := range map[string]string{
		"prompts":     "callmeter: no prompts in window",
		"outcomes":    report.EmptyLine,
		"events":      "callmeter: no events in window",
		"agents":      "callmeter: no sub-agents in window",
		"tokens":      "callmeter: no requests in window",
		"compactions": "callmeter: no compactions in window",
		"cost":        "callmeter: no cost recorded in window",
		"hooks":       "callmeter: no Stop hook summaries in window",
		"turns":       "callmeter: no turn durations in window",
		"resumes":     "callmeter: no resumes in window",
		"waiting":     "callmeter: no waits in window",
	} {
		code, stdout, stderr := fixture.run("report", topic)
		lines := belowLooked(stdout)
		if code != 0 || len(lines) < 2 || lines[1] != empty {
			t.Errorf("report %s over an empty window = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
		code, stdout, stderr = fixture.run("report", topic, "--json")
		if got := decodeReport(t, stdout); code != 0 || got.Rows == nil || len(got.Rows) != 0 || !strings.Contains(stdout, `"rows":[]`) {
			t.Errorf("report %s --json over an empty window = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
	}
}

func TestCallmeterCLIUnknownTopicListsAllTwentyOne(t *testing.T) {
	fixture := newLab(t)
	code, stdout, stderr := fixture.run("report", "nope")
	if code != 2 || stdout != "" || !strings.HasPrefix(stderr, "callmeter report: want one topic") {
		t.Fatalf("report nope = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	usage, _, _ := strings.Cut(strings.TrimPrefix(stderr[strings.Index(stderr, "usage:"):], "usage: "), "\n")
	for _, topic := range allTopics {
		if !strings.Contains(usage, topic) {
			t.Errorf("usage first line %q lacks the topic %s", usage, topic)
		}
	}
	if !strings.Contains(stderr, "--json") {
		t.Errorf("usage lacks --json:\n%s", stderr)
	}
}

// TestCallmeterCLIFiltersNarrowEveryTopicOrSayTheyCannot: all five flags on
// every topic exit 0, print at most 3 rows, and name the filter a topic
// cannot apply.
func TestCallmeterCLIFiltersNarrowEveryTopicOrSayTheyCannot(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	cannot := map[string][]string{
		"faults":      {"--project does not apply to faults", "--agent-type does not apply to faults"},
		"sessions":    {"--agent-type does not apply to sessions"},
		"recording":   {"--project does not apply to recording", "--agent-type does not apply to recording"},
		"coverage":    {"--project does not apply to coverage", "--agent-type does not apply to coverage"},
		"compactions": {"--agent-type does not apply to compactions"},
		"cost":        {"--agent-type does not apply to cost"},
		"hooks":       {"--agent-type does not apply to hooks"},
		"turns":       {"--agent-type does not apply to turns"},
		"resumes":     {"--agent-type does not apply to resumes"},
		"waiting":     {"--agent-type does not apply to waiting"},
		"weekly-limit": {"--project does not apply to weekly-limit", "--agent-type does not apply to weekly-limit",
			"--session does not apply to weekly-limit"},
		"meter": {"--project does not apply to meter", "--agent-type does not apply to meter", "--session does not apply to meter"},
	}
	for _, topic := range allTopics {
		code, stdout, stderr := fixture.run("report", topic, "--since", "7d", "--project", "/work", "--session", "sess-1",
			"--agent-type", "Explore", "--limit", "3", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("report %s with every filter = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
		got := decodeReport(t, stdout)
		// faults prints its fixed stage rows beside the latest --limit faults;
		// weekly-limit limits the accounts, each several lines.
		if len(got.Rows) > 3 && topic != "faults" && topic != "recording" && topic != "weekly-limit" {
			t.Errorf("report %s --limit 3 printed %d rows", topic, len(got.Rows))
		}
		for _, note := range cannot[topic] {
			if !slices.Contains(got.Notes, note) {
				t.Errorf("report %s notes = %q, want %q", topic, got.Notes, note)
			}
		}
		if len(cannot[topic]) == 0 {
			for _, note := range got.Notes {
				if strings.Contains(note, "does not apply") {
					t.Errorf("report %s says %q, but applies every flag", topic, note)
				}
			}
		}
	}
	code, stdout, _ := fixture.run("report", "sessions", "--agent-type", "Explore")
	if code != 0 || !strings.Contains(stdout, "note: --agent-type does not apply to sessions\n") {
		t.Errorf("text report sessions --agent-type = %d, want the note line\n%s", code, stdout)
	}
}

// TestCallmeterCLIReportOlderRulesFailureKeepsTheTable: a stored privacy
// check that cannot be read costs only its note: the topic's table renders, the
// failure is a stderr line, exit 0.
func TestCallmeterCLIReportOlderRulesFailureKeepsTheTable(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	path := selfcheck.RedactPath(filepath.Dir(fixture.storePath))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("torn{"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := fixture.run("report", "files", "--json")
	want := "callmeter: read the last privacy check: selfcheck: decode " + path + ": "
	if code != 0 || !strings.HasPrefix(stderr, want) {
		t.Fatalf("report files = %d, want 0 and stderr starting %q\nstdout:\n%s\nstderr:\n%s", code, want, stdout, stderr)
	}
	got := decodeReport(t, stdout)
	if !slices.ContainsFunc(got.Rows, func(row []string) bool { return slices.Contains(row, "/work/one.md") }) {
		t.Errorf("rows = %q, want the seeded file", got.Rows)
	}
	if slices.ContainsFunc(got.Notes, func(note string) bool { return strings.Contains(note, "privacy check") }) {
		t.Errorf("notes = %q, want no note from the failed read", got.Notes)
	}
}

// TestCallmeterCLIReportWithoutStoreNamesAnUnreadableMissedLog: with no store
// and a missed.log that cannot be read, the no-store answer still prints,
// its note saying the lost events could not be counted, never "nothing
// recorded yet"; exit 0.
func TestCallmeterCLIReportWithoutStoreNamesAnUnreadableMissedLog(t *testing.T) {
	fixture := newLab(t)
	missed := paths.Missed(fixture.logs)
	// A directory where missed.log should be: there, and unreadable.
	if err := os.MkdirAll(missed, 0o700); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := fixture.run("report", "files")
	want := "could not look: no store at " + fixture.storePath + "\nnote: missed.log could not be read: events it holds are not counted\n"
	if code != 1 || stdout != want || !strings.HasPrefix(stderr, "callmeter: count missed.log: ") {
		t.Errorf("report files = %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s", code, stdout, want, stderr)
	}

	// One claim that cannot be read costs its own lines alone: the readable
	// claim's are still counted.
	if err := os.Remove(missed); err != nil {
		t.Fatal(err)
	}
	// A claim that is a link to a directory: listed as a claim, its read fails.
	if err := os.Symlink(t.TempDir(), missed+".ingest-1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missed+".ingest-2", []byte("1790000001\tStop\tbinary missing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = fixture.run("report", "files")
	want = "could not look: no store at " + fixture.storePath + "\nnote: 1 events unrecorded: binary unavailable: 1\n" +
		"note: missed.log could not be read: events it holds are not counted\n"
	if code != 1 || stdout != want || !strings.HasPrefix(stderr, "callmeter: count missed.log: ") {
		t.Errorf("report files beside one unreadable claim = %d\nstdout:\n%s\nwant:\n%s\nstderr:\n%s", code, stdout, want, stderr)
	}
}

// TestCallmeterCLIReportIngestsMissedLogBeforeEveryTopic: a missed.log present
// when a report runs is turned into faults first, so the note counts it on all
// topics, and the file is consumed.
func TestCallmeterCLIReportIngestsMissedLogBeforeEveryTopic(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	missed := paths.Missed(fixture.logs)
	now := time.Now().Unix()
	line := fmt.Sprintf("%d\tStop\tno binary\n%d\tunknown\tdownload failed\n", now, now)
	if err := os.MkdirAll(fixture.logs, 0o700); err != nil {
		t.Fatal(err)
	}
	for index, topic := range allTopics {
		if index > 0 {
			// the second run finds nothing to ingest: only the first run's two faults exist
			line = ""
		}
		if line != "" {
			if err := os.WriteFile(missed, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		code, stdout, stderr := fixture.run("report", topic, "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("report %s = %d\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
		if got := decodeReport(t, stdout); !slices.Contains(got.Notes, "2 events unrecorded: binary unavailable") {
			t.Errorf("report %s notes = %q, want the two missed events counted", topic, got.Notes)
		}
		if _, err := os.Stat(missed); !os.IsNotExist(err) {
			t.Errorf("report %s left missed.log behind (stat err %v)", topic, err)
		}
	}
}

// TestCallmeterCLIReportUpkeepFailureIsANote: a step a report runs before its
// topic (missed.log ingest, prune, quiet-session recovery, command parsing,
// pricing) that fails is a stderr line and one note saying what the numbers may
// lack; the topic still runs on the store as it stands, exit 0.
func TestCallmeterCLIReportUpkeepFailureIsANote(t *testing.T) {
	exec := func(t *testing.T, fixture lab, statements ...string) {
		t.Helper()
		store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer func() {
			if err := store.Close(); err != nil {
				t.Errorf("close store: %v", err)
			}
		}()
		for _, statement := range statements {
			if _, err := store.DB().Exec(statement); err != nil {
				t.Fatalf("seed %s: %v", statement, err)
			}
		}
	}
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	for _, c := range []struct {
		name, stderr, note string
		topic, cell        string // the topic, "files" when empty, and a cell of a row it prints
		setup              func(*testing.T, lab)
	}{
		{
			name: "missed.log ingest", stderr: "callmeter: ingest missed.log: ",
			note: "missed.log not ingested: unrecorded event counts may be low",
			setup: func(t *testing.T, fixture lab) {
				missed := paths.Missed(fixture.logs)
				if err := os.MkdirAll(fixture.logs, 0o700); err != nil {
					t.Fatal(err)
				}
				// A leftover claim that is a dangling link: listed for ingest, unreadable.
				if err := os.Symlink(filepath.Join(filepath.Dir(missed), "nowhere"), missed+".ingest-1"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "prune", stderr: "callmeter: ",
			note: "prune failed: rows past retention kept",
			setup: func(t *testing.T, fixture lab) {
				fixture.seedReadAt(t, "toolu_old", "sess-1", "/work/old.md", fixture.seat, time.Now().Add(-365*24*time.Hour))
				fixture.writeConfig(t, `{"retention_days": 30}`)
				// The archive the aged row moves to cannot be opened.
				if err := os.Mkdir(filepath.Join(filepath.Dir(fixture.storePath), callmeter.ArchiveFile), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "recovery", stderr: "callmeter: recover quiet sessions: ",
			note: "quiet sessions not recovered: calls and requests they left open stay as their hooks wrote them",
			setup: func(t *testing.T, fixture lab) {
				main := writeTranscript(t, fixture.seat, "-work", "sess-1", `{"type":"user"}`)
				meta := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-aunlinked.meta.json")
				if err := os.MkdirAll(filepath.Dir(meta), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(meta, []byte(`{"agentType":"Explore","toolUseId":"toolu_parent"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				// Recovery's fill of the agent's parent from its meta is refused.
				exec(t, fixture,
					"INSERT INTO sessions (session_id, transcript_path) VALUES ('sess-1', '"+main+"') ON CONFLICT (session_id) DO UPDATE SET transcript_path = excluded.transcript_path",
					"INSERT INTO agents (agent_id, session_id) VALUES ('aunlinked', 'sess-1')",
					"CREATE TRIGGER refuse_agents BEFORE UPDATE ON agents BEGIN SELECT RAISE(ABORT, 'test agents refused'); END")
			},
		},
		{
			name: "command parsing", stderr: "callmeter: parse commands: ",
			note: "commands not parsed: command, file and write counts may be low",
			setup: func(t *testing.T, fixture lab) {
				exec(t, fixture,
					`INSERT INTO calls (tool_use_id, session_id, ts, tool, input, cwd, failed) VALUES ('toolu_bash', 'sess-1', `+now+`, 'Bash', '{"command":"ls"}', '/work', 0)`,
					"CREATE TRIGGER refuse_parts BEFORE INSERT ON command_parts BEGIN SELECT RAISE(ABORT, 'test parts refused'); END")
			},
		},
		{
			// files prices nothing: it prints no request.
			name: "pricing", topic: "cost", cell: "sess-1", stderr: "callmeter: price requests: ",
			note: "prices not refreshed: requests priced since the last report show no cost",
			setup: func(t *testing.T, fixture lab) {
				exec(t, fixture,
					"INSERT INTO requests (request_id, session_id, ts, model, input_tokens, output_tokens, pending) VALUES ('msg_1', 'sess-1', "+now+", 'claude-opus-4-1', 10, 5, 0)",
					"CREATE TRIGGER refuse_price BEFORE UPDATE ON requests BEGIN SELECT RAISE(ABORT, 'test price refused'); END")
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := newLab(t)
			fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
			c.setup(t, fixture)
			topic, cell := cmp.Or(c.topic, "files"), cmp.Or(c.cell, "/work/one.md")
			code, stdout, stderr := fixture.run("report", topic, "--json")
			if code != 0 || !strings.HasPrefix(stderr, c.stderr) {
				t.Fatalf("report "+topic+" = %d, want 0 and stderr opening %q\nstdout:\n%s\nstderr:\n%s", code, c.stderr, stdout, stderr)
			}
			got := decodeReport(t, stdout)
			if !slices.ContainsFunc(got.Rows, func(row []string) bool { return slices.Contains(row, cell) }) {
				t.Errorf("rows = %q, want one of %s: the topic ran", got.Rows, cell)
			}
			if !slices.Contains(got.Notes, c.note) {
				t.Errorf("notes = %q, want %q", got.Notes, c.note)
			}
		})
	}
}

// TestCallmeterCLIReportWithLoggingOffNeedsNoMissedLog: with neither
// PLUGIN_LOG_DIR nor HOME, logging is off and no missed.log can exist; the
// report runs on the store and exits 0, or says it could not look and exits 1.
func TestCallmeterCLIReportWithLoggingOffNeedsNoMissedLog(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("store %v", seeded), func(t *testing.T) {
			fixture := newLab(t)
			if seeded {
				fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
			}
			fixture.getenv = mapEnv(map[string]string{paths.EnvHome: filepath.Dir(fixture.storePath)})
			code, stdout, stderr := fixture.run("report", "files")
			want := 0
			if !seeded {
				want = 1
			}
			if code != want || strings.Contains(stderr, "missed") {
				t.Fatalf("report files with logging off = %d, want %d and no missed.log failure\nstdout:\n%s\nstderr:\n%s", code, want, stdout, stderr)
			}
		})
	}
}

// seedQuiet records a session whose hooks stopped after one PreToolUse two
// hours ago, with a transcript holding lines, last written two hours ago too.
func (fixture lab) seedQuiet(t *testing.T, session, toolUseID, transcript string, lines ...string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	quiet := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(transcript, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	err = store.Batch(ctx, func(tx *callmeter.Tx) error {
		if err := tx.TouchSession(ctx, callmeter.Session{
			SessionID: session, TS: quiet.Add(-time.Minute).UnixMilli(), TranscriptPath: callmeter.Ptr(transcript),
		}); err != nil {
			return err
		}
		return tx.UpsertCall(ctx, callmeter.Call{
			ToolUseID: toolUseID, SessionID: callmeter.Ptr(session), TS: callmeter.Ptr(quiet.UnixMilli()),
			Tool: callmeter.Ptr("Bash"), Source: callmeter.Ptr(callmeter.SourceHook),
		}, callmeter.Overwrite)
	})
	if err != nil {
		t.Fatalf("seed quiet session: %v", err)
	}
}

// callRow reads the delivered size and request of one call from the store.
func (fixture lab) callRow(t *testing.T, toolUseID string) (delivered, request *string) {
	t.Helper()
	ctx := context.Background()
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	if err := store.DB().QueryRowContext(ctx,
		"SELECT CAST(bytes_delivered AS TEXT), request_id FROM calls WHERE tool_use_id = ?", toolUseID).Scan(&delivered, &request); err != nil {
		t.Fatalf("read call %s: %v", toolUseID, err)
	}
	return delivered, request
}

// TestCallmeterCLIReportSettlesAQuietSessionFromItsTranscript: a session whose
// hooks stopped an hour or more ago with a call in flight is settled by the
// report that reads the store, before the topic runs.
func TestCallmeterCLIReportSettlesAQuietSessionFromItsTranscript(t *testing.T) {
	fixture := newLab(t)
	transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-quiet.jsonl")
	at := time.Now().Add(-2 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	fixture.seedQuiet(t, "sess-quiet", "toolu_quiet", transcript,
		`{"type":"assistant","message":{"model":"claude-haiku-4-5-20251001","id":"msg_quiet","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_quiet","name":"Bash","input":{"command":"wc -l notes.md","description":"Count lines"}}],"usage":{"input_tokens":10,"cache_creation_input_tokens":10789,"cache_read_input_tokens":13689,"output_tokens":276}},"requestId":"req_demo_1","timestamp":"`+at+`","cwd":"/tmp/demo-proj","sessionId":"sess-quiet"}`,
		`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_quiet","type":"tool_result","content":"1\tnotes\n"}]},"timestamp":"`+at+`","cwd":"/tmp/demo-proj","sessionId":"sess-quiet"}`,
	)
	if delivered, _ := fixture.callRow(t, "toolu_quiet"); delivered != nil {
		t.Fatalf("seeded call bytes_delivered = %q, want NULL before the report", *delivered)
	}
	code, stdout, stderr := fixture.run("report", "sessions")
	if code != 0 || stderr != "" {
		t.Fatalf("report sessions = %d, want 0 and a quiet stderr\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	delivered, request := fixture.callRow(t, "toolu_quiet")
	if delivered == nil || *delivered != "8" || request == nil || *request != "msg_quiet" {
		t.Errorf("settled call = bytes_delivered %v request_id %v, want 8 and msg_quiet", delivered, request)
	}
}

// TestCallmeterCLIReportNamesAnUnreadableQuietTranscriptAndGoesOn: a transcript
// recovery cannot read is one stderr line naming the session and the path; the
// report still runs.
func TestCallmeterCLIReportNamesAnUnreadableQuietTranscriptAndGoesOn(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-bad.jsonl")
	fixture.seedQuiet(t, "sess-bad", "toolu_bad", transcript, `{"type":"user","message":{"content":[{"type":"tool_result" toolu_bad`)
	code, stdout, stderr := fixture.run("report", "files")
	want := "callmeter: recover quiet sessions: skipped: session sess-bad: " + transcript
	if code != 0 || !strings.Contains(stderr, want) || !strings.Contains(stdout, "/work/one.md") {
		t.Fatalf("report files = %d, want 0, the skip line %q and the table\nstdout:\n%s\nstderr:\n%s", code, want, stdout, stderr)
	}
}

// TestCallmeterCLIReportQuietAfterFromTheEnvironment: CALLMETER_QUIET_AFTER, a
// Go duration, replaces QuietAfter for one report run (the e2e's seam): a
// session quiet for two hours is left alone under 3h; a value that is not a
// non-negative duration is a usage error naming it, and the store is not read.
func TestCallmeterCLIReportQuietAfterFromTheEnvironment(t *testing.T) {
	transcriptLines := func(at string) []string {
		return []string{
			`{"type":"assistant","message":{"model":"claude-haiku-4-5-20251001","id":"msg_quiet","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_quiet","name":"Bash","input":{"command":"wc -l notes.md","description":"Count lines"}}],"usage":{"input_tokens":10,"cache_creation_input_tokens":10789,"cache_read_input_tokens":13689,"output_tokens":276}},"requestId":"req_demo_1","timestamp":"` + at + `","cwd":"/tmp/demo-proj","sessionId":"sess-quiet"}`,
			`{"type":"user","message":{"role":"user","content":[{"tool_use_id":"toolu_quiet","type":"tool_result","content":"1\tnotes\n"}]},"timestamp":"` + at + `","cwd":"/tmp/demo-proj","sessionId":"sess-quiet"}`,
		}
	}
	at := time.Now().Add(-2 * time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	withQuiet := func(fixture lab, value string) lab {
		base := fixture.getenv
		fixture.getenv = func(key string) string {
			if key == "CALLMETER_QUIET_AFTER" {
				return value
			}
			return base(key)
		}
		return fixture
	}
	t.Run("longer than the quiet", func(t *testing.T) {
		fixture := newLab(t)
		transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-quiet.jsonl")
		fixture.seedQuiet(t, "sess-quiet", "toolu_quiet", transcript, transcriptLines(at)...)
		code, stdout, stderr := withQuiet(fixture, "3h").run("report", "sessions")
		if code != 0 || stderr != "" {
			t.Fatalf("report sessions = %d, want 0 and a quiet stderr\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if delivered, _ := fixture.callRow(t, "toolu_quiet"); delivered != nil {
			t.Errorf("call bytes_delivered = %q, want NULL: two hours quiet is not 3h", *delivered)
		}
	})
	for _, value := range []string{"soon", "-1m"} {
		t.Run("invalid "+value, func(t *testing.T) {
			fixture := newLab(t)
			transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-quiet.jsonl")
			fixture.seedQuiet(t, "sess-quiet", "toolu_quiet", transcript, transcriptLines(at)...)
			code, stdout, stderr := withQuiet(fixture, value).run("report", "sessions")
			if code != 2 || stdout != "" || !strings.Contains(stderr, "CALLMETER_QUIET_AFTER") || !strings.Contains(stderr, value) {
				t.Fatalf("report sessions with CALLMETER_QUIET_AFTER=%s = %d, want 2 and a stderr naming it\nstdout:\n%s\nstderr:\n%s", value, code, stdout, stderr)
			}
			if delivered, _ := fixture.callRow(t, "toolu_quiet"); delivered != nil {
				t.Errorf("call bytes_delivered = %q, want NULL: a usage error reads nothing", *delivered)
			}
		})
	}
}

// seedStoredCall writes one call row of tool holding input and errText as
// stored, in the window, failed when errText is set.
func (fixture lab) seedStoredCall(t *testing.T, id, tool, input, errText string) {
	t.Helper()
	ctx := context.Background()
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	call := callmeter.Call{
		ToolUseID: id, SessionID: callmeter.Ptr("sess-old"), AgentID: callmeter.Ptr(""),
		TS: callmeter.Ptr(time.Now().UnixMilli()), Tool: callmeter.Ptr(tool), Cwd: callmeter.Ptr("/work"),
		Input: callmeter.Ptr(callmeter.Sanitized(input)), Failed: callmeter.Ptr(errText != ""), BytesDelivered: callmeter.Ptr(int64(10)),
		Source: callmeter.Ptr(callmeter.SourceHook), SeatDir: callmeter.Ptr(fixture.seat),
	}
	if errText != "" {
		call.Error = callmeter.Ptr(errText)
	}
	if err := store.UpsertCall(ctx, call, callmeter.Overwrite); err != nil {
		t.Fatalf("seed call %s: %v", id, err)
	}
	// Past the door, which would hold it to its rule.
	if _, err := store.DB().Exec("UPDATE calls SET error = NULLIF(?1, '') WHERE tool_use_id = ?2", errText, id); err != nil {
		t.Fatalf("seed the error of call %s: %v", id, err)
	}
}

// olderRulesNote is the note every topic prints when the last privacy check,
// just run, found n values.
func olderRulesNote(n int) string {
	return fmt.Sprintf("the last privacy check (N ago) found %d values that must not be stored or logged; "+
		"none is ever written, so an older version stored them, and `callmeter redact` removes them, or it is a callmeter bug to report", n)
}

// checkAge is the age in olderRulesNote, which the clock moves.
var checkAge = regexp.MustCompile(`privacy check \(\d+ s ago\)`)

// TestCallmeterCLIReportNotesCallsStoredUnderOlderPrivacyRules: a report says
// nothing of privacy before any check ran; after `redact --check` found calls
// stored before a privacy rule (a text description, a multi-line error, a kept field
// holding an object, a commit message, an MCP tool's labels, a url's query)
// every topic prints one note from that stored result, text and --json, never
// quoting; `callmeter redact` takes it away.
func TestCallmeterCLIReportNotesCallsStoredUnderOlderPrivacyRules(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_ok", "sess-1", "/work/one.md", fixture.seat)
	fixture.seedSession(t, "sess-1")
	secrets := []string{"LISTDESC", "STDERRLINE", "NESTEDSECRET", "COMMITMSG", "MAILTO", "TOKENQ", "FRAGQ"}
	fixture.seedStoredCall(t, "toolu_desc", "Bash", `{"command":"ls","description":"LISTDESC files"}`, "Exit code 1\nSTDERRLINE")
	fixture.seedStoredCall(t, "toolu_b4", "Read", `{"file_path":{"x":"NESTEDSECRET"}}`, "")
	fixture.seedStoredCall(t, "toolu_b5", "Bash", `{"command":"git commit -m \"COMMITMSG\""}`, "")
	fixture.seedStoredCall(t, "toolu_b7", "mcp__mail__send", `{"to":"MAILTO@example.com","type":"plain"}`, "")
	fixture.seedStoredCall(t, "toolu_url", "WebFetch", `{"url":"https://x.example/cb?t=TOKENQ#FRAGQ"}`, "")
	if _, stdout, _ := fixture.run("report", "files"); strings.Contains(stdout, "privacy check") {
		t.Errorf("report before any check notes privacy:\n%s", stdout)
	}
	check := func() {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Redact([]string{"redact", "--check"}, &out, &errs, fixture.getenv); code != 0 {
			t.Fatalf("redact --check = %d\n%s\n%s", code, out.String(), errs.String())
		}
	}
	check()
	want := olderRulesNote(6)
	for _, topic := range allTopics {
		code, stdout, stderr := fixture.run("report", topic)
		stdout = checkAge.ReplaceAllString(stdout, "privacy check (N ago)")
		if code != 0 || !strings.Contains(stdout, "note: "+want+"\n") || strings.Count(stdout, "privacy check") != 1 {
			t.Errorf("report %s = %d, want one note %q\nstdout:\n%s\nstderr:\n%s", topic, code, want, stdout, stderr)
		}
		code, stdout, _ = fixture.run("report", topic, "--json")
		stdout = checkAge.ReplaceAllString(stdout, "privacy check (N ago)")
		if got := decodeReport(t, stdout); code != 0 || !slices.Contains(got.Notes, want) {
			t.Errorf("report %s --json notes = %q, want %q", topic, got.Notes, want)
		}
	}
	var out, errs bytes.Buffer
	code := Redact([]string{"redact"}, &out, &errs, fixture.getenv)
	stdout, stderr := out.String(), errs.String()
	if code != 0 || !strings.Contains(stdout, "calls.input     5 ") || !strings.Contains(stdout, "calls.error     1 ") {
		t.Fatalf("redact = %d, want 5 inputs and 1 error rewritten\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, topic := range allTopics {
		if _, stdout, _ := fixture.run("report", topic); strings.Contains(stdout, "privacy check") {
			t.Errorf("report %s after redact still notes older rows:\n%s", topic, stdout)
		}
	}
	ctx := context.Background()
	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	inputs := map[string]string{}
	rows, err := store.DB().QueryContext(ctx, `SELECT tool_use_id, COALESCE(input, '') || '|' || COALESCE(error, '') FROM calls`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, stored string
		if err := rows.Scan(&id, &stored); err != nil {
			t.Fatal(err)
		}
		inputs[id] = stored
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	wantStored := map[string]string{
		"toolu_desc": `{"command":"ls","description_bytes":14}|Exit code 1`,
		"toolu_b4":   `{"file_path_bytes":20}|`,
		"toolu_b5":   `{"command":"git commit -m '[cut]'","operand_bytes":11}|`,
		"toolu_b7":   `{"to_bytes":18,"type_bytes":5}|`,
		"toolu_url":  `{"url":"https://x.example/cb"}|`,
	}
	for id, w := range wantStored {
		if inputs[id] != w {
			t.Errorf("call %s after redact = %q, want %q", id, inputs[id], w)
		}
	}
	for id, stored := range inputs {
		for _, secret := range secrets {
			if strings.Contains(stored, secret) {
				t.Errorf("call %s still holds %s after redact", id, secret)
			}
		}
	}

	// Inputs redact cannot read keep their stored text, each named by its id.
	fixture.seedStoredCall(t, "toolu_torn1", "Bash", `{"command":"cat <<EOF TORNONE`, "")
	fixture.seedStoredCall(t, "toolu_torn2", "Bash", `{"command":"cat <<EOF TORNTWO`, "")
	out.Reset()
	errs.Reset()
	code = Redact([]string{"redact"}, &out, &errs, fixture.getenv)
	lines := strings.Split(regexp.MustCompile(`held: \d+ ms`).ReplaceAllString(out.String(), "held: N ms"), "\n")
	for _, want := range []string{
		"calls.input     0 rows rewritten",
		"calls.input     2 rows could not be read and keep their stored text: toolu_torn1, toolu_torn2",
		"longest write lock held: N ms",
	} {
		if code != 0 || !slices.Contains(lines, want) {
			t.Errorf("second redact = %d, want 0 and the line %q\nstdout:\n%s\nstderr:\n%s", code, want, out.String(), errs.String())
		}
	}
}

// TestCallmeterCLIReportNoOlderRulesNoteOverConformingCalls: calls stored as
// the sanitizers write them now (a sized description, a cut heredoc and commit
// message, an MCP tool's sizes, a cut url, each error form) print no note.
func TestCallmeterCLIReportNoOlderRulesNoteOverConformingCalls(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_ok", "sess-1", "/work/one.md", fixture.seat)
	raw := []struct{ id, tool, input, errText string }{
		{"toolu_a", "Bash", `{"command":"ls","description":"list files"}`, "Exit code 2\nstderr text"},
		{"toolu_b", "Bash", "{\"command\":\"cat <<EOF > f\\nbody\\nEOF\\ngit commit -m msg\"}", "free error text"},
		{"toolu_c", "mcp__mail__send", `{"to":"x@example.com","count":3}`, callmeter.OutcomeRefused},
		{"toolu_d", "WebFetch", `{"url":"https://x.example/cb?t=q"}`, callmeter.OutcomeDeniedByPermission},
		{"toolu_e", "Read", `{"file_path":["a","b"]}`, callmeter.ErrorNotStored},
	}
	for _, c := range raw {
		input, err := callmeter.SanitizeInput(c.tool, json.RawMessage(c.input))
		if err != nil {
			t.Fatalf("SanitizeInput %s: %v", c.id, err)
		}
		fixture.seedStoredCall(t, c.id, c.tool, string(input), callmeter.SanitizeError(c.errText))
	}
	fixture.seedSession(t, "sess-old")
	var out, errs bytes.Buffer
	if code := Redact([]string{"redact", "--check"}, &out, &errs, fixture.getenv); code != 0 {
		t.Fatalf("redact --check = %d\n%s\n%s", code, out.String(), errs.String())
	}
	for _, topic := range allTopics {
		code, stdout, stderr := fixture.run("report", topic)
		if code != 0 || strings.Contains(stdout, "privacy check") {
			t.Errorf("report %s over conforming calls = %d, want no older-rules note\nstdout:\n%s\nstderr:\n%s", topic, code, stdout, stderr)
		}
	}
}

func TestCallmeterCLIReportNotesAnUnreadableQuietTranscript(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		directory   bool
	}{
		{"permission", "permission denied", false},
		{"other-error", "unreadable", true},
	} {
		for _, asJSON := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/json=%t", tc.name, asJSON), func(t *testing.T) {
				fixture := newLab(t)
				transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-unreadable.jsonl")
				fixture.seedQuiet(t, "sess-unreadable", "toolu_unreadable", transcript)
				// This quiet session has no call in flight: recovery reads its requests once.
				store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
				if err != nil {
					t.Fatal(err)
				}
				_, deleteErr := store.DB().Exec("DELETE FROM calls WHERE tool_use_id = ?", "toolu_unreadable")
				if err := errors.Join(deleteErr, store.Close()); err != nil {
					t.Fatal(err)
				}
				if tc.directory {
					if err := os.Remove(transcript); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(transcript, 0o700); err != nil {
						t.Fatal(err)
					}
					quiet := time.Now().Add(-2 * time.Hour)
					if err := os.Chtimes(transcript, quiet, quiet); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Chmod(transcript, 0o000); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(transcript, 0o600) })
				}
				want := "1 transcripts could not be read by recovery (first: " + tc.label + ")"
				args := []string{"report", "sessions"}
				if asJSON {
					args = append(args, "--json")
				}
				code, stdout, stderr := fixture.run(args...)
				if code != 0 || !strings.Contains(stderr, "callmeter: recover quiet sessions: skipped: session sess-unreadable: "+transcript) {
					t.Fatalf("report failed or lost the stderr skip line: code %d", code)
				}
				if asJSON {
					if !slices.Contains(decodeReport(t, stdout).Notes, want) {
						t.Errorf("JSON lacks recovery note %q", want)
					}
				} else if !strings.Contains(stdout, "\nnote: "+want+"\n") {
					t.Errorf("text lacks recovery note %q", want)
				}
			})
		}
	}
}

// A quiet session with a call in flight has its one transcript read for its
// requests and again for the call's result: both reads fail, and the note
// still counts one transcript.
func TestCallmeterCLIReportCountsAnUnreadableTranscriptOnce(t *testing.T) {
	fixture := newLab(t)
	transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-unreadable.jsonl")
	fixture.seedQuiet(t, "sess-unreadable", "toolu_unreadable", transcript)
	if err := os.Chmod(transcript, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(transcript, 0o600) })
	code, stdout, stderr := fixture.run("report", "sessions")
	if code != 0 || strings.Count(stderr, "callmeter: recover quiet sessions: skipped: session sess-unreadable: "+transcript) < 2 {
		t.Fatalf("report = %d, want 0 and the transcript skipped by more than one read", code)
	}
	if want := "\nnote: 1 transcripts could not be read by recovery (first: permission denied)\n"; !strings.Contains(stdout, want) {
		t.Errorf("stdout lacks %q", want)
	}
}

func TestRecoveryNotesUseOnlySafeLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		skipped []error
		want    []string
	}{
		{"none", nil, nil},
		{"permission", []error{fmt.Errorf("session demo: /tmp/demo-home/transcript.jsonl: %w", fs.ErrPermission)}, []string{"1 transcripts could not be read by recovery (first: permission denied)"}},
		{"missing", []error{fmt.Errorf("session demo: /tmp/demo-home/transcript.jsonl: %w", fs.ErrNotExist)}, []string{"1 transcripts could not be read by recovery (first: not found)"}},
		{"other-first", []error{fmt.Errorf("session demo: /tmp/demo-home/transcript.jsonl: %w", fs.ErrInvalid), fs.ErrPermission}, []string{"2 transcripts could not be read by recovery (first: unreadable)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoveryNotes(tc.skipped); !slices.Equal(got, tc.want) {
				t.Errorf("notes = %q, want %q", got, tc.want)
			}
		})
	}
}

// ledgerLab is a lab whose environment names a cost ledger directory holding
// one session's file of three side calls (invented ids), written an hour ago.
func ledgerLab(t *testing.T) (fixture lab, session string) {
	t.Helper()
	fixture = newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat) // the store the hooks would have made
	fixture.seedSession(t, "sess-1")
	dir := filepath.Join(filepath.Dir(fixture.userHome), "cost-ledger")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	session = "00000000-0000-4000-8000-0000000000a1"
	at := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	line := func(n int, agent, source string, cost int) string {
		return fmt.Sprintf(`{"request_id":"req_011CFixture%08d","ts":%q,"session_id":%q,"agent_id":%q,"parent_agent_id":"","query_source":%q,`+
			`"model":"claude-haiku-5-5","input_tokens":1000,"output_tokens":100,"cache_read_tokens":0,"cache_creation_tokens":0,`+
			`"cost_usd_micros":%d,"speed":"normal","effort":"","join":"log+span"}`, n, at, session, agent, source, cost)
	}
	lines := []string{line(1, "", "web_search_tool", 75000), line(2, "a0000000000000001", "agent_summary", 900), line(3, "", "prompt_suggestion", 20000)}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.getenv = mapEnv(map[string]string{paths.EnvHome: filepath.Dir(fixture.storePath), "HOME": fixture.userHome, paths.EnvCostLedgerDir: dir})
	return fixture, session
}

// TestCallmeterCLIReportCostIngestsTheLedgerInEveryView: the report brings the
// cost ledger's side calls into the store before the topic runs, so the chat,
// agent and call views all count them, the second run changes nothing, and the
// notes name the ledger read.
func TestCallmeterCLIReportCostIngestsTheLedgerInEveryView(t *testing.T) {
	fixture, session := ledgerLab(t)
	for run := 1; run <= 2; run++ {
		code, stdout, stderr := fixture.run("report", "cost", "--session", session)
		if code != 0 || stderr != "" {
			t.Fatalf("run %d: report cost = %d\nstdout:\n%s\nstderr:\n%s", run, code, stdout, stderr)
		}
		for _, want := range []string{"0.10", "note: cost ledger ", ": 3 calls in the window, 0 held by a transcript, 3 side calls"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("run %d: report cost lacks %q:\n%s", run, want, stdout)
			}
		}
	}
	code, stdout, stderr := fixture.run("report", "cost", "--view", "agent", "--session", session)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "main") || !strings.Contains(stdout, "a0000000000000001") || !strings.Contains(stdout, "0.10") {
		t.Errorf("agent view = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	code, stdout, stderr = fixture.run("report", "cost", "--view", "call", "--session", session, "--json")
	got := decodeReport(t, stdout)
	if code != 0 || stderr != "" || len(got.Rows) != 3 || got.Rows[0][3] != "web_search_tool" || got.Rows[0][9] != "0.0750" {
		t.Errorf("call view = %d rows %v\nstdout:\n%s\nstderr:\n%s", code, got.Rows, stdout, stderr)
	}
	code, stdout, _ = fixture.run("report", "tokens", "--view", "agent")
	if code != 0 || !strings.Contains(stdout, "note: --view does not apply to tokens") {
		t.Errorf("report tokens --view agent = %d, want a note that --view does not apply\n%s", code, stdout)
	}
}

// TestCallmeterCLIReportReadsTheLedgerOnlyForATopicThatPrintsRequests: a topic
// of requestlessTopics leaves the ledger unread, and prints the same once
// another topic has read it; every other topic reads it.
func TestCallmeterCLIReportReadsTheLedgerOnlyForATopicThatPrintsRequests(t *testing.T) {
	sideCalls := func(t *testing.T, fixture lab) (n int) {
		t.Helper()
		store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
		if err != nil {
			t.Fatal(err)
		}
		err = store.DB().QueryRow("SELECT COUNT(*) FROM requests WHERE source = 'ledger'").Scan(&n)
		if err := errors.Join(err, store.Close()); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for topic := range topics {
		t.Run(topic, func(t *testing.T) {
			fixture, session := ledgerLab(t)
			fixture.seedSession(t, session)
			table := func() string {
				_, stdout, _ := fixture.run("report", topic)
				_, table, _ := strings.Cut(stdout, "\n")
				return table
			}
			before := table()
			if !slices.Contains(requestlessTopics, topic) {
				if n := sideCalls(t, fixture); n != 3 {
					t.Errorf("side calls = %d, want the ledger's 3 read", n)
				}
				return
			}
			if n := sideCalls(t, fixture); n != 0 {
				t.Errorf("side calls = %d, want the ledger unread", n)
			}
			fixture.run("report", "cost")
			if n := sideCalls(t, fixture); n != 3 {
				t.Fatalf("side calls = %d after report cost, want 3", n)
			}
			if after := table(); before == "" || after != before {
				t.Errorf("the table changed once the ledger was read:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// TestCallmeterCLIReportNamesTheLedgerItHadNoTimeToRead: a report past its time
// names what is left of the ledger in its first line and in a note, the next
// one goes on from there, and backfill reads all the rest.
func TestCallmeterCLIReportNamesTheLedgerItHadNoTimeToRead(t *testing.T) {
	saved := ledgerBudget
	t.Cleanup(func() { ledgerBudget = saved })
	ledgerBudget = time.Nanosecond
	fixture, session := ledgerLab(t)
	dir := fixture.getenv(paths.EnvCostLedgerDir)
	text, err := os.ReadFile(filepath.Join(dir, session+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// The file read last, by backfill, also holds a call older than the retention.
	fixture.writeConfig(t, `{"retention_days": 30}`)
	first, _, _ := strings.Cut(string(text), "\n")
	old := regexp.MustCompile(`"ts":"\d{4}`).ReplaceAllString(strings.Replace(first, "Fixture0", "Fixture9", 1), `"ts":"2001`)
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(string(text)+old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldest := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, session+".jsonl"), oldest, oldest); err != nil {
		t.Fatal(err)
	}
	for _, digit := range []string{"2", "3", "4"} {
		other := strings.TrimSuffix(session, "1") + digit
		lines := strings.NewReplacer(session, other, "Fixture0", "Fixture"+digit).Replace(string(text))
		if err := os.WriteFile(filepath.Join(dir, other+".jsonl"), []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	look := func(left string, calls int) {
		t.Helper()
		code, stdout, stderr := fixture.run("report", "cost", "--json")
		got := decodeReport(t, stdout)
		if _, tail, found := strings.Cut(got.Looked, "; cost ledger: "); code != 0 || found != (left != "") || found && "; cost ledger: "+tail != left {
			t.Errorf("report cost = %d, first line %q, want it to end %q\n%s", code, got.Looked, left, stderr)
		}
		if noted := slices.Contains(got.Notes, noteLedgerStopped); noted != (left != "") {
			t.Errorf("notes = %q, want the stopped ledger named: %t", got.Notes, left != "")
		}
		if want := fmt.Sprintf("cost ledger %s: %d calls in the window, 0 held by a transcript, %d side calls", dir, calls, calls); !slices.Contains(got.Notes, want) {
			t.Errorf("notes = %q, want %q", got.Notes, want)
		}
	}
	look("; cost ledger: 3 files not read yet", 3)
	look("; cost ledger: 2 files not read yet", 6)
	for run, want := range []string{`{"kind":"ledger","done":1,"left":1,"could_not":0}]`, `{"kind":"ledger","done":1,"left":0,"could_not":0}]`, `{"kind":"ledger","done":0,"left":0,"could_not":0}]`} {
		var stdout, stderr bytes.Buffer
		if code := Backfill([]string{"backfill", "--json", "--limit", "1"}, &stdout, &stderr, fixture.getenv); code != 0 || !strings.Contains(stdout.String(), want) {
			t.Fatalf("backfill run %d = %d, want %s\n%s\n%s", run+1, code, want, stdout.String(), stderr.String())
		}
	}
	store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	var older, stored int
	err = store.DB().QueryRow("SELECT COALESCE(SUM(ts < ?), 0), COUNT(*) FROM requests WHERE source = 'ledger'",
		time.Now().Add(-30*24*time.Hour).UnixMilli()).Scan(&older, &stored)
	if err = errors.Join(err, store.Close()); err != nil || older != 0 || stored != 12 {
		t.Errorf("backfill stored %d side calls, %d older than the retention, %v; want 12, none older", stored, older, err)
	}
	look("", 12)
}

// TestCallmeterCLIReportCostWithoutALedgerSaysSideCallsAreNotCounted: no ledger
// directory set is nothing to read, never an error and never a smaller number
// passed off as complete.
func TestCallmeterCLIReportCostWithoutALedgerSaysSideCallsAreNotCounted(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	code, stdout, stderr := fixture.run("report", "cost")
	if code != 0 || stderr != "" {
		t.Fatalf("report cost = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "note: Claude Code's side calls are not counted: no cost ledger is set; CALLMETER_COST_LEDGER_DIR names its directory") {
		t.Errorf("report cost lacks the side-calls-not-counted note naming the ledger variable:\n%s", stdout)
	}
}

// TestCallmeterCLIReportCostNamesALedgerItCannotRead: a ledger path that is not
// a directory is a stderr line and a note on the cost report, never "no
// ledger"; the other reports still run.
func TestCallmeterCLIReportCostNamesALedgerItCannotRead(t *testing.T) {
	fixture := newLab(t)
	fixture.seedEverything(t)
	file := filepath.Join(fixture.userHome, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.getenv = mapEnv(map[string]string{paths.EnvHome: filepath.Dir(fixture.storePath), "HOME": fixture.userHome, paths.EnvCostLedgerDir: file})
	code, stdout, stderr := fixture.run("report", "cost")
	if code != 0 || !strings.Contains(stderr, "cost ledger") || !strings.Contains(stdout, "note: Claude Code's side calls are not counted: the cost ledger could not be read") {
		t.Errorf("report cost = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if code, _, _ := fixture.run("report", "tokens"); code != 0 {
		t.Errorf("report tokens = %d with an unreadable ledger, want 0", code)
	}
}

func TestCallmeterCLIReportCostRejectsAnUnknownView(t *testing.T) {
	fixture := newLab(t)
	code, stdout, stderr := fixture.run("report", "cost", "--view", "nope")
	if code != 2 || stdout != "" || !strings.Contains(stderr, `--view "nope" is none of chat, agent, call`) {
		t.Errorf("report cost --view nope = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

func TestCallmeterCLIClassifyLabelsCallsInOrder(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		`{"id":"a","tool":"Bash","command":"go test ./... > /tmp/red.log 2>&1","cwd":"/tmp"}`,
		`{nope`,
		``,
		`{"id":"b","tool":"Bash","command":"python3 - <<'EOF'\np = 'x.go'\nopen(p, 'w').write('y')\nEOF","cwd":"/tmp"}`,
		`{"id":"c","tool":"Edit"}`,
		`{"tool":"Read"}`,
		`{"id":"d","tool":"Bash","command":"git commit -m x"}`,
	}, "\n")
	var stdout, stderr bytes.Buffer
	code := Classify([]string{"classify"}, strings.NewReader(in), &stdout, &stderr, func(string) string { return "" })
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	// An unreadable line costs only itself: it keeps its place, its status naming it.
	want := `{"id":"a","class":"test","classes":["test","capture"],"status":"ok"}
{"id":"","class":"","classes":null,"status":"unreadable input line 2: not a JSON object"}
{"id":"b","class":"edit","classes":["edit"],"status":"ok"}
{"id":"c","class":"edit","classes":["edit"],"status":"ok"}
{"id":"","class":"","classes":null,"status":"unreadable input line 6: no id"}
{"id":"d","class":"git","classes":["git"],"status":"ok"}
`
	if stdout.String() != want {
		t.Errorf("stdout =\n%s\nwant\n%s", stdout.String(), want)
	}
}

func TestCallmeterCLIClassifyRefusesBadInput(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"duplicate ids": `{"id":"a","tool":"Read"}` + "\n" + `{"id":"a","tool":"Edit"}`,
	} {
		var stdout, stderr bytes.Buffer
		code := Classify([]string{"classify"}, strings.NewReader(in), &stdout, &stderr, func(string) string { return "" })
		if code != 1 || stderr.Len() == 0 || stdout.Len() != 0 {
			t.Errorf("%s: exit %d stdout %q stderr %q, want exit 1, a message, no output", name, code, stdout.String(), stderr.String())
		}
	}
	var stderr bytes.Buffer
	if code := Classify([]string{"classify", "x"}, strings.NewReader(""), io.Discard, &stderr, func(string) string { return "" }); code != 2 {
		t.Errorf("extra arg: exit %d, want 2", code)
	}
}

func TestCallmeterCLIClassifyLoadsARulesFile(t *testing.T) {
	t.Parallel()
	rules := filepath.Join(t.TempDir(), "rules.json")
	body := `{"tools": {"mcp__x__start": "spawn"}, "wrappers": [{"program": "box", "after": ["run"]}], "tests": [{"program": "mytool", "args": ["verify"]}]}`
	if err := os.WriteFile(rules, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	in := strings.Join([]string{
		`{"id":"a","tool":"Bash","command":"mytool verify","cwd":"/tmp"}`,
		`{"id":"b","tool":"Bash","command":"box run 'grep -rn x .'","cwd":"/tmp"}`,
		`{"id":"c","tool":"mcp__x__start"}`,
	}, "\n")
	want := `{"id":"a","class":"test","classes":["test"],"status":"ok"}
{"id":"b","class":"search","classes":["search"],"status":"ok"}
{"id":"c","class":"spawn","classes":["spawn"],"status":"ok"}
`
	for _, args := range [][]string{{"classify", "--rules", rules}, {"classify", "--rules=" + rules}} {
		var stdout, stderr bytes.Buffer
		code := Classify(args, strings.NewReader(in), &stdout, &stderr, func(string) string { return "" })
		if code != 0 || stdout.String() != want || stderr.Len() != 0 {
			t.Errorf("%v = %d, stdout %q, stderr %q; want 0 and %q", args, code, stdout.String(), stderr.String(), want)
		}
	}
	// without the file the same calls are labelled by the neutral defaults
	var stdout bytes.Buffer
	if code := Classify([]string{"classify"}, strings.NewReader(in), &stdout, io.Discard, func(string) string { return "" }); code != 0 ||
		strings.Contains(stdout.String(), `"class":"test"`) || strings.Contains(stdout.String(), `"class":"spawn"`) {
		t.Errorf("neutral run = %d, stdout %q; want no test and no spawn", code, stdout.String())
	}
}

func TestCallmeterCLIClassifyRefusesABadRulesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct{ name, path, cause string }{
		{"unreadable", filepath.Join(dir, "absent.json"), "no such file"},
		{"malformed", write("malformed.json", `{"tools":`), "unexpected EOF"},
		{"unknown class", write("class.json", `{"tools": {"mcp__x__go": "edits"}}`), `unknown class "edits"`},
		{"unknown field", write("field.json", `{"wrapper": []}`), `unknown field "wrapper"`},
	} {
		var stdout, stderr bytes.Buffer
		code := Classify([]string{"classify", "--rules", tc.path}, strings.NewReader(`{"id":"a","tool":"Read"}`), &stdout, &stderr, func(string) string { return "" })
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.path) || !strings.Contains(stderr.String(), tc.cause) {
			t.Errorf("%s: exit %d stdout %q stderr %q; want exit 1, no output, the path and %q", tc.name, code, stdout.String(), stderr.String(), tc.cause)
		}
	}
	for _, args := range [][]string{{"classify", "--rules"}, {"classify", "--rules="}, {"classify", "--rules", "a", "--rules", "b"}, {"classify", "--rule", "a"}} {
		var stderr bytes.Buffer
		if code := Classify(args, strings.NewReader(""), io.Discard, &stderr, func(string) string { return "" }); code != 2 || !strings.Contains(stderr.String(), "usage: callmeter classify") {
			t.Errorf("%v: exit %d stderr %q, want 2 and the usage", args, code, stderr.String())
		}
	}
}

func TestCallmeterCLIPluginLogsSkippedRecovery(t *testing.T) {
	fixture := newLab(t)
	dir := t.TempDir()
	oldEnv := fixture.getenv
	fixture.getenv = func(key string) string {
		if key == "PLUGIN_LOG_DIR" {
			return dir
		}
		return oldEnv(key)
	}
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	transcript := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-bad.jsonl")
	fixture.seedQuiet(t, "sess-bad", "toolu_bad", transcript, `{"type":"user","message":{"content":[{"type":"tool_result" toolu_bad`)
	code, _, stderr := fixture.run("report", "files")
	if code != 0 || !strings.Contains(stderr, "recover quiet sessions: skipped:") {
		t.Fatalf("report=%d, stderr=%q", code, stderr)
	}
	// Undecodable lines cost those lines alone: Claude Code's file, the rest
	// kept, so an info row, never a warning.
	if raw, err := os.ReadFile(filepath.Join(dir, "callmeter", "warnings.jsonl")); err == nil {
		t.Fatalf("warnings.jsonl = %s, want no row for skipped lines", raw)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "callmeter", "info.jsonl"))
	if err != nil {
		t.Fatalf("recovery row missing: %v", err)
	}
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["event"] == "recover-skipped" {
			found = true
			if row["level"] != "info" || row["msg"] != "recovery skipped lines of a quiet session's transcript and kept the rest" || row["where"] != "internal/callmeter/command/command.go#reportAction" {
				t.Fatalf("wrong recovery row: %v", row)
			}
			detail, _ := row["detail"].(map[string]any)
			if row["session"] != "sess-bad" || detail["stage"] == "" || detail["stage"] == nil || detail["reason"] != "malformed" {
				t.Fatalf("recovery row says no session, stage or reason: %v", row)
			}
			if strings.Contains(string(raw), transcript) {
				t.Fatalf("recovery row quotes the transcript path: %s", raw)
			}
		}
	}
	if !found {
		t.Fatalf("no recover-skipped row: %s", raw)
	}
}

// TestSkippedDetailNamesOnlyAStageAndAReason: a skipped transcript read is
// logged with the stage that skipped it and a reason from a fixed vocabulary,
// never the path or the error text, which may quote transcript content.
func TestSkippedDetailNamesOnlyAStageAndAReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		err   error
		want  pluginlog.Fields
		level string
	}{
		{"absent", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: "find tool results", Err: fmt.Errorf("open: %w", fs.ErrNotExist)}, pluginlog.Fields{"stage": "find tool results", "reason": "not found"}, "info"},
		{"denied", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: "stat transcript", Err: fmt.Errorf("stat: %w", fs.ErrPermission)}, pluginlog.Fields{"stage": "stat transcript", "reason": "permission denied"}, "warning"},
		{"malformed", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: "find requests", Err: fmt.Errorf("decode: %w", &json.SyntaxError{})}, pluginlog.Fields{"stage": "find requests", "reason": "malformed"}, "warning"},
		{"lines skipped", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: "read transcript", Err: &callmeter.BadLines{Count: 2, First: &json.SyntaxError{}}}, pluginlog.Fields{"stage": "read transcript", "reason": "malformed"}, "info"},
		{"refused input", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: callmeter.StageSanitizeInput, Err: fmt.Errorf("sanitize: %w", &json.SyntaxError{})}, pluginlog.Fields{"stage": callmeter.StageSanitizeInput, "reason": "refused"}, "warning"},
		{"other", &callmeter.SkippedRead{Session: "s", Path: "/x/secret.jsonl", Stage: "read turn end", Err: errors.New("secret prompt text")}, pluginlog.Fields{"stage": "read turn end", "reason": "unreadable"}, "warning"},
		{"not a read", errors.New("secret prompt text"), pluginlog.Fields{"reason": "unreadable"}, "warning"},
	} {
		got := skippedDetail(tc.err)
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: skippedDetail = %v, want %v", tc.name, got, tc.want)
		}
		if row := skippedRow(tc.err); row.Level != tc.level {
			t.Errorf("%s: skippedRow level = %q, want %q", tc.name, row.Level, tc.level)
		}
	}
}

func TestCallmeterCLIPluginLogLevels(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		args                             []string
		input, file, event, level, where string
		code                             int
	}{
		{"usage", []string{"report", "not-a-topic"}, "", "info.jsonl", "usage-refused", "info", "internal/callmeter/command/command.go#reportAction", 2},
		{"input", []string{"classify"}, "not json", "warnings.jsonl", "payload-unparsable", "warning", "internal/callmeter/command/classify.go#Classify", 0},
		{"redact", []string{"redact", "extra"}, "", "info.jsonl", "usage-refused", "info", "internal/callmeter/command/redact.go#Redact", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			env := mapEnv(map[string]string{"PLUGIN_LOG_DIR": dir, "CALLMETER_HOME": filepath.Join(dir, "state")})
			var out, stderr bytes.Buffer
			code := 0
			switch tc.args[0] {
			case "classify":
				code = Classify(tc.args, strings.NewReader(tc.input), &out, &stderr, env)
			case "redact":
				code = Redact(tc.args, &out, &stderr, env)
			default:
				code = CLI(tc.args, &out, &stderr, env)
			}
			if code != tc.code || stderr.Len() == 0 {
				t.Fatalf("code=%d stderr=%q", code, stderr.String())
			}
			raw, err := os.ReadFile(filepath.Join(dir, "callmeter", tc.file))
			if err != nil {
				t.Fatalf("CLI %s event missing: %v", tc.event, err)
			}
			var row map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(raw), &row); err != nil {
				t.Fatal(err)
			}
			if row["level"] != tc.level || row["event"] != tc.event || row["where"] != tc.where {
				t.Fatalf("CLI row=%v", row)
			}
		})
	}
}

func TestCallmeterCLIPluginLogExcludesRulesBody(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(rules, []byte(`{"tools":{"Read":"PRIVATE_FILE_BODY"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	env := mapEnv(map[string]string{"PLUGIN_LOG_DIR": dir, "CALLMETER_HOME": filepath.Join(dir, "state")})
	var stderr bytes.Buffer
	code := Classify([]string{"classify", "--rules", rules}, strings.NewReader(`{"id":"one","tool":"Read"}`), io.Discard, &stderr, env)
	if code != 1 || !strings.Contains(stderr.String(), "PRIVATE_FILE_BODY") {
		t.Fatalf("legacy result=%d stderr=%s", code, stderr.String())
	}
	raw, err := os.ReadFile(filepath.Join(dir, "callmeter", "errors.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("PRIVATE_FILE_BODY")) {
		t.Fatalf("persisted rules body: %s", raw)
	}
	var row map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &row); err != nil {
		t.Fatal(err)
	}
	if row["event"] != "classify-failed" || row["msg"] == "" {
		t.Fatalf("safe diagnostic missing: %v", row)
	}
}

// sshAnswer stands in for ssh: each host's answer.
type sshAnswer map[string]runner.RunResult

func (answers sshAnswer) Run(_ context.Context, argv []string, _ runner.RunOptions) (runner.RunResult, error) {
	host := argv[len(argv)-2]
	result, known := answers[host]
	if !known || argv[0] != "ssh" || argv[len(argv)-3] != "--" {
		return runner.RunResult{ExitCode: -1}, fmt.Errorf("unexpected command %q", argv)
	}
	return result, nil
}

func (sshAnswer) LookPath(name string) (string, error) { return name, nil }

// TestCallmeterCLIWeeklyLimitCountsEveryMachine: the hosts of config.json and
// the command line and a saved export join this machine's store and its unhooked
// homes; one that does not answer is named, never left out in silence.
func TestCallmeterCLIWeeklyLimitCountsEveryMachine(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_1", "sess-1", "/work/one.md", fixture.seat)
	now := time.Now()
	resets := now.Add(24 * time.Hour).UnixMilli()
	account := "aaaa1111-0000-0000-0000-000000000000"
	db, err := callmeter.OpenDB(context.Background(), fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	at := now.Add(-2 * time.Hour).UnixMilli()
	for _, statement := range []string{
		"DELETE FROM requests",
		fmt.Sprintf("INSERT INTO requests (request_id, ts, model, cost_usd_micros, cost_source, account_uuid) VALUES ('first', %d, 'claude-opus-5-5', 0, 'table', '%s')", now.Add(-20*24*time.Hour).UnixMilli(), account),
		fmt.Sprintf("INSERT INTO requests (request_id, ts, model, cost_usd_micros, cost_source, account_uuid) VALUES ('own', %d, 'claude-opus-5-5', 100000000, 'table', '%s')", at, account),
		fmt.Sprintf("INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid) VALUES ('r', %d, 'seven_day', 40, %d, '%s')", at+1000, resets, account),
	} {
		if _, err := db.DB().Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	sandbox := filepath.Join(fixture.userHome, "sandbox")
	line := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":"hidden","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":25000000,"output_tokens":0}}}`,
		time.UnixMilli(at).UTC().Format(time.RFC3339))
	for path, content := range map[string]string{
		".claude.json":        fmt.Sprintf(`{"oauthAccount":{"accountUuid":%q}}`, account),
		"projects/-p/s.jsonl": line + "\n",
	} {
		full := filepath.Join(sandbox, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	export := func(host, id string, usd int) string {
		return fmt.Sprintf(`{"callmeter_usage":1,"host":%q,"since":1,"written":%d}
{"spend":{"id":"own","ts":%d,"account":%q,"micros":100000000}}
{"spend":{"id":%q,"ts":%d,"account":%q,"micros":%d}}
{"end":2}
`, host, now.UnixMilli(), at, account, id, at, account, usd*1_000_000)
	}
	saved := filepath.Join(t.TempDir(), "saved.jsonl")
	if err := os.WriteFile(saved, []byte(export("laptop", "laptop-1", 300)), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(t.TempDir(), "stale.jsonl")
	if err := os.WriteFile(stale, []byte(strings.Replace(export("laptop", "laptop-1", 300), `"written"`, fmt.Sprintf(`"from":%d,"written":1,"end_of_head"`, now.UnixMilli()), 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.writeConfig(t, `{"hosts": ["box"]}`)
	t.Cleanup(func() { remote = runner.Real{} })
	for _, test := range []struct {
		name, args, spent string
		answers           sshAnswer
		notes             []string // among the report's
	}{
		{"this machine and its host", "box", "$400 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {Stdout: []byte(export("box", "box-1", 200))}}, nil},
		{"a second host and a saved export", "other --from " + saved, "$1,100 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {Stdout: []byte(export("box", "box-1", 200))}, "other": {Stdout: []byte(export("other", "other-1", 400))}}, nil},
		{"an old export that starts late", "--from " + stale, "at least $700 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {Stdout: []byte(export("box", "box-1", 200))}},
			[]string{"export " + stale + " reads only from " + now.UTC().Format("2006-01-02") + ": its earlier use is not counted",
				"export " + stale + " was written at 1970-01-01 00:00: use on that machine since then is not counted"}},
		{"a host that is down", "", "at least $200 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {ExitCode: 255, Stderr: []byte("banner\nssh: connect to host box: timed out\n")}},
			[]string{"host box is NOT counted: exit code 255: ssh: connect to host box: timed out"}},
		{"a host with an older callmeter", "", "at least $200 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {ExitCode: 2, Stderr: []byte("usage")}},
			[]string{"host box is NOT counted: its callmeter is older than this one and has no weekly-limit: update the plugin there"}},
		{"a host cut off", "", "at least $200 so far, $100 of it in chats the hooks did not record",
			sshAnswer{"box": {Stdout: []byte(`{"callmeter_usage":1,"host":"box"}`)}},
			[]string{"host box is NOT counted: the usage export breaks off after 0 rows: EOF"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			remote = test.answers
			code, stdout, stderr := fixture.run(append([]string{"report", "weekly-limit", "--json"}, strings.Fields(test.args)...)...)
			got := decodeReport(t, stdout)
			spent := ""
			for _, row := range got.Rows {
				if row[1] == "spent" {
					spent = row[2]
				}
			}
			if code != 0 || spent != test.spent {
				t.Errorf("weekly-limit = %d, spent %q; want 0, %q\n%s\n%s", code, spent, test.spent, stdout, stderr)
			}
			var notCounted []string
			for _, note := range got.Notes {
				if strings.Contains(note, "NOT counted") || strings.HasPrefix(note, "export ") {
					notCounted = append(notCounted, note)
				}
			}
			if !slices.Equal(notCounted, test.notes) {
				t.Errorf("notes of what is not counted = %q, want %q", notCounted, test.notes)
			}
		})
	}
	code, stdout, stderr := fixture.run("report", "weekly-limit", "--export")
	usage, err := report.ReadExport(strings.NewReader(stdout))
	if code != 0 || err != nil || len(usage.Spends) != 3 || len(usage.Readings) != 1 {
		t.Errorf("--export = %d, %v, want this machine's 3 requests and 1 reading\n%s\n%s", code, err, stdout, stderr)
	}
	// Without a store here the other machines are counted all the same.
	bare := newLab(t)
	remote = sshAnswer{"box": {Stdout: []byte(export("box", "box-1", 200))}}
	// No hook run was recorded here, so the report says so and exits 1 under box's numbers.
	if code, stdout, stderr := bare.run("report", "weekly-limit", "box"); code != 1 || !strings.Contains(stdout, "counted: Claude Code and omp on") || !strings.Contains(stdout, ", box;") {
		t.Errorf("with no store here = %d, want box counted\n%s\n%s", code, stdout, stderr)
	}
	for _, args := range [][]string{{"weekly-limit", "-", "--export"}, {"weekly-limit", "--", "-oProxyCommand=x"}, {"files", "--export"}, {"files", "--from", saved}} {
		if code, stdout, _ := fixture.run(append([]string{"report"}, args...)...); code != 2 || stdout != "" {
			t.Errorf("report %q = %d, stdout %q; want 2 and nothing", args, code, stdout)
		}
	}
}

func TestCallmeterCLIRedactCheckStoresItsCount(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "state")
	env := mapEnv(map[string]string{"HOME": filepath.Join(dir, "user"), "PLUGIN_LOG_DIR": dir, "CALLMETER_HOME": home})
	log := filepath.Join(dir, "callmeter", "info.jsonl")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("{\"msg\":\"to demo@"+"example.test\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := Redact([]string{"redact", "--check"}, &out, &stderr, env)
	want := log + " holds an email address: 1\ncallmeter redact --check: 1 found\n"
	if code != 0 || out.String() != want {
		t.Fatalf("code=%d stdout=%q stderr=%q, want %q", code, out.String(), stderr.String(), want)
	}
	var got selfcheck.Redact
	if found, err := selfcheck.Read(selfcheck.RedactPath(home), &got); err != nil || !found || got.Found != 1 {
		t.Fatalf("stored %+v found=%t err=%v, want 1 found", got, found, err)
	}
}

// redact clears the logs too, then checks and stores what is left, each named;
// a run beside another does nothing.
func TestCallmeterCLIRedactClearsTheLogsAndNamesWhatIsLeft(t *testing.T) {
	fixture := newLab(t)
	home := filepath.Dir(fixture.storePath)
	redact := func() string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Redact([]string{"redact"}, &out, &errs, fixture.getenv); code != 0 {
			t.Fatalf("redact = %d\n%s\n%s", code, out.String(), errs.String())
		}
		return out.String()
	}
	fixture.seedStoredCall(t, "toolu_torn", "Bash", `{"command":"ls`, "")
	if err := os.MkdirAll(fixture.logs, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(fixture.logs, "warnings.jsonl")
	if err := os.WriteFile(log, []byte("{\"msg\":\"to demo@"+"example.test\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := selfcheck.Lock(home, "redact.lock")
	if err != nil {
		t.Fatal(err)
	}
	if out := redact(); !strings.Contains(out, "another run is at it") {
		t.Errorf("beside another run: %s", out)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	left := "calls.input holds a value that could not be read, so is unchecked: 1"
	if out := redact(); !strings.HasSuffix(out, log+": 1 lines cleaned of an email address\n"+left+"\ncallmeter redact --check: 1 found\n") {
		t.Errorf("redact printed %s", out)
	}
	var got selfcheck.Redact
	if found, err := selfcheck.Read(selfcheck.RedactPath(home), &got); err != nil || !found || got.Found != 1 || !slices.Equal(got.Where, []string{left}) {
		t.Errorf("stored %+v, %t, %v; want 1 found: %s", got, found, err, left)
	}
}

// TestCallmeterCLIReportRecoversItsScopeInTheTimeGiven: a report settles the
// quiet chats of its own scope alone (--session's chat, else the chats in its
// window), and what the time bound left is named in its first line.
func TestCallmeterCLIReportRecoversItsScopeInTheTimeGiven(t *testing.T) {
	saved := recoverBudget
	t.Cleanup(func() { recoverBudget = saved })
	recoverBudget = time.Nanosecond
	fixture := newLab(t)
	now := time.Now()
	for session, at := range map[string]time.Time{
		"sess-a": now.Add(-2 * time.Hour), "sess-b": now.Add(-3 * time.Hour), "sess-c": now.Add(-240 * time.Hour),
	} {
		main := writeTranscript(t, fixture.seat, "-work", session, `{"type":"user"}`)
		if err := os.Chtimes(main, at, at); err != nil {
			t.Fatal(err)
		}
		fixture.exec(t, fmt.Sprintf("INSERT INTO sessions (session_id, transcript_path, first_ts, last_ts) VALUES ('%s', '%s', %d, %d)",
			session, main, at.UnixMilli(), at.UnixMilli()))
	}
	ended := func(want ...string) {
		t.Helper()
		store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		rows, err := store.DB().Query("SELECT session_id FROM sessions WHERE end_reason IS NOT NULL ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if err := errors.Join(rows.Err(), rows.Close(), store.Close()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("settled chats = %v, want %v", got, want)
		}
	}
	const left = "; 1 quiet chats not recovered yet"
	code, stdout, stderr := fixture.run("report", "files", "--since", "7d")
	first, _, _ := strings.Cut(stdout, "\n")
	if code != 0 || !strings.HasSuffix(first, left) {
		t.Fatalf("report = %d, want a first line ending %q\nstdout:\n%s\nstderr:\n%s", code, left, stdout, stderr)
	}
	ended("sess-a")
	_, stdout, _ = fixture.run("report", "files", "--session", "sess-c")
	if first, _, _ = strings.Cut(stdout, "\n"); strings.Contains(first, "not recovered") {
		t.Errorf("first line = %q, want nothing left of one chat", first)
	}
	ended("sess-a", "sess-c")
}

// TestCallmeterCLIReportParsesOnlyWhatItReads: a report parses the commands of
// its own window or chat, and a topic that reads no command parses none.
func TestCallmeterCLIReportParsesOnlyWhatItReads(t *testing.T) {
	fixture := newLab(t)
	fixture.seedRead(t, "toolu_ok", "sess-1", "/work/one.md", fixture.seat)
	now := time.Now()
	for id, c := range map[string]struct {
		session string
		at      time.Time
	}{
		"toolu_new": {"sess-1", now.Add(-time.Hour)}, "toolu_old": {"sess-1", now.Add(-240 * time.Hour)},
		"toolu_other": {"sess-2", now.Add(-time.Hour)},
	} {
		fixture.exec(t, fmt.Sprintf(`INSERT INTO calls (tool_use_id, session_id, tool, ts, cwd, input)
			VALUES ('%s', '%s', 'Bash', %d, '/work', '{"command":"ls"}')`, id, c.session, c.at.UnixMilli()))
	}
	for _, step := range []struct {
		args []string
		want []string
	}{
		{[]string{"report", "cost"}, nil},
		{[]string{"report", "commands", "--since", "7d", "--session", "sess-1"}, []string{"toolu_new"}},
		{[]string{"report", "commands", "--since", "7d"}, []string{"toolu_new", "toolu_other"}},
		{[]string{"report", "commands"}, []string{"toolu_new", "toolu_old", "toolu_other"}},
	} {
		code, stdout, stderr := fixture.run(step.args...)
		if code != 0 {
			t.Fatalf("%v = %d\n%s\n%s", step.args, code, stdout, stderr)
		}
		store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := store.DB().Query("SELECT DISTINCT tool_use_id FROM command_parts ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if err := errors.Join(rows.Err(), rows.Close(), store.Close()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, step.want) {
			t.Errorf("parsed after %v = %v, want %v", step.args, got, step.want)
		}
	}
}

// redact and redact --check reach the rows a prune moved to archive.db, and
// name its figures apart; with no archive the output is the store's alone.
func TestCallmeterCLIRedactReachesTheArchive(t *testing.T) {
	fixture := newLab(t)
	ctx := context.Background()
	archive := filepath.Join(filepath.Dir(fixture.storePath), callmeter.ArchiveFile)
	held := regexp.MustCompile(`held: \d+ ms`)
	run := func(want int, args ...string) string {
		t.Helper()
		var out, errs bytes.Buffer
		if code := Redact(args, &out, &errs, fixture.getenv); code != want {
			t.Fatalf("%v = %d, want %d\n%s\n%s", args, code, want, out.String(), errs.String())
		}
		return held.ReplaceAllString(out.String(), "held: N ms")
	}
	block := func(path string, lines ...string) string {
		return "callmeter redact: " + path + "\n" + strings.Join(lines, "\n") + "\nlongest write lock held: N ms\n"
	}
	storeBlock := func(names int) string {
		return block(fixture.storePath,
			"calls.input     0 rows rewritten", "calls.error     0 rows rewritten", "events.detail   0 rows rewritten",
			"faults.error    0 rows rewritten", fmt.Sprintf("stop_hook_runs.name %d rows rewritten", names),
			"command_parts   0 rows changed with their command")
	}
	exec := func(path, statement string, args ...any) {
		t.Helper()
		db, err := sqlitedb.OpenReadWrite(path, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(ctx, statement, args...)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	name := func() (got string) {
		t.Helper()
		db, err := sqlitedb.OpenReadWrite(archive, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		err = db.QueryRowContext(ctx, "SELECT name FROM stop_hook_runs").Scan(&got)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		return got
	}

	store, err := callmeter.OpenDB(ctx, fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	const ended = "callmeter redact --check: 0 found\n"
	if got, want := run(0, "redact"), storeBlock(0)+ended; got != want {
		t.Fatalf("redact with no archive = %q, want %q", got, want)
	}
	exec(fixture.storePath, "INSERT INTO stop_hook_runs (entry_id, seq, ts, name) VALUES ('e1', 0, 1, 'I')")
	if store, err = callmeter.OpenDB(ctx, fixture.storePath); err != nil {
		t.Fatal(err)
	}
	removed, err := store.Prune(ctx, time.Now())
	if err := errors.Join(err, store.Close()); err != nil || removed != 1 {
		t.Fatalf("Prune = %d, %v; want 1 row archived", removed, err)
	}
	if got := name(); !strings.HasPrefix(got, "prompt#") {
		t.Errorf("archived name = %q, want prompt#…: the copy goes through the door", got)
	}
	exec(archive, "UPDATE stop_hook_runs SET name = 'I'") // as an older version archived it

	older := " holds text the privacy rules now remove (`callmeter redact` rewrites it): 1\n"
	if got, want := run(0, "redact", "--check"), "archive.db stop_hook_runs.name"+older+"callmeter redact --check: 1 found\n"; got != want {
		t.Errorf("check = %q, want %q", got, want)
	}
	archiveBlock := func(names int) string {
		return block(archive, fmt.Sprintf("stop_hook_runs.name %d rows rewritten", names),
			"command_parts   0 rows changed with their command")
	}
	if got, want := run(0, "redact"), storeBlock(0)+archiveBlock(1)+ended; got != want {
		t.Errorf("redact = %q, want %q", got, want)
	}
	if got := name(); !strings.HasPrefix(got, "prompt#") {
		t.Errorf("archived name after redact = %q, want prompt#…", got)
	}
	if got, want := run(0, "redact", "--check"), "callmeter redact --check: 0 found\n"; got != want {
		t.Errorf("check after redact = %q, want %q", got, want)
	}

	// The archive is redacted with no store beside it.
	exec(archive, "UPDATE stop_hook_runs SET name = 'I'")
	if err := os.Rename(fixture.storePath, fixture.storePath+".aside"); err != nil {
		t.Fatal(err)
	}
	want := "callmeter redact: no store at " + fixture.storePath + ", nothing to rewrite\n" + archiveBlock(1) + ended
	if got := run(0, "redact"); got != want {
		t.Errorf("redact with no store = %q, want %q", got, want)
	}

	// An archive a newer callmeter wrote is refused, never written.
	exec(archive, "UPDATE stop_hook_runs SET name = 'I'")
	exec(archive, fmt.Sprintf("PRAGMA user_version=%d", callmeter.SchemaVersion+1))
	run(1, "redact")
	if got := name(); got != "I" {
		t.Errorf("newer archive's name = %q, want it untouched", got)
	}

	// One with none of the tables has nothing to rewrite; one that is no
	// database is a failure, never "nothing there".
	for content, want := range map[string]int{"": 0, "not a database, but long enough to be read as a header": 1} {
		if err := os.WriteFile(archive, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		run(want, "redact")
		run(want, "redact", "--check")
	}
}
