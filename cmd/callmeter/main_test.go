package main

import (
	"bytes"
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
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/testjail"
)

func TestMain(m *testing.M) {
	command.TempRoots = nil // never the host's own temp directories
	os.Exit(testjail.Run(m))
}

// scriptedPayloads is the captured chat of the hook entry's fixtures, its
// neutral roots rewritten to the given ones.
func scriptedPayloads(t *testing.T, home, proj string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "hookentry", "testdata", "callmeter", "scripted.jsonl"))
	if err != nil {
		t.Fatalf("read the captured payloads: %v", err)
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "/tmp/demo-home", home), "/tmp/demo-proj", proj)
	return strings.Split(strings.TrimSpace(text), "\n")
}

// cli is one binary invocation over a scratch state home.
type cli struct {
	t     *testing.T
	state string            // CALLMETER_HOME
	user  string            // HOME
	env   map[string]string // beside the two
}

func newCLI(t *testing.T) cli {
	t.Helper()
	root := t.TempDir()
	return cli{t: t, state: filepath.Join(root, "state"), user: filepath.Join(root, "user")}
}

func (c cli) store() string { return paths.Store(c.state) }

// logs is the plugin log directory the run's HOME gives:
// missed.log and the level files.
func (c cli) logs() string { return filepath.Join(c.user, ".local", "state", "callmeter", "logs") }

func (c cli) run(stdin string, args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	env := map[string]string{paths.EnvHome: c.state, "HOME": c.user}
	maps.Copy(env, c.env)
	var out, errs bytes.Buffer
	code = run(args, strings.NewReader(stdin), &out, &errs, func(name string) string { return env[name] })
	return code, out.String(), errs.String()
}

// seed feeds the first captured payload (a whole Read of fixture.go) through
// the hook, so a store exists with one file call.
func (c cli) seed() {
	c.t.Helper()
	payload := scriptedPayloads(c.t, c.user, filepath.Join(filepath.Dir(c.state), "proj"))[0]
	if code, stdout, stderr := c.run(payload, "hook"); code != 0 || stdout != "" || stderr != "" {
		c.t.Fatalf("seed hook = %d, stdout %q, stderr %q; want 0 and both empty", code, stdout, stderr)
	}
}

func (c cli) count(query string) int {
	c.t.Helper()
	store, err := callmeter.OpenDB(context.Background(), c.store())
	if err != nil {
		c.t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			c.t.Errorf("close store: %v", err)
		}
	}()
	var n int
	if err := store.DB().QueryRow(query).Scan(&n); err != nil {
		c.t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func TestHookRecordsRowsAndStaysQuiet(t *testing.T) {
	c := newCLI(t)
	c.seed()
	if n := c.count("SELECT count(*) FROM calls WHERE tool = 'Read'"); n != 1 {
		t.Fatalf("calls recorded = %d, want the one Read", n)
	}
	if _, err := os.Stat(c.store()); err != nil {
		t.Fatalf("no store under CALLMETER_HOME: %v", err)
	}
}

func TestHookStoreUnopenableExitsZeroNamingTheStoreError(t *testing.T) {
	c := newCLI(t)
	if err := os.MkdirAll(filepath.Dir(c.state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.state, []byte("a file where the home should be"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := scriptedPayloads(t, c.user, "/tmp/proj")[0]
	code, stdout, stderr := c.run(payload, "hook")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("hook over an unopenable store = %d, stdout %q, stderr %q; want 0 and both empty", code, stdout, stderr)
	}
	assertMainPluginEvent(t, c.logs(), "store-failed", "internal/hookentry/callmeter.go#store")
}

func TestHookUnreadablePayloadIsAPayloadFault(t *testing.T) {
	for name, payload := range map[string]string{
		"no session": `{"hook_event_name":"PostToolUse","tool_use_id":"toolu_orphan","tool_name":"Bash"}`,
		"garbage":    "\x00\xffnot json",
	} {
		t.Run(name, func(t *testing.T) {
			c := newCLI(t)
			if code, stdout, stderr := c.run(payload, "hook"); code != 0 || stdout != "" || stderr != "" {
				t.Fatalf("hook = %d, stdout %q, stderr %q; want 0 and both empty", code, stdout, stderr)
			}
			if n := c.count("SELECT count(*) FROM faults WHERE stage = 'payload'"); n != 1 {
				t.Errorf("payload faults = %d, want 1", n)
			}
			assertMainPluginEvent(t, c.logs(), "payload-unparsable", "internal/hookentry/callmeter.go#payload")
		})
	}
}

// TestHookPanicStillExitsZero: a hook exits 0 on every path; a panic would
// exit 2, which Claude Code reads as a blocking error. One the entry did not
// catch itself is an error row and one missed.log line, with no home for a
// store too, and the next report counts that line as an unrecorded event.
func TestHookPanicStillExitsZero(t *testing.T) {
	previous := hook
	t.Cleanup(func() { hook = previous })
	for _, home := range []bool{true, false} {
		t.Run(fmt.Sprintf("home=%t", home), func(t *testing.T) {
			c := newCLI(t)
			c.seed() // a store for the report to read, through the real hook
			env, logs := map[string]string{paths.EnvHome: c.state, "HOME": c.user}, c.logs()
			if !home {
				shared := t.TempDir()
				env, logs = map[string]string{pluginlog.EnvDir: shared}, filepath.Join(shared, "callmeter")
			}
			hook = func(io.Reader, io.Writer, paths.Getenv) int { panic("boom") }
			var stdout, stderr bytes.Buffer
			code := run([]string{"hook"}, strings.NewReader("{}"), &stdout, &stderr, func(name string) string { return env[name] })
			hook = previous
			if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("hook that panics = %d, stdout %q, stderr %q; want 0 and both empty", code, &stdout, &stderr)
			}
			assertMainPluginEvent(t, logs, "hook-panic", "cmd/callmeter/main.go#runHook")
			missed, err := os.ReadFile(paths.Missed(logs))
			want := regexp.MustCompile(`^\+[0-9]+` + regexp.QuoteMeta(fmt.Sprintf("\tunknown\tpanic (pid %d)\t\t\t\n", os.Getpid())) + `$`)
			if err != nil || !want.Match(missed) {
				t.Fatalf("missed.log = %q (%v), want exactly one line %s", missed, err, want)
			}
			if !home {
				return
			}
			reported, out, errs := c.run("", "report", "files")
			if reported != 0 || !strings.Contains(out, "1 events unrecorded: hook terminated before recording") {
				t.Errorf("report files = %d, want the panic counted as an unrecorded event\nstdout:\n%s\nstderr:\n%s", reported, out, errs)
			}
		})
	}
}

func TestReportPanicExitsOne(t *testing.T) {
	previous := report
	report = func(args []string, stdout, stderr io.Writer, getenv paths.Getenv) int {
		if strings.Join(args, " ") != "report files" {
			t.Error("report did not receive the dispatched arguments")
		}
		panic("boom")
	}
	t.Cleanup(func() { report = previous })
	for _, noHome := range []bool{false, true} {
		name := "with home"
		if noHome {
			name = "no home"
		}
		t.Run(name, func(t *testing.T) {
			c := newCLI(t)
			getenv := func(name string) string {
				if !noHome && name == paths.EnvHome {
					return c.state
				}
				if !noHome && name == "HOME" {
					return c.user
				}
				return ""
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"report", "files"}, strings.NewReader(""), &stdout, &stderr, getenv)
			if code != 1 || stdout.Len() != 0 {
				t.Errorf("report panic exit = %d, stdout bytes = %d; want 1 and 0", code, stdout.Len())
			}
			if !strings.Contains(stderr.String(), "callmeter: report panicked: boom\ngoroutine ") {
				t.Errorf("stderr = %q, want the panic and its stack", stderr.String())
			}
			if noHome {
				if !strings.Contains(stderr.String(), "\ncallmeter: report-panic: report panic: boom\n") {
					t.Errorf("stderr = %q, want the row said where no log takes it", stderr.String())
				}
				return
			}
			assertMainPluginEvent(t, c.logs(), "report-panic", "cmd/callmeter/main.go#counted")
			if missed, err := os.ReadFile(paths.Missed(c.logs())); err != nil || !strings.Contains(string(missed), "\treport.files\tpanic (pid ") {
				t.Errorf("missed.log = %q (%v), want the report's own line: there is no store to count in", missed, err)
			}
		})
	}
}

func TestReportFilesOverASeededStore(t *testing.T) {
	c := newCLI(t)
	c.seed()
	code, stdout, stderr := c.run("", "report", "files")
	looked, rest, _ := strings.Cut(stdout, "\n")
	title, _, _ := strings.Cut(rest, "\n")
	if code != 0 || !strings.HasPrefix(looked, "looked at: all time, ") || !strings.HasPrefix(title, "callmeter files") || !strings.Contains(title, "window: all time") ||
		!strings.Contains(stdout, "fixture.go") {
		t.Fatalf("report files = %d, want a table titled with its window\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

func TestReportFilesFlagAfterTheTopic(t *testing.T) {
	c := newCLI(t)
	c.seed()
	code, stdout, stderr := c.run("", "report", "files", "--limit", "3")
	if code != 0 || strings.Count(stdout, "fixture.go") > 3 || !strings.Contains(stdout, "limit=3") {
		t.Fatalf("report files --limit 3 = %d, want a title carrying limit=3\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

func TestReportStoreErrorExitsOne(t *testing.T) {
	c := newCLI(t)
	if err := os.MkdirAll(c.store(), 0o700); err != nil { // a directory where the database file should be
		t.Fatal(err)
	}
	code, stdout, stderr := c.run("", "report", "files")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "callmeter: cannot open store "+c.store()) {
		t.Fatalf("report over a broken store = %d, stdout %q, stderr %q; want 1 and the store error", code, stdout, stderr)
	}
}

func TestReportWithoutStoreSaysSoAndCreatesNothing(t *testing.T) {
	c := newCLI(t)
	code, stdout, stderr := c.run("", "report", "files")
	want := "could not look: no store at " + c.store() + "\n"
	if code != 1 || stdout != want || stderr != "" {
		t.Fatalf("report without a store = %d, stdout %q, stderr %q; want 1 and %q", code, stdout, stderr, want)
	}
	if _, err := os.Stat(c.state); !os.IsNotExist(err) {
		t.Fatalf("report created %s (stat err %v)", c.state, err)
	}
}

func TestUsageErrorsExitTwoWithUsageOnStderr(t *testing.T) {
	for _, args := range [][]string{{"report"}, {"report", "nope"}, {"doctor", "--bogus"}, {"bogus"}, {}} {
		code, stdout, stderr := newCLI(t).run("", args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: callmeter") {
			t.Errorf("callmeter %q = %d, stdout %q, stderr %q; want 2, no stdout, usage on stderr", args, code, stdout, stderr)
		}
	}
}

func TestHelpPrintsUsageOnStdout(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		code, stdout, stderr := newCLI(t).run("", arg)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "usage: callmeter {hook|meter|import-readings|install-ping|report|trace|classify|redact|reconcile|selfcheck|backfill|omp|doctor|version|help}") ||
			!strings.Contains(stdout, "usage: callmeter report") {
			t.Errorf("callmeter %s = %d, stdout %q, stderr %q; want 0 and the usage on stdout", arg, code, stdout, stderr)
		}
	}
}

func TestHelpDoesNotRunOrCountCommands(t *testing.T) {
	for _, invocation := range []string{
		"hook", "meter", "import-readings", "install-ping", "report", "report cost", "report weekly-limit",
		"trace", "classify", "redact", "reconcile", "selfcheck", "backfill", "omp", "omp ingest",
		"omp install", "omp uninstall", "doctor", "version",
	} {
		for _, line := range []string{invocation + " --help", invocation + " -h", "help " + invocation} {
			var out, errs bytes.Buffer
			input := strings.NewReader("unread")
			code := run(strings.Fields(line), input, &out, &errs, func(key string) string {
				t.Fatalf("%s looked up %s before answering help", line, key)
				return ""
			})
			if code != 0 || errs.Len() != 0 || !strings.HasPrefix(out.String(), "usage: callmeter "+invocation) || input.Len() != len("unread") {
				t.Errorf("%s = %d, stdout %q, stderr %q, unread bytes %d", line, code, out.String(), errs.String(), input.Len())
			}
		}
	}
}

func TestReportHelpFollowsTopicNotFlagValue(t *testing.T) {
	c := newCLI(t)
	code, out, errs := c.run("", "report", "--session", "--help", "cost", "-h")
	if code != 0 || errs != "" || !strings.HasPrefix(out, "usage: callmeter report cost ") || !strings.Contains(out, "--view") || strings.Contains(out, "--op") {
		t.Errorf("cost help = %d, stdout %q, stderr %q", code, out, errs)
	}
	for _, args := range [][]string{{"report", "cost", "--", "--help"}, {"help", "report", "weekly"}, {"omp", "unknown", "--help"}, {"weekly"}, {"install-ping", "--bad"}} {
		code, out, errs := c.run("", args...)
		if code != 2 || out != "" || !strings.Contains(errs, "usage: callmeter") {
			t.Errorf("%q = %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
}

func TestInstallPingExitsZeroAndPrintsNothingUnderTest(t *testing.T) {
	c := newCLI(t)
	code, stdout, stderr := c.run("", "install-ping")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("callmeter install-ping = %d, stdout %q, stderr %q; want 0 and nothing (the test binary refuses the real endpoint)", code, stdout, stderr)
	}
}

func TestClassifyLabelsCallsFromStdinWithoutAStore(t *testing.T) {
	c := newCLI(t)
	code, stdout, stderr := c.run(`{"id":"1","tool":"Bash","command":"sed -i '' s/a/b/ f.txt && go test ./...","cwd":"/tmp"}`+"\n", "classify")
	want := `{"id":"1","class":"edit","classes":["edit","test"],"status":"ok"}` + "\n"
	if code != 0 || stdout != want || stderr != "" {
		t.Fatalf("callmeter classify = %d, stdout %q, stderr %q; want 0 and %q", code, stdout, stderr, want)
	}
}

func TestClassifyRulesFlagReachesTheClassifier(t *testing.T) {
	c := newCLI(t)
	rules := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(rules, []byte(`{"tests": [{"program": "mytool", "args": ["verify"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	line := `{"id":"1","tool":"Bash","command":"mytool verify","cwd":"/tmp"}` + "\n"
	code, stdout, stderr := c.run(line, "classify", "--rules", rules)
	want := `{"id":"1","class":"test","classes":["test"],"status":"ok"}` + "\n"
	if code != 0 || stdout != want || stderr != "" {
		t.Fatalf("callmeter classify --rules = %d, stdout %q, stderr %q; want 0 and %q", code, stdout, stderr, want)
	}
	code, stdout, stderr = c.run(line, "classify", "--rules", rules+".absent")
	if code != 1 || stdout != "" || !strings.Contains(stderr, rules+".absent") {
		t.Fatalf("callmeter classify --rules <absent> = %d, stdout %q, stderr %q; want 1, no output and the path", code, stdout, stderr)
	}
}

func TestVersionPrintsTheLinkedVersion(t *testing.T) {
	if code, stdout, _ := newCLI(t).run("", "version"); code != 0 || stdout != "callmeter dev\n" {
		t.Fatalf("callmeter version = %d, %q; want 0 and \"callmeter dev\\n\" with no ldflags", code, stdout)
	}
	previous := version
	version = "9.9.9"
	t.Cleanup(func() { version = previous })
	if code, stdout, _ := newCLI(t).run("", "version"); code != 0 || stdout != "callmeter 9.9.9\n" {
		t.Fatalf("callmeter version = %d, %q; want 0 and the linked version", code, stdout)
	}
}

// bashFailure is the captured failed Bash call of the scripted chat with its
// command and error replaced by invented ones.
func bashFailure(t *testing.T, c cli, command, errorText string) string {
	t.Helper()
	payload := scriptedPayloads(t, c.user, filepath.Join(filepath.Dir(c.state), "proj"))[4]
	if !strings.Contains(payload, `"hook_event_name":"PostToolUseFailure"`) {
		t.Fatalf("payload 5 is not the captured Bash failure: %s", payload)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	fields["tool_input"].(map[string]any)["command"] = command
	fields["error"] = errorText
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	return string(out)
}

func TestHookStoresNoHeredocBody(t *testing.T) {
	c := newCLI(t)
	body := "first-private-line\n\tsecond-private-line\n"
	payload := bashFailure(t, c, "cat > /tmp/demo-proj/notes.txt <<'EOF'\n"+body+"EOF\nwc -l /tmp/demo-proj/notes.txt", "Exit code 1")
	if code, stdout, stderr := c.run(payload, "hook"); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("hook = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if n := c.count(`SELECT count(*) FROM calls WHERE instr(json_extract(input, '$.command'), 'private-line') > 0 OR instr(input, 'private-line') > 0`); n != 0 {
		t.Fatalf("calls holding the heredoc body = %d, want 0", n)
	}
	want := `'cat > /tmp/demo-proj/notes.txt <<''EOF''' || char(10) || 'EOF' || char(10) || 'wc -l /tmp/demo-proj/notes.txt'`
	query := fmt.Sprintf(`SELECT count(*) FROM calls WHERE json_extract(input, '$.command') = %s AND json_extract(input, '$.heredoc_bytes') = %d`, want, len(body))
	if n := c.count(query); n != 1 {
		t.Fatalf("calls with the redirect, the delimiter and heredoc_bytes %d = %d, want 1", len(body), n)
	}
}

// Turns green once the store writes calls.error through
// callmeter.SanitizeError.
func TestHookStoresNoToolOutputAsError(t *testing.T) {
	c := newCLI(t)
	payload := bashFailure(t, c, "cat /tmp/demo-proj/missing.txt", "Exit code 1\ncat: private-output-line")
	if code, stdout, stderr := c.run(payload, "hook"); code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("hook = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if n := c.count(`SELECT count(*) FROM calls WHERE error = 'Exit code 1'`); n != 1 {
		t.Fatalf("calls whose error is the exit code line alone = %d, want 1", n)
	}
}

func TestRedactRewritesTheStoreAndPrintsCounts(t *testing.T) {
	c := newCLI(t)
	c.seed()
	store, err := callmeter.OpenDB(context.Background(), c.store())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_, err = store.DB().Exec(`INSERT INTO calls (tool_use_id, tool, ts, cwd, input) VALUES ('toolu_old', 'Bash', 1, '/tmp/demo-proj', ?)`,
		`{"command":"cat <<EOF > /tmp/demo-proj/a\nprivate-line\nEOF\n"}`)
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatalf("seed an old row: %v", err)
	}
	code, stdout, stderr := c.run("", "redact")
	if code != 0 || stderr != "" {
		t.Fatalf("redact = %d, stderr %q", code, stderr)
	}
	for _, line := range []string{"calls.input     1 rows rewritten", "calls.error     0 rows rewritten", "events.detail   0 rows rewritten", "command_parts   0 rows changed with their command"} {
		if !strings.Contains(stdout, line) {
			t.Errorf("redact stdout lacks %q:\n%s", line, stdout)
		}
	}
	if n := c.count(`SELECT count(*) FROM calls WHERE instr(input, 'private-line') > 0`); n != 0 {
		t.Fatalf("calls holding the body after redact = %d, want 0", n)
	}
}

func TestRedactWithoutStoreSaysSoAndCreatesNothing(t *testing.T) {
	c := newCLI(t)
	code, stdout, stderr := c.run("", "redact")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "no store at") {
		t.Fatalf("redact = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if _, err := os.Stat(c.store()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("redact created the store: %v", err)
	}
}

func assertMainPluginEvent(t *testing.T, logs, event, where string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(logs, "errors.jsonl"))
	if err != nil {
		t.Fatalf("panic plugin row missing: %v", err)
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row["event"] == event {
			count++
			if row["version"] != "dev" || row["level"] != "error" || row["where"] != where {
				t.Fatalf("panic row=%v", row)
			}
		}
	}
	if count != 1 {
		t.Fatalf("%s rows=%d, want one", event, count)
	}
}

func TestBackfillFillsOldRowsOnceAndCountsThem(t *testing.T) {
	c := newCLI(t)
	c.seed()
	store, err := callmeter.OpenDB(context.Background(), c.store())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := store.DB().Exec(`INSERT INTO calls (tool_use_id, session_id, ts, tool, input, cwd, error, is_interrupt)
		VALUES ('old-bash', 's-old', 1, 'Bash', '{"command":"echo a && ls"}', '/tmp', 'rejected or interrupted by the user', NULL)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	for run, want := range []string{
		`{"kinds":[{"kind":"transcript","done":0,"left":0,"could_not":0},{"kind":"is_interrupt","done":1,"left":0,"could_not":0},{"kind":"run_stop","done":0,"left":0,"could_not":0},` +
			`{"kind":"account","done":0,"left":0,"could_not":0},{"kind":"command_parts","done":1,"left":0,"could_not":0},` +
			`{"kind":"compaction","done":0,"left":0,"could_not":0},{"kind":"ledger","done":0,"left":0,"could_not":0}]`,
		`{"kinds":[{"kind":"transcript","done":0,"left":0,"could_not":0},{"kind":"is_interrupt","done":0,"left":0,"could_not":0},{"kind":"run_stop","done":0,"left":0,"could_not":0},` +
			`{"kind":"account","done":0,"left":0,"could_not":0},{"kind":"command_parts","done":0,"left":0,"could_not":0},` +
			`{"kind":"compaction","done":0,"left":0,"could_not":0},{"kind":"ledger","done":0,"left":0,"could_not":0}]`,
	} {
		code, stdout, stderr := c.run("", "backfill", "--json")
		if code != 0 || !strings.HasPrefix(stdout, want) {
			t.Fatalf("backfill run %d = %d\nstdout: %s\nstderr: %s\nwant prefix %s", run+1, code, stdout, stderr, want)
		}
	}
	if n := c.count("SELECT count(*) FROM command_parts WHERE tool_use_id = 'old-bash'"); n != 2 {
		t.Errorf("command_parts = %d, want 2", n)
	}
}

// TestBackfillReadsALostCallFromItsTranscript: a request that ended to call a
// tool with no call stored has its chat read again, though every hook of the
// chat landed and it ended; --limit counts chats and the next run goes on.
func TestBackfillReadsALostCallFromItsTranscript(t *testing.T) {
	c := newCLI(t)
	c.seed()
	old := time.Now().Add(-3 * time.Hour)
	store, err := callmeter.OpenDB(context.Background(), c.store())
	if err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"s-1", "s-2", "s-bare"} {
		stamp := func(sec int) string { return old.Add(time.Duration(sec) * time.Second).UTC().Format(time.RFC3339Nano) }
		block := `{"type":"tool_use","id":"toolu_` + chat + `","name":"Read","input":{"file_path":"/tmp/a"}}`
		if chat == "s-bare" { // its transcript holds no call either: read once for its usage, then never changed again
			block = `{"type":"text","text":"x"}`
		}
		transcript := filepath.Join(c.user, ".claude", "projects", "-demo", chat+".jsonl")
		lines := `{"type":"assistant","timestamp":"` + stamp(1) + `","cwd":"/tmp","message":{"id":"msg_` + chat + `","model":"claude-demo","stop_reason":"tool_use",` +
			`"usage":{"input_tokens":3,"output_tokens":5},"content":[` + block + `]}}` + "\n" +
			`{"type":"user","timestamp":"` + stamp(2) + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_` + chat + `","is_error":true,` +
			`"content":"The user doesn't want to proceed with this tool use. The tool use was rejected"}]}}` + "\n"
		if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(transcript, old, old); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(`INSERT INTO sessions (session_id, first_ts, last_ts, transcript_path, end_reason) VALUES (?1, ?2, ?2 + 5000, ?3, 'other');
			INSERT INTO events (event_id, event, ts, session_id) VALUES ('start-' || ?1, 'SessionStart', ?2, ?1), ('end-' || ?1, 'SessionEnd', ?2 + 5000, ?1);
			INSERT INTO requests (request_id, session_id, ts, model, stop_reason, input_tokens, output_tokens, calls, pending, source)
				VALUES ('msg_' || ?1, ?1, ?2 + 1000, 'claude-demo', 'tool_use', 3, 5, 0, 0, 'hook')`, chat, old.UnixMilli(), transcript); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for run, want := range []string{`"done":1,"left":2,`, `"done":1,"left":1,`, `"done":1,"left":0,`, `"done":0,"left":0,`} {
		code, stdout, stderr := c.run("", "backfill", "--json", "--limit", "1")
		if want = `{"kinds":[{"kind":"transcript",` + want + `"could_not":0}`; code != 0 || !strings.HasPrefix(stdout, want) {
			t.Fatalf("backfill run %d = %d\nstdout: %s\nstderr: %s\nwant prefix %s", run+1, code, stdout, stderr, want)
		}
	}
	for query, want := range map[string]int{
		"SELECT count(*) FROM calls WHERE tool_use_id IN ('toolu_s-1', 'toolu_s-2') AND failed = 1 AND is_interrupt = 1 AND source = 'transcript'": 2,
		"SELECT count(*) FROM requests WHERE request_id IN ('msg_s-1', 'msg_s-2') AND calls = 1":                                                   2,
		"SELECT count(*) FROM calls": 3,
	} {
		if n := c.count(query); n != want {
			t.Errorf("%s = %d, want %d", query, n, want)
		}
	}
}
