package doctor

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

var (
	now     = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	since   = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	grammar = regexp.MustCompile(`^(ok|WARN|FAIL) [a-z0-9][a-z0-9.-]*: .+$`)
)

// doctorLab is one plugin log directory, CALLMETER_HOME and plugin root.
type doctorLab struct {
	t                *testing.T
	logs, home, root string
}

func newDoctorLab(t *testing.T) *doctorLab {
	base := t.TempDir()
	return &doctorLab{t: t, logs: filepath.Join(base, "callmeter"), home: filepath.Join(base, "state"), root: filepath.Join(base, "plugin")}
}

func (lab *doctorLab) write(path, content string) string {
	lab.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		lab.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		lab.t.Fatal(err)
	}
	return path
}

func (lab *doctorLab) age(path string, at time.Time) {
	lab.t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		lab.t.Fatal(err)
	}
}

func row(ts, level, event, msg string) string {
	return fmt.Sprintf(`{"ts":%q,"plugin":"callmeter","level":%q,"event":%q,"msg":%q,"where":"x"}`+"\n", ts, level, event, msg)
}

func (lab *doctorLab) run() []string {
	env := map[string]string{"PLUGIN_LOG_DIR": filepath.Dir(lab.logs) + "/", "CALLMETER_HOME": lab.home,
		"HOME": filepath.Join(filepath.Dir(lab.logs), "user")}
	var out []string
	for _, line := range Run(Env{Getenv: func(k string) string { return env[k] }, Now: now, Since: since, Version: "0.6.0", Root: lab.root,
		Free: func(string) (int64, error) { return 100e9, nil }}) {
		out = append(out, line.String())
	}
	return out
}

// deadPid is the pid of a process that has exited and been reaped.
func deadPid(t *testing.T) int {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestRunPrintsEveryCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(lab *doctorLab) map[string]string // the names it made, for the wanted lines
		want  []string
	}{
		{"nothing written yet", func(lab *doctorLab) map[string]string { return nil }, []string{
			"ok log-dir: {logs} absent: no rows yet",
			"ok errors: no error rows since 2026-11-30T12:00:00Z",
			"ok warnings: no warning rows since 2026-11-30T12:00:00Z",
			"ok lock: no lock held",
			"ok log-size: no level files yet",
			"ok store: no store yet: {home} absent; the first hook creates it",
			"ok config: every row kept (retention_days unset or 0)",
			"ok missed: no missed hook lines wait for the store",
			"WARN binary: callmeter 0.6.0; could not read {root}/.claude-plugin/plugin.json: open {root}/.claude-plugin/plugin.json: no such file or directory",
		}},
		{"healthy", func(lab *doctorLab) map[string]string {
			lab.write(filepath.Join(lab.logs, "info.jsonl"), row("2026-12-01T10:00:00.000Z", "info", "install", "ok"))
			lab.write(filepath.Join(lab.home, "callmeter.db"), "SQLite format 3\x00rest")
			lab.write(filepath.Join(lab.home, "config.json"), `{"retention_days": 30}`)
			lab.write(filepath.Join(lab.root, ".claude-plugin", "plugin.json"), `{"name":"callmeter","version":"0.6.0"}`)
			lab.write(filepath.Join(lab.logs, fmt.Sprintf("missed.log.ingest-%d", os.Getpid())), "")
			return map[string]string{"{self}": fmt.Sprint(os.Getpid())}
		}, []string{
			"ok log-dir: {logs} writable",
			"ok errors: no error rows since 2026-11-30T12:00:00Z",
			"ok warnings: no warning rows since 2026-11-30T12:00:00Z",
			"ok lock: {logs}/missed.log.ingest-{self} held by live pid {self}",
			"ok log-size: every level file under 80 % of the 20.0 MiB cap, the largest info.jsonl at 0.0 MiB",
			"ok store: {home}/callmeter.db readable and writable (0.0 MiB)",
			"ok config: rows kept 30 days",
			"ok missed: no missed hook lines wait for the store",
			"ok binary: callmeter 0.6.0 matches the plugin",
		}},
		{"faults", func(lab *doctorLab) map[string]string {
			lab.write(filepath.Join(lab.logs, "errors.jsonl.1"), row("2026-11-30T13:00:00.000Z", "error", "hook-panic", "hook panic: boom\nstack")+"{torn\n")
			lab.write(filepath.Join(lab.logs, "errors.jsonl"),
				row("2026-11-30T11:59:59.999Z", "error", "store-failed", "before the cut")+
					row("2026-12-01T09:00:00.000Z", "error", "store-failed", "store failed: database is locked")+
					row("2026-12-01T10:56:11.250Z", "error", "store-failed", "store failed: disk full")+
					row("2026-12-01T08:00:00.000Z", "error", "brand-new-failed", "new")+
					row("2026-12-01T08:00:00.000Z", "error", "payload-unparsable", "payload unparsable: "+strings.Repeat("x", 300)))
			lab.write(filepath.Join(lab.logs, "warnings.jsonl"),
				row("2026-12-01T07:04:17.328Z", "warning", "transcript-unreadable", "transcript unreadable: read transcript: open /tmp/demo-proj/s.jsonl: permission denied")+
					row("2026-12-01T07:00:00.000Z", "warning", "not-in-the-table", "x")+
					row("2026-12-01T07:00:01.000Z", "warning", "not-in-the-table", "x")+
					"{torn\n")
			info := lab.write(filepath.Join(lab.logs, "info.jsonl"), "")
			if err := os.Truncate(info, pluginlog.CapBytes*8/10+1); err != nil {
				t.Fatal(err)
			}
			debug := lab.write(filepath.Join(lab.logs, "debug.jsonl"), "")
			if err := os.Truncate(debug, pluginlog.CapBytes+1); err != nil {
				t.Fatal(err)
			}
			lock := lab.write(filepath.Join(lab.home, "bin", ".lock-0.6.0"), "")
			lab.age(lock, now.Add(-61*time.Second))
			fresh := lab.write(filepath.Join(lab.home, "bin", ".lock-0.5.9"), "")
			lab.age(fresh, now.Add(-60*time.Second))
			pid := deadPid(t)
			claim := lab.write(filepath.Join(lab.logs, fmt.Sprintf("missed.log.ingest-%d-1", pid)), "1796000000\tStop\tkilled by signal (pid 9)\ts1\n")
			lab.age(claim, now.Add(-time.Hour))
			lab.write(filepath.Join(lab.logs, "missed.log"), "1796000001\tPostToolUse\tdownload failed (pid 7)\n")
			lab.write(filepath.Join(lab.home, "callmeter.db"), "not a database at all")
			lab.write(filepath.Join(lab.home, "config.json"), `{"retention_days": "x"}`)
			lab.write(filepath.Join(lab.root, ".claude-plugin", "plugin.json"), `{"version":"0.7.0"}`)
			return map[string]string{"{pid}": fmt.Sprint(pid)}
		}, []string{
			"ok log-dir: {logs} writable",
			"WARN errors: 1 row of {logs}/errors.jsonl.1 does not decode",
			"WARN errors: 1 brand-new-failed row since 2026-11-30T12:00:00Z, last 2026-12-01T08:00:00Z: new",
			"FAIL errors: 1 hook-panic row since 2026-11-30T12:00:00Z, last 2026-11-30T13:00:00Z: hook panic: boom stack — fix: a callmeter bug: report the row's msg with the plugin version",
			"WARN errors: 1 payload-unparsable row since 2026-11-30T12:00:00Z, last 2026-12-01T08:00:00Z: payload unparsable: " + strings.Repeat("x", 180) + " — fix: the msg names the input: a cost-ledger line means fixing the tool writing CALLMETER_COST_LEDGER_DIR; a hook payload means reporting it with the plugin version",
			"FAIL errors: 2 store-failed rows since 2026-11-30T12:00:00Z, last 2026-12-01T10:56:11Z: store failed: disk full — fix: another process held callmeter.db or the disk refused the write; `fuser` on the store names a holder, and the msg names the cause",
			"WARN warnings: 1 row of {logs}/warnings.jsonl does not decode",
			"WARN warnings: 1 transcript-unreadable row since 2026-11-30T12:00:00Z, last 2026-12-01T07:04:17Z: transcript unreadable: read transcript: open /tmp/demo-proj/s.jsonl: permission denied — fix: the msg names the transcript and why it could not be read; make it readable",
			"ok warnings: 2 other warning rows since 2026-11-30T12:00:00Z",
			"ok lock: {home}/bin/.lock-0.5.9 held for 1m0s by a download in progress",
			"WARN lock: {home}/bin/.lock-0.6.0 held since 2026-12-01T11:58:59Z, older than the 60 s a download takes — fix: rm {home}/bin/.lock-0.6.0",
			"WARN lock: {logs}/missed.log.ingest-{pid}-1 claimed by dead pid {pid} since 2026-12-01T11:00:00Z; its missed lines are not in the store yet — fix: run any callmeter hook or `callmeter report faults` to ingest it; never rm it, its lines are uncounted lost events",
			"WARN log-size: {logs}/info.jsonl is 16.0 MiB, over 80 % of the 20.0 MiB cap — fix: find the event filling it; it moves aside at the cap",
			"FAIL store: {home}/callmeter.db is not a SQLite database — fix: move it aside; the next hook starts a new store",
			"WARN config: callmeter config {home}/config.json: json: cannot unmarshal string into Go struct field Config.retention_days of type int — fix: correct or remove {home}/config.json; reports refuse to run until then",
			"WARN missed: 2 missed hook lines wait in {logs} for the store, the last PostToolUse: download failed (pid 7) — fix: the next hook counts them as faults; lines that stay mean the store refuses them, see the store line",
			"WARN binary: callmeter 0.6.0 runs the plugin 0.7.0 — fix: unset CALLMETER_BIN, or install the plugin's own binary",
		}},
		{"store opened, nothing written", func(lab *doctorLab) map[string]string {
			lab.write(filepath.Join(lab.home, "callmeter.db"), "")
			return nil
		}, []string{
			"ok log-dir: {logs} absent: no rows yet",
			"ok errors: no error rows since 2026-11-30T12:00:00Z",
			"ok warnings: no warning rows since 2026-11-30T12:00:00Z",
			"ok lock: no lock held",
			"ok log-size: no level files yet",
			"ok store: {home}/callmeter.db empty: no row written yet",
			"ok config: every row kept (retention_days unset or 0)",
			"ok missed: no missed hook lines wait for the store",
			"WARN binary: callmeter 0.6.0; could not read {root}/.claude-plugin/plugin.json: open {root}/.claude-plugin/plugin.json: no such file or directory",
		}},
		{"log directory is a file", func(lab *doctorLab) map[string]string {
			lab.write(lab.logs, "")
			return nil
		}, []string{
			"FAIL log-dir: {logs} is not a directory — fix: move it aside; the next row creates the directory",
			"WARN errors: could not read {logs}/errors.jsonl.1: open {logs}/errors.jsonl.1: not a directory",
			"WARN errors: could not read {logs}/errors.jsonl: open {logs}/errors.jsonl: not a directory",
			"WARN warnings: could not read {logs}/warnings.jsonl.1: open {logs}/warnings.jsonl.1: not a directory",
			"WARN warnings: could not read {logs}/warnings.jsonl: open {logs}/warnings.jsonl: not a directory",
			"ok lock: no lock held",
			"WARN log-size: could not read {logs}/errors.jsonl: stat {logs}/errors.jsonl: not a directory",
			"WARN log-size: could not read {logs}/warnings.jsonl: stat {logs}/warnings.jsonl: not a directory",
			"WARN log-size: could not read {logs}/info.jsonl: stat {logs}/info.jsonl: not a directory",
			"ok store: no store yet: {home} absent; the first hook creates it",
			"ok config: every row kept (retention_days unset or 0)",
			"WARN missed: could not read {logs}/missed.log: open {logs}/missed.log: not a directory",
			"WARN binary: callmeter 0.6.0; could not read {root}/.claude-plugin/plugin.json: open {root}/.claude-plugin/plugin.json: no such file or directory",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newDoctorLab(t)
			names := tc.setup(lab)
			replace := []string{"{logs}", lab.logs, "{home}", lab.home, "{root}", lab.root}
			for k, v := range names {
				replace = append(replace, k, v)
			}
			r := strings.NewReplacer(replace...)
			var want []string
			for _, line := range tc.want {
				want = append(want, r.Replace(line))
			}
			got := lab.run()
			// The watch's lines follow; checks_test.go holds them.
			for i, line := range got {
				if strings.Contains(line, " default-logs: ") {
					got = got[:i]
					break
				}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for _, line := range got {
				if !grammar.MatchString(line) {
					t.Errorf("line outside the grammar: %q", line)
				}
			}
		})
	}
}

func TestCLIRefusesBadUsage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		stderr string
	}{
		{"bad since", []string{"--since", "yesterday"}, "callmeter doctor: --since \"yesterday\" is not an RFC 3339 time: parsing time \"yesterday\" as \"2006-01-02T15:04:05Z07:00\": cannot parse \"yesterday\" as \"2006\"\n"},
		{"extra argument", []string{"now"}, "usage: callmeter doctor [--since 2026-11-30T12:00:00Z]\n"},
		{"unknown flag", []string{"--until", "x"}, "usage: callmeter doctor [--since 2026-11-30T12:00:00Z]\n"},
	} {
		var stdout, stderr bytes.Buffer
		code := CLI(tc.args, &stdout, &stderr, func(string) string { return "" }, now, "0.6.0")
		if code != 2 || stdout.Len() != 0 || stderr.String() != tc.stderr {
			t.Errorf("%s: exit %d stdout %q stderr %q, want 2, nothing, %q", tc.name, code, stdout.String(), stderr.String(), tc.stderr)
		}
	}
}

// Every operation's panic row reads as a callmeter bug, never a bare WARN.
func TestEveryOperationsPanicEventFails(t *testing.T) {
	if len(outcome.Ops) == 0 {
		t.Fatal("outcome.Ops is empty")
	}
	for op := range outcome.Ops {
		family, _, _ := strings.Cut(op, ".")
		if got := events[family+"-panic"]; got.status != Fail || got.fix == "" {
			t.Errorf("events[%q] = %+v, want FAIL with a fix", family+"-panic", got)
		}
	}
}
