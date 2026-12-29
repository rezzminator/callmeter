package hookentry

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/runner"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// buildCallmeter builds ./cmd/callmeter to binary.
func buildCallmeter(ctx context.Context, t *testing.T, binary string, flags ...string) {
	t.Helper()
	argv := append(append([]string{"go", "build"}, flags...), "-o", binary, "./cmd/callmeter")
	built, err := runner.Real{}.Run(ctx, argv, runner.RunOptions{Dir: filepath.Join("..", "..")})
	if err != nil || built.ExitCode != 0 {
		t.Fatalf("build callmeter: %v (exit %d): %s", err, built.ExitCode, built.Stderr)
	}
}

// patient builds a binary whose store waits never give up (clock.Bound), for a
// test whose runs must outlast a loaded machine or end only by a signal.
const patient = "-ldflags=-X github.com/rezzminator/callmeter/internal/clock.boundFloorText=1h"

// hookProcesses is how many `callmeter hook` processes write the one store at
// once: more than any real session runs in parallel.
const hookProcesses = 64

// TestProcessConcurrentHooks feeds S1 and S2 through the built binary, every
// payload its own `callmeter hook` process, up to hookProcesses at once on one
// CALLMETER_HOME: every process exits 0 with nothing on stdout, the store
// never faults, and it holds what the in-order replay of the same payloads
// holds. A run whose hook timeout keeps its store wait under BusyTimeout
// (storeWait: SessionEnd's 2 s gives 800 ms) can meet a queue that long on a
// loaded host and gives up as designed: its `terminated by store busy` line
// (ingested by a later run, or still in missed.log) stands in for its event
// row, and a busy store fault of a later batch of such a run whose event
// committed is its own. Every other run waits BusyTimeout and lands.
func TestProcessConcurrentHooks(t *testing.T) {
	ctx := t.Context()
	lab := newCallmeterLab(t)
	binary := filepath.Join(lab.root, "bin", "callmeter")
	buildCallmeter(ctx, t, binary, patient)
	if err := os.RemoveAll(lab.home); err != nil {
		t.Fatalf("clear the lab home: %v", err)
	}
	callmeterHome := filepath.Join(lab.root, "callmeter-home")
	lab.storePath = paths.Store(callmeterHome)
	registered := registeredEvents(t)
	var payloads []string
	// The concurrent run fires every payload at once, so the same bytes the
	// in-order replay feeds seconds apart (an agent woken twice) may land within
	// RedeliveryWindow and be one occurrence: the counts lie between the in-order
	// replay's distinct payload hashes and its rows.
	wantEvents, wantTurns, minEvents, minTurns := 0, 0, 0, 0
	ids := map[string]bool{}
	for _, session := range []string{"S1", "S2"} {
		// The two homes hold different session files: one home holds both.
		if err := os.CopyFS(lab.home, os.DirFS(filepath.Join("testdata", "gym", session, "home"))); err != nil {
			t.Fatalf("copy the %s home: %v", session, err)
		}
		for _, line := range fixturePayloads(t, "gym/"+session) {
			if registered[eventName(t, line)] {
				payloads = append(payloads, lab.rewrite(line))
			}
		}
		inOrder := newReplay(t, "gym/"+session)
		inOrder.feedInOrder()
		wantEvents += inOrder.lab.count("SELECT COUNT(*) FROM events")
		wantTurns += inOrder.lab.count("SELECT COUNT(*) FROM turns")
		minEvents += inOrder.lab.count("SELECT COUNT(DISTINCT substr(event_id, 1, 64)) FROM events")
		minTurns += inOrder.lab.count("SELECT COUNT(DISTINCT substr(event_id, 1, 64)) FROM turns")
		for id := range inOrder.calls() {
			ids[id] = true
		}
	}
	env := append(os.Environ(),
		"CALLMETER_HOME="+callmeterHome, "HOME="+lab.home, "CLAUDE_CONFIG_DIR="+filepath.Join(lab.home, ".claude"))
	slots := make(chan struct{}, hookProcesses)
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]runner.RunResult, len(payloads))
	failures := make([]error, len(payloads))
	for i, payload := range payloads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i], failures[i] = runner.Real{}.Run(ctx, []string{binary, "hook"},
				runner.RunOptions{Env: env, Stdin: []byte(payload)})
		}()
	}
	close(start)
	wg.Wait()
	for i, result := range results {
		if failures[i] != nil || result.ExitCode != 0 || len(result.Stdout) != 0 {
			t.Errorf("payload %d: err %v, exit %d, stdout %q, stderr %q",
				i, failures[i], result.ExitCode, result.Stdout, result.Stderr)
		}
	}
	var shortWait []any
	for event := range registered {
		if storeWait(event) < callmeter.BusyTimeout {
			shortWait = append(shortWait, event)
		}
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(shortWait)), ",")
	if n := lab.count(`SELECT COUNT(*) FROM faults f WHERE f.stage = 'store' AND NOT (f.error LIKE '%SQLITE_BUSY%'
		AND EXISTS (SELECT 1 FROM events e WHERE e.session_id = f.session_id AND e.ts = f.ts AND e.event IN (`+marks+`)))`,
		shortWait...); n != 0 {
		t.Errorf("%d store faults under %d concurrent processes:\n%s",
			n, hookProcesses, strings.Join(lab.dump()["faults"], "\n"))
	}
	missed, err := os.ReadFile(paths.Missed(lab.logs()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read missed.log: %v", err)
	}
	gaveUp, gaveUpTurns := 0, 0
	for _, event := range shortWait {
		n := lab.count("SELECT COUNT(*) FROM faults WHERE stage = 'terminated' AND error LIKE ?",
			fmt.Sprint(event)+": "+outcome.TerminatedByStoreBusy+"%")
		for _, line := range strings.Split(string(missed), "\n") {
			if fields := strings.Split(line, "\t"); len(fields) >= 3 && fields[1] == event &&
				strings.HasPrefix(fields[2], outcome.TerminatedByStoreBusy) {
				n++
			}
		}
		gaveUp += n
		if event == callmeter.EventStopFailure {
			gaveUpTurns += n
		}
	}
	for id := range ids {
		if n := lab.count("SELECT COUNT(*) FROM calls WHERE tool_use_id = ?", id); n != 1 {
			t.Errorf("call %s: %d rows, want 1", id, n)
		}
	}
	t.Logf("short-wait runs given up busy: %d", gaveUp)
	if n := lab.hookRows("events"); n < minEvents-gaveUp || n > wantEvents {
		t.Errorf("events holds %d hook rows, want from the in-order replay's %d distinct payloads (same bytes within "+
			"RedeliveryWindow are one occurrence) less %d short-wait runs given up busy, to its %d rows:\n%s\nmissed.log:\n%s",
			n, minEvents, gaveUp, wantEvents, lab.turnEndRows(), missed)
	}
	if n := lab.hookRows("turns"); n < minTurns-gaveUpTurns || n > wantTurns {
		t.Errorf("turns holds %d hook rows, want from the in-order replay's %d distinct payloads (same bytes within "+
			"RedeliveryWindow are one occurrence) less %d given up busy, to its %d rows:\n%s",
			n, minTurns, gaveUpTurns, wantTurns, lab.turnEndRows())
	}
	if n := lab.strayRebuiltEnds(); n != 0 {
		t.Errorf("%d turn ends rebuilt from a transcript that no SessionEnd running before its session's prompt "+
			"explains:\n%s", n, lab.turnEndRows())
	}
}

// rebuiltEnds lists the event ids of the turn ends rebuilt from a transcript
// (callmeter.RecoveredDetail, bound to ?1) rather than written by a hook.
const rebuiltEnds = "SELECT event_id FROM events WHERE detail = ?1"

// hookRows counts the rows of table, events or turns, that a hook wrote: a
// turn end rebuilt from a transcript is left out, its events row and its turns
// row.
func (lab *callmeterLab) hookRows(table string) int {
	lab.t.Helper()
	return lab.count("SELECT COUNT(*) FROM "+table+" WHERE event_id NOT IN ("+rebuiltEnds+")", callmeter.RecoveredDetail)
}

// strayRebuiltEnds counts the turn ends rebuilt from a transcript that the
// concurrent run does not explain. The run stamps every hook with the real
// clock while the gym transcripts keep their capture time, so a SessionEnd
// committing before its session's prompt and Stop rebuilds a Stop with no
// prompt_id, dated before the prompt that lands next; the Stop hook's drop
// then rightly takes it for an earlier turn's answer and keeps it. Every other
// rebuilt row (one naming a prompt, a StopFailure, one dated at or after its
// session's first prompt, one in a session with no prompt) is stray.
func (lab *callmeterLab) strayRebuiltEnds() int {
	lab.t.Helper()
	return lab.count(`SELECT COUNT(*) FROM events e WHERE e.detail = ?1 AND NOT EXISTS (
		SELECT 1 FROM turns t WHERE t.event_id = e.event_id AND t.event = 'Stop' AND t.prompt_id IS NULL
			AND t.ts < (SELECT COALESCE(MIN(p.ts), 0) FROM events p WHERE p.session_id = t.session_id
				AND p.event = 'UserPromptSubmit' AND COALESCE(p.agent_id, '') = ''))`, callmeter.RecoveredDetail)
}

// turnEndRows is the store's turns rows and its prompt, turn-end and
// SessionEnd events rows, for a failure message.
func (lab *callmeterLab) turnEndRows() string {
	lab.t.Helper()
	dump := lab.dump()
	var ends []string
	for _, row := range dump["events"] {
		if strings.Contains(row, "UserPromptSubmit") || strings.Contains(row, "Stop") || strings.Contains(row, "SessionEnd") {
			ends = append(ends, row)
		}
	}
	return "turns:\n" + strings.Join(dump["turns"], "\n") + "\nprompt, turn-end and SessionEnd events:\n" + strings.Join(ends, "\n")
}

// TestProcessConcurrentCountsLeaveOutATurnEndRebuiltBeforeItsPrompt forces the
// interleaving TestProcessConcurrentHooks meets under load: S1's SessionEnd
// commits first, on a clock past the capture-time transcript, then its prompt
// and its Stop. The rebuilt Stop stays beside the hook's; the counts the
// concurrent run is held to leave it out, and explain it.
func TestProcessConcurrentCountsLeaveOutATurnEndRebuiltBeforeItsPrompt(t *testing.T) {
	r := newReplay(t, "gym/S1")
	first := func(event string) string {
		t.Helper()
		found := r.matching(event, nil)
		if len(found) == 0 {
			t.Fatalf("gym/S1 holds no %s payload", event)
		}
		return r.payloads[found[0]]
	}
	stop := first("Stop")
	transcript, _ := payloadField(t, stop, "transcript_path").(string)
	end, err := callmeter.TranscriptTurnEnd(transcript)
	if err != nil || end.Event != callmeter.EventStop || end.TS == 0 {
		t.Fatalf("TranscriptTurnEnd(%s) = %+v, %v; want a dated Stop", transcript, end, err)
	}
	after := end.TS + time.Minute.Milliseconds()
	r.lab.feedAt(after, first("SessionEnd"))
	r.lab.feedAt(after+20, first("UserPromptSubmit"))
	r.lab.feedAt(after+20, stop)
	if n := r.lab.count("SELECT COUNT(*) FROM turns WHERE event_id IN ("+rebuiltEnds+")", callmeter.RecoveredDetail); n != 1 {
		t.Fatalf("the forced order left %d rebuilt turn ends, want 1: the interleaving did not happen\n%s", n, r.lab.turnEndRows())
	}
	if n := r.lab.hookRows("turns"); n != 1 {
		t.Errorf("turns holds %d hook rows, want 1, the Stop hook's:\n%s", n, r.lab.turnEndRows())
	}
	if n := r.lab.hookRows("events"); n != 3 {
		t.Errorf("events holds %d hook rows, want 3: SessionEnd, UserPromptSubmit, Stop\n%s", n, r.lab.turnEndRows())
	}
	if n := r.lab.strayRebuiltEnds(); n != 0 {
		t.Errorf("%d stray rebuilt turn ends, want 0:\n%s", n, r.lab.turnEndRows())
	}
	// A rebuilt row naming a prompt is no timing artifact: it must read as stray.
	if _, err := r.lab.db().DB().ExecContext(r.lab.ctx, "UPDATE turns SET prompt_id = 'p' WHERE event_id IN ("+rebuiltEnds+")",
		callmeter.RecoveredDetail); err != nil {
		t.Fatalf("name a prompt on the rebuilt turn: %v", err)
	}
	if n := r.lab.strayRebuiltEnds(); n != 1 {
		t.Errorf("a rebuilt turn naming a prompt: %d stray, want 1", n)
	}
}

// missedLine is one line the binary appends to missed.log under a signal, its
// session, agent and call empty when the payload named none.
var missedLine = regexp.MustCompile(`^\+(\d+)\t(\S+)\tterminated by (SIG[A-Z]+) \(pid ([1-9][0-9]*)\)\t([A-Za-z0-9._-]*)\t([A-Za-z0-9._-]*)\t([A-Za-z0-9._-]*)\n$`)

// signalScene is one hermetic run of the built binary: its own CALLMETER_HOME,
// seat and the gym/S2 session's transcripts.
type signalScene struct {
	lab    *callmeterLab
	binary string
	home   string // CALLMETER_HOME
	logs   string // the plugin log directory
	env    []string
}

func newSignalScene(t *testing.T, binary string) *signalScene {
	t.Helper()
	lab := newCallmeterLab(t)
	if err := os.RemoveAll(lab.home); err != nil {
		t.Fatalf("clear the lab home: %v", err)
	}
	if err := os.CopyFS(lab.home, os.DirFS(filepath.Join("testdata", "gym", "S2", "home"))); err != nil {
		t.Fatalf("copy the S2 home: %v", err)
	}
	home := filepath.Join(lab.root, "callmeter-home")
	logs := lab.logs()
	lab.storePath = paths.Store(home)
	lab.logDir = logs
	return &signalScene{
		lab: lab, binary: binary, home: home, logs: logs,
		env: append(os.Environ(),
			"CALLMETER_HOME="+home, "HOME="+lab.home, "CLAUDE_CONFIG_DIR="+filepath.Join(lab.home, ".claude"), pluginlog.EnvLevel+"=debug"),
	}
}

// payload is the first captured payload of event in gym/S2, rewritten by the lab.
func (scene *signalScene) payload(t *testing.T, event string) string {
	t.Helper()
	for _, line := range fixturePayloads(t, "gym/S2") {
		if eventName(t, line) == event {
			return scene.lab.rewrite(line)
		}
	}
	t.Fatalf("gym/S2 holds no %s payload", event)
	return ""
}

// unfinishedStop is a typed SubagentStop whose sub-agent transcript lacks its
// final message: its run waits out the settle wait before it records.
func (scene *signalScene) unfinishedStop(t *testing.T) string {
	t.Helper()
	payload := scene.payload(t, "SubagentStop")
	transcript, _ := payloadField(t, payload, "agent_transcript_path").(string)
	full, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatalf("read the sub-agent transcript: %v", err)
	}
	lines := strings.SplitAfter(string(full), "\n")
	for len(lines) > 0 && (lines[len(lines)-1] == "" || strings.Contains(lines[len(lines)-1], `"stop_reason":"end_turn"`)) {
		lines = lines[:len(lines)-1]
	}
	scene.lab.write(transcript, []byte(strings.Join(lines, "")))
	return payload
}

// hookProcess is a started `callmeter hook` the test signals mid-run.
type hookProcess struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout, stderr *bytes.Buffer
	started        time.Time
}

// start spawns `callmeter hook`; a payload is written to its stdin and the
// pipe closed, "" leaves stdin open and unread.
func (scene *signalScene) start(t *testing.T, payload string) *hookProcess {
	t.Helper()
	return scene.startCmd(t, payload, exec.Command(scene.binary, "hook"))
}

// startReading starts cmd and returns once it reads its stdin, so its signal
// handler is installed: whitespace past any pipe's buffer is taken only by a
// reader.
func (scene *signalScene) startReading(t *testing.T, cmd *exec.Cmd) *hookProcess {
	t.Helper()
	proc := scene.startCmd(t, "", cmd)
	if _, err := io.WriteString(proc.stdin, strings.Repeat(" ", 1<<20)); err != nil {
		t.Fatalf("write to the hook: %v", err)
	}
	return proc
}

// startBlocked starts cmd on payload against a store whose write lock is held
// and returns once it waits on that lock, past its decode: it claims a seeded
// missed.log, by rename, right before the first write.
func (scene *signalScene) startBlocked(t *testing.T, cmd *exec.Cmd, payload string) *hookProcess {
	t.Helper()
	missed := paths.Missed(scene.logs)
	if err := os.MkdirAll(filepath.Dir(missed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missed, []byte("1790000001\tStop\tbinary exited 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	proc := scene.startCmd(t, payload, cmd)
	for {
		if _, err := os.Stat(missed); errors.Is(err, os.ErrNotExist) {
			return proc
		} else if err != nil {
			t.Fatal(err)
		}
		var status syscall.WaitStatus
		if pid, err := syscall.Wait4(proc.cmd.Process.Pid, &status, syscall.WNOHANG, nil); err != nil || pid != 0 {
			t.Fatalf("the hook ended before it claimed missed.log (%v), stderr %q", err, proc.stderr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (scene *signalScene) startCmd(t *testing.T, payload string, cmd *exec.Cmd) *hookProcess {
	t.Helper()
	proc := &hookProcess{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	proc.cmd = cmd
	proc.cmd.Env = scene.env
	proc.cmd.Stdout, proc.cmd.Stderr = proc.stdout, proc.stderr
	stdin, err := proc.cmd.StdinPipe()
	if err != nil {
		t.Fatalf("pipe stdin: %v", err)
	}
	proc.stdin = stdin
	proc.started = time.Now()
	if err := proc.cmd.Start(); err != nil {
		t.Fatalf("start callmeter hook: %v", err)
	}
	t.Cleanup(func() {
		if err := proc.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill callmeter hook: %v", err)
		}
	})
	if payload != "" {
		if _, err := io.WriteString(stdin, payload); err != nil {
			t.Fatalf("write the payload: %v", err)
		}
		if err := stdin.Close(); err != nil {
			t.Fatalf("close stdin: %v", err)
		}
	}
	return proc
}

func (proc *hookProcess) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := proc.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("send %v: %v", sig, err)
	}
}

// exit waits for the process and returns its exit code, -1 when a signal killed it.
func (proc *hookProcess) exit(t *testing.T) int {
	t.Helper()
	waited := make(chan error, 1)
	go func() { waited <- proc.cmd.Wait() }()
	err := <-waited
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("wait for callmeter hook: %v", err)
	}
	return proc.cmd.ProcessState.ExitCode()
}

// missedLines is the content of the scene's missed.log, "" when there is none.
func (scene *signalScene) missedLines(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(paths.Missed(scene.logs))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("read missed.log: %v", err)
	}
	return string(data)
}

// wantTerminatedLine checks that missed.log holds exactly one line of event,
// signal and session ("" = no session field), stamped within the run's own
// seconds.
func (scene *signalScene) wantTerminatedLine(t *testing.T, proc *hookProcess, event, signal, session string) {
	t.Helper()
	got := scene.missedLines(t)
	match := missedLine.FindStringSubmatch(got)
	if match == nil || strings.Count(got, "\n") != 1 {
		t.Fatalf("missed.log = %q, want one line `{secs}\\t%s\\tterminated by %s`", got, event, signal)
	}
	secs, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil || secs < proc.started.Unix() || secs > time.Now().Unix() {
		t.Errorf("missed.log stamp = %q, want Unix seconds of this run (%d..%d)", match[1], proc.started.Unix(), time.Now().Unix())
	}
	if match[2] != event || match[3] != signal || match[4] != strconv.Itoa(proc.cmd.Process.Pid) || match[5] != session {
		t.Errorf("missed.log line = %q, want event %s signal %s pid %d session %q", got, event, signal, proc.cmd.Process.Pid, session)
	}
}

// heldLines is each line held for a run a stopped run started.
func (scene *signalScene) heldLines(t *testing.T) []string {
	t.Helper()
	held, err := filepath.Glob(paths.Missed(scene.logs) + outcome.HandedInfix + "*")
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// wantRecordedOnce waits until ends runs of event ended, the last of them the
// one a stopped run started, and checks that together they stored the event
// once and counted it once, as done; startBlocked's seeded line is no run of theirs.
func (scene *signalScene) wantRecordedOnce(t *testing.T, event string, ends int) {
	t.Helper()
	ended := func() (n int) {
		for _, row := range rowsOf(t, scene.logs, "debug.jsonl", "hook-end") {
			if strings.Contains(fmt.Sprint(row["msg"]), "hook."+event+" ") {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(time.Minute); ended() < ends; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d %s runs ended within a minute, want %d; missed.log %q", ended(), event, ends, scene.missedLines(t))
		}
	}
	if n := scene.lab.count("SELECT COUNT(*) FROM events WHERE event = ?1", event); n != 1 {
		t.Errorf("events holds %d %s rows, want 1", n, event)
	}
	if n := scene.lab.count("SELECT COALESCE(SUM(n), 0) FROM run_counts WHERE op = ?1 AND cause <> 'binary-missing'", "hook."+event); n != 1 {
		t.Errorf("run_counts holds %d runs of %s, want 1: %s", n, event, scene.lab.counts())
	}
	if n := scene.lab.count("SELECT COALESCE(SUM(n), 0) FROM run_counts WHERE op = ?1 AND outcome = 'done'", "hook."+event); n != 1 {
		t.Errorf("%d runs of %s ended done, want 1: %s", n, event, scene.lab.counts())
	}
}

// wantQuietExit checks the exit contract of every signalled run: exit 0 and
// nothing on stdout.
func wantQuietExit(t *testing.T, proc *hookProcess) {
	t.Helper()
	if code := proc.exit(t); code != 0 || proc.stdout.Len() != 0 {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 0 and an empty stdout", code, proc.stdout, proc.stderr)
	}
}

// holdStore takes the store's write lock through a second connection, so a
// hook's first write batch waits on the busy timeout until release.
func (scene *signalScene) holdStore(t *testing.T) (release func()) {
	t.Helper()
	store := scene.lab.db() // creates the schema
	conn, err := store.DB().Conn(scene.lab.ctx)
	if err != nil {
		t.Fatalf("take a connection: %v", err)
	}
	if _, err := conn.ExecContext(scene.lab.ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("take the store's write lock: %v", err)
	}
	return func() {
		if _, err := conn.ExecContext(scene.lab.ctx, "ROLLBACK"); err != nil {
			t.Errorf("release the store's write lock: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close the lock connection: %v", err)
		}
	}
}

// TestProcessSignalledHook drives the built binary under SIGTERM, SIGINT and
// SIGHUP: a hook a signal ends before its event is accounted for leaves one
// missed.log line, or, when it ends a turn or a chat, hands the event to a run
// of its own, which records it once; a run so started hands nothing over. One
// a signal ends after leaves no line, and every one exits 0 silently.
func TestProcessSignalledHook(t *testing.T) {
	// A run of the suite under nohup or a background shell hands its children SIGHUP or SIGINT already ignored,
	// which the hook keeps: the signal would end nothing. Catching them here starts every child at the default.
	inherited := make(chan os.Signal, 1)
	signal.Notify(inherited, syscall.SIGHUP, syscall.SIGINT)
	t.Cleanup(func() { signal.Stop(inherited) })
	ctx := t.Context()
	patientBinary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, patientBinary, patient)
	binary := patientBinary

	names := map[syscall.Signal]string{syscall.SIGTERM: "SIGTERM", syscall.SIGINT: "SIGINT", syscall.SIGHUP: "SIGHUP"}
	for _, run := range []struct {
		event string
		sig   syscall.Signal
	}{
		{"SessionEnd", syscall.SIGTERM}, {"SessionEnd", syscall.SIGHUP}, {"SessionEnd", syscall.SIGINT},
		{"Stop", syscall.SIGTERM}, {"SubagentStop", syscall.SIGTERM},
	} {
		t.Run(run.event+" stopped by "+names[run.sig]+" is recorded by a run of its own", func(t *testing.T) {
			scene := newSignalScene(t, patientBinary)
			release := scene.holdStore(t)
			proc := scene.startBlocked(t, exec.Command(scene.binary, "hook"), scene.payload(t, run.event))
			proc.signal(t, run.sig)
			wantQuietExit(t, proc)
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line: another run has the event", got)
			}
			held := scene.heldLines(t)
			if len(held) != 1 {
				t.Fatalf("held lines = %v, want one for the run started", held)
			}
			if file, err := os.Open(held[0]); err != nil {
				t.Fatal(err)
			} else {
				if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Errorf("flock of the held line = %v, want EWOULDBLOCK: the started run holds it", err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			release()
			scene.wantRecordedOnce(t, run.event, 1)
			for deadline := time.Now().Add(time.Minute); len(scene.heldLines(t)) != 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("held lines = %v a minute after the event was counted, want none", scene.heldLines(t))
				}
			}
		})
	}

	for _, run := range []struct {
		event, handedOver string // handedOver: the run is one a stopped run started
		sig               syscall.Signal
	}{
		{"PostToolUse", "", syscall.SIGTERM}, {"PostToolUse", "", syscall.SIGINT}, {"PostToolUse", "", syscall.SIGHUP},
		{"SessionEnd", "1790000000000", syscall.SIGTERM},
	} {
		name := names[run.sig]
		t.Run(run.event+" handed over "+strconv.FormatBool(run.handedOver != "")+" killed before recording by "+name, func(t *testing.T) {
			scene := newSignalScene(t, patientBinary)
			scene.env = append(scene.env, HandedOverEnv+"="+run.handedOver)
			payload := scene.payload(t, run.event)
			session, _ := payloadField(t, payload, "session_id").(string)
			if session == "" {
				t.Fatalf("the %s payload carries no session_id", run.event)
			}
			release := scene.holdStore(t)
			proc := scene.startBlocked(t, exec.Command(scene.binary, "hook"), payload)
			proc.signal(t, run.sig)
			wantQuietExit(t, proc)
			release()
			scene.wantTerminatedLine(t, proc, run.event, name, session)
			if n := scene.lab.count("SELECT COUNT(*) FROM events"); n != 0 {
				t.Errorf("events holds %d rows, want none for the killed run", n)
			}
		})
	}

	for sig, name := range map[syscall.Signal]string{syscall.SIGINT: "SIGINT", syscall.SIGHUP: "SIGHUP"} {
		t.Run(name+" ignored on entry stays ignored", func(t *testing.T) {
			scene := newSignalScene(t, patientBinary)
			release := scene.holdStore(t)
			proc := scene.startBlocked(t,
				exec.Command("/bin/sh", "-c", `trap '' HUP INT; exec "$0" hook`, scene.binary), scene.unfinishedStop(t))
			proc.signal(t, sig)
			release()
			wantQuietExit(t, proc)
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line: an ignored signal ends nothing", got)
			}
			if n := scene.lab.count("SELECT COUNT(*) FROM events"); n != 1 {
				t.Errorf("events holds %d rows, want the run's one: it finished despite the ignored %s", n, name)
			}
		})
	}

	t.Run("killed before decode", func(t *testing.T) {
		scene := newSignalScene(t, binary)
		proc := scene.startReading(t, exec.Command(scene.binary, "hook")) // stdin open
		proc.signal(t, syscall.SIGTERM)
		wantQuietExit(t, proc)
		scene.wantTerminatedLine(t, proc, "unknown", "SIGTERM", "")
	})

	t.Run("missed.log cannot be written", func(t *testing.T) {
		scene := newSignalScene(t, binary)
		if err := os.MkdirAll(paths.Missed(scene.logs), 0o700); err != nil { // a directory where the file goes
			t.Fatalf("make missed.log a directory: %v", err)
		}
		proc := scene.startReading(t, exec.Command(scene.binary, "hook"))
		proc.signal(t, syscall.SIGTERM)
		wantQuietExit(t, proc)
		if rows := rowsOf(t, scene.logs, "errors.jsonl", "append-missed"); len(rows) != 1 || !strings.Contains(fmt.Sprint(rows[0]["msg"]), "missed.log") {
			t.Errorf("append-missed rows = %v, want the failed append said once", rows)
		}
	})

	t.Run("log directory cannot be written", func(t *testing.T) {
		scene := newSignalScene(t, binary)
		parent := filepath.Join(scene.lab.root, "not-a-directory")
		if err := os.WriteFile(parent, nil, 0o644); err != nil {
			t.Fatalf("write %s: %v", parent, err)
		}
		// creating it fails whoever runs the test
		scene.env = append(scene.env, "PLUGIN_LOG_DIR="+filepath.Join(parent, "logs"))
		proc := scene.startReading(t, exec.Command(scene.binary, "hook"))
		proc.signal(t, syscall.SIGTERM)
		wantQuietExit(t, proc)
		if !strings.Contains(proc.stderr.String(), "\ncallmeter: append-missed: ") {
			t.Errorf("stderr = %q, want the outcome not written down said", proc.stderr)
		}
	})
}

// terminate starts the signal handler for sig as the binary does, in its own
// goroutine, and returns the channel its exit code arrives on.
func (lab *callmeterLab) terminate(state *terminationState, sig os.Signal, stderr io.Writer) <-chan int {
	codes := make(chan int, 1)
	lab.terminateWithExit(state, sig, stderr, func(code int) { codes <- code })
	return codes
}

func (lab *callmeterLab) terminateWithExit(state *terminationState, sig os.Signal, stderr io.Writer, exit func(int)) {
	signals := make(chan os.Signal, 1)
	signals <- sig
	go terminateOnSignal(lab.logged(stderr), signals, nil, state, exit)
}

// state is a run opened as Callmeter opens it, its log's screen stderr.
func (lab *callmeterLab) state(stderr io.Writer) *terminationState {
	files := lab.files()
	return &terminationState{run: outcome.Start(lab.logged(stderr), outcome.UnknownHook, outcome.IDs{},
		outcome.Files{Home: files.home, Logs: files.logs})}
}

// await returns the handler's exit code, failing when it does not exit.
func await(t *testing.T, codes <-chan int) int {
	t.Helper()
	code := <-codes
	return code
}

// feedWithState runs one payload as the binary does: a terminationState in the ctx.
func (lab *callmeterLab) feedWithState(state *terminationState, payload string) int {
	shared := filepath.Join(lab.home, ".claude")
	var stderr bytes.Buffer
	return runCallmeter(withTerminationState(lab.logged(&stderr), state), strings.NewReader(payload),
		lab.files(), lab.clock, callmeterSeat{dir: lab.seatDir, configDir: &shared}, mapEnv(lab.env))
}

// TestTerminationNotHandedOverSaysWhetherItStored: a turn's or chat's end a
// signal stops with no run to hand it to says so in its line when none of its
// rows were written, since recovery settles only a line that does not.
func TestTerminationNotHandedOverSaysWhetherItStored(t *testing.T) {
	for name, tc := range map[string]struct {
		stored bool
		reason string
	}{
		"nothing written": {false, "terminated by SIGTERM before storing"},
		"rows written":    {true, "terminated by SIGTERM"},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newSignalScene(t, "").lab
			lab.logDir = lab.logs()
			state := lab.state(io.Discard)
			state.run.Name("hook.SubagentStop", outcome.IDs{Session: "sess-1"}, pluginlog.Bound{})
			state.payload, state.stored = []byte("{}"), tc.stored
			if code := await(t, lab.terminate(state, syscall.SIGTERM, io.Discard)); code != 0 {
				t.Errorf("handler exit code = %d, want 0", code)
			}
			line, err := os.ReadFile(paths.Missed(lab.logs()))
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("\tSubagentStop\t%s (pid %d)\tsess-1\t\t\n", tc.reason, os.Getpid())
			if _, got, _ := strings.Cut(string(line), "\t"); "\t"+got != want {
				t.Errorf("missed.log = %q, want one line ending %q", line, want)
			}
		})
	}
}

// TestTerminationAfterRecordingWritesNoLine: a signal after the run's first
// batch committed, or its first fault row was written, ends the run with no
// missed line and the rows in place.
func TestTerminationAfterRecordingWritesNoLine(t *testing.T) {
	scene := newSignalScene(t, "")
	lab := scene.lab
	for name, run := range map[string]struct {
		payload string
		rows    string
		want    int
	}{
		"batch committed": {
			scene.payload(t, "PreToolUse"),
			"SELECT COUNT(*) FROM calls", 1,
		},
		"fault row written": {
			"not a hook payload",
			"SELECT COUNT(*) FROM faults WHERE stage = 'payload'", 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := lab.state(io.Discard)
			if code := lab.feedWithState(state, run.payload); code != 0 {
				t.Fatalf("run exit code = %d, want 0", code)
			}
			var stderr bytes.Buffer
			if code := await(t, lab.terminate(state, syscall.SIGTERM, &stderr)); code != 0 {
				t.Errorf("handler exit code = %d, want 0", code)
			}
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line for an event already accounted for", got)
			}
			if n := lab.count(run.rows); n != run.want {
				t.Errorf("%q = %d, want %d", run.rows, n, run.want)
			}
		})
	}
}

// TestTerminationBeforeRecordingWritesTheLine: a run with nothing accounted
// for leaves one line naming its event, `unknown` when the payload never
// decoded or its name would break the line, followed by the payload's session
// id as a fourth field, the wrapper's layout, so a killed SessionEnd names its
// session; a session id outside the field's alphabet is left out, never
// written to break the line. The log directory is created 0700 when absent.
func TestTerminationBeforeRecordingWritesTheLine(t *testing.T) {
	pid := fmt.Sprintf(" (pid %d)", os.Getpid())
	for name, run := range map[string]struct{ event, session, want string }{
		"decoded":                       {"Stop", "", "\tStop\tterminated by SIGINT" + pid + "\t\t\t\n"},
		"a SessionEnd with its session": {"SessionEnd", "sess_1.b-2", "\tSessionEnd\tterminated by SIGINT" + pid + "\tsess_1.b-2\t\t\n"},
		"a session with a tab":          {"SessionEnd", "sess\t1", "\tSessionEnd\tterminated by SIGINT" + pid + "\t\t\t\n"},
		"not decoded":                   {"", "", "\tunknown\tterminated by SIGINT" + pid + "\t\t\t\n"},
		"a name with a tab":             {"Pre\tToolUse", "sess-1", "\tunknown\tterminated by SIGINT" + pid + "\tsess-1\t\t\n"},
		"a name with a line feed":       {"Pre\nToolUse", "", "\tunknown\tterminated by SIGINT" + pid + "\t\t\t\n"},
	} {
		t.Run(name, func(t *testing.T) {
			scene := newSignalScene(t, "")
			var stderr bytes.Buffer
			state := scene.lab.state(&stderr)
			if run.event != "" {
				state.run.Name(outcome.OpOf(run.event), outcome.IDs{Session: run.session}, pluginlog.From(scene.lab.logged(&stderr)))
			}
			if code := await(t, scene.lab.terminate(state, syscall.SIGINT, &stderr)); code != 0 {
				t.Errorf("handler exit code = %d, want 0", code)
			}
			if got := scene.missedLines(t); !missedLine.MatchString(got) || !strings.HasSuffix(got, run.want) {
				t.Errorf("missed.log = %q, want one line ending %q", got, run.want)
			}
			info, err := os.Stat(scene.logs)
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Errorf("log directory = %v, %v; want it created 0700", info, err)
			}
			if stderr.Len() != 0 {
				t.Errorf("handler stderr = %q, want nothing said for a line that was written", stderr.String())
			}
		})
	}

	t.Run("store unreachable", func(t *testing.T) {
		scene := newSignalScene(t, "")
		lab := scene.lab
		parent := filepath.Join(lab.root, "not-a-directory")
		if err := os.WriteFile(parent, nil, 0o644); err != nil {
			t.Fatalf("write %s: %v", parent, err)
		}
		lab.storePath = filepath.Join(parent, "callmeter.db")
		state := lab.state(io.Discard)
		if code := lab.feedWithState(state, scene.payload(t, "PreToolUse")); code != 0 {
			t.Fatalf("run exit code = %d, want 0", code)
		}
		var stderr bytes.Buffer
		if code := await(t, lab.terminate(state, syscall.SIGHUP, &stderr)); code != 0 {
			t.Errorf("handler exit code = %d, want 0", code)
		}
		payload := scene.payload(t, "PreToolUse")
		session, _ := payloadField(t, payload, "session_id").(string)
		call, _ := payloadField(t, payload, "tool_use_id").(string)
		want := missedPattern("PreToolUse", outcome.StoreUnavailableReason+callmeter.StoreClassOpen, session, "", call)
		if got := scene.missedLines(t); session == "" || !want.MatchString(got) {
			t.Errorf("missed.log = %q, want the run's own line matching %s and none from the signal: that line accounts for the event", got, want)
		}
	})
}

type panicSignal struct{}

func (panicSignal) Signal()        {}
func (panicSignal) String() string { panic("boom") }

func TestSignalHandlerPanicKeepsTheCountedRule(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sig         os.Signal
		counted     bool
		panicAtExit bool
		unwritable  bool
		undecoded   bool
		wantReason  string
	}{
		{name: "before its line", sig: panicSignal{}, wantReason: outcome.PanicReason},
		{name: "before payload decoded", sig: panicSignal{}, undecoded: true, wantReason: outcome.PanicReason},
		{name: "unwritable missed log", sig: panicSignal{}, unwritable: true},
		{name: "after its line", sig: syscall.SIGTERM, panicAtExit: true, wantReason: outcome.TerminatedReason + "SIGTERM"},
		{name: "counted", sig: syscall.SIGTERM, counted: true, panicAtExit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newCallmeterLab(t)
			var stderr bytes.Buffer
			state := lab.state(&stderr)
			event, session := "SessionEnd", cmSessionB
			if tc.undecoded {
				event, session = "unknown", ""
			} else {
				log := pluginlog.From(lab.logged(&stderr)).Bind(session)
				state.run.Name(outcome.OpOf(event), outcome.IDs{Session: session}, log)
			}
			if tc.counted {
				state.run.Kept()
			}
			if tc.unwritable {
				if err := os.MkdirAll(lab.missed(), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			codes := make(chan int, 1)
			calls := 0
			lab.terminateWithExit(state, tc.sig, &stderr, func(code int) {
				if state.mu.TryLock() {
					state.mu.Unlock()
					t.Error("termination lock released before exit")
				}
				calls++
				if tc.panicAtExit && calls == 1 {
					panic("boom")
				}
				codes <- code
			})
			if code := await(t, codes); code != 0 {
				t.Errorf("handler exit code = %d, want 0", code)
			}
			missed, err := os.ReadFile(lab.missed())
			if tc.wantReason != "" {
				want := missedPattern(event, tc.wantReason, session, "", "")
				if err != nil || !want.Match(missed) {
					t.Errorf("missed.log has %d bytes (%v), want exactly one line for %s", len(missed), err, tc.wantReason)
				}
			} else if tc.unwritable {
				if err == nil {
					t.Error("missed.log directory unexpectedly readable as a file")
				}
			} else if !errors.Is(err, os.ErrNotExist) && (err != nil || len(missed) != 0) {
				t.Errorf("accounted panic left %d bytes in missed.log (%v)", len(missed), err)
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want nothing beside the rows", stderr.String())
			}
			rows := rowsOf(t, lab.logDir, "errors.jsonl", "hook-panic")
			if len(rows) != 1 || rows[0]["msg"] != "hook panic: boom" ||
				!strings.HasPrefix(fmt.Sprint(rows[0]["detail"].(map[string]any)["stack"]), "goroutine ") {
				t.Errorf("hook-panic rows = %v, want one with the value and its stack", rows)
			}
			rows = rowsOf(t, lab.logDir, "errors.jsonl", "append-missed")
			if tc.unwritable != (len(rows) == 1 && rows[0]["session"] == session) || (!tc.unwritable && len(rows) != 0) {
				t.Errorf("append-missed rows = %v, unwritable %t: want one naming the chat only then", rows, tc.unwritable)
			}
		})
	}
}

// TestTerminationWaitsOutAnInFlightCommit: a signal landing while the run's
// first batch holds the store's write lock waits for its outcome — committed,
// no line and the rows; failed, its store fault and no line.
func TestTerminationWaitsOutAnInFlightCommit(t *testing.T) {
	for _, failing := range []bool{false, true} {
		name := "the batch commits"
		if failing {
			name = "the batch fails"
		}
		t.Run(name, func(t *testing.T) {
			scene := newSignalScene(t, "")
			lab := scene.lab
			payload := scene.payload(t, "PreToolUse")
			// The batch holds the store's write lock, not waiting on it: a
			// trigger stalls its calls insert (callmeter_test_stall) and, when
			// failing, then refuses it.
			body := "SELECT callmeter_test_stall();"
			if failing {
				body += " SELECT RAISE(ABORT, 'refused by the test');"
			}
			if _, err := lab.db().DB().ExecContext(lab.ctx,
				"CREATE TRIGGER stall_calls BEFORE INSERT ON calls BEGIN "+body+" END"); err != nil {
				t.Fatalf("create the stalling trigger: %v", err)
			}
			stall := &batchStall{entered: make(chan struct{}), release: make(chan struct{})}
			currentStall.Store(stall)
			defer currentStall.Store(nil)
			state := lab.state(io.Discard)
			ran := make(chan int, 1)
			go func() { ran <- lab.feedWithState(state, payload) }()
			<-stall.entered

			var stderr bytes.Buffer
			codes := lab.terminate(state, syscall.SIGTERM, &stderr)
			select {
			case code := <-codes:
				t.Fatalf("the handler exited %d while the commit was in flight", code)
			case <-time.After(300 * time.Millisecond):
			}
			close(stall.release)
			if code := <-ran; code != 0 {
				t.Errorf("run exit code = %d, want 0", code)
			}
			if code := await(t, codes); code != 0 {
				t.Errorf("handler exit code = %d, want 0", code)
			}
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line: the commit's outcome accounts for the event", got)
			}
			calls := lab.count("SELECT COUNT(*) FROM calls")
			faults := lab.count("SELECT COUNT(*) FROM faults WHERE stage = ? AND error LIKE '%refused by the test%'", callmeter.StageStore)
			switch {
			case failing && (calls != 0 || faults != 1):
				t.Errorf("after a failed batch: %d calls, %d store faults; want 0 and 1", calls, faults)
			case !failing && (calls != 1 || faults != 0):
				t.Errorf("after a committed batch: %d calls, %d store faults; want 1 and 0", calls, faults)
			}
		})
	}
}

// holdStoreExclusive takes the whole store through a second connection in
// exclusive locking mode: the lock stays after the commit until the connection
// closes, and every other connection, even one that only opens, answers
// SQLITE_BUSY. The scene's own store handle stays unopened until the release.
func (scene *signalScene) holdStoreExclusive(t *testing.T) (release func()) {
	t.Helper()
	database, err := sqlitedb.OpenReadWrite(paths.Store(scene.home), time.Second)
	if err != nil {
		t.Fatalf("open the store to hold it: %v", err)
	}
	conn, err := database.Conn(scene.lab.ctx)
	if err != nil {
		t.Fatalf("take a connection: %v", err)
	}
	for _, statement := range []string{
		"PRAGMA locking_mode=EXCLUSIVE", "BEGIN EXCLUSIVE", "CREATE TABLE IF NOT EXISTS held_by_test (x TEXT)", "COMMIT",
	} {
		if _, err := conn.ExecContext(scene.lab.ctx, statement); err != nil {
			t.Fatalf("hold the store exclusively (%s): %v", statement, err)
		}
	}
	return func() {
		if err := errors.Join(conn.Close(), database.Close()); err != nil {
			t.Errorf("release the exclusive store: %v", err)
		}
	}
}

// TestProcessStoreBusySessionEndIsRecordedOnceTheStoreIsFree drives the built
// binary's SessionEnd against a store that stays locked: the hook gives up
// inside its event's timeout, exit 0 and a silent stdout, and the run it hands
// the event to records it when the store is free.
func TestProcessStoreBusySessionEndIsRecordedOnceTheStoreIsFree(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, binary)

	holds := map[string]func(*signalScene, *testing.T) func(){
		"exclusive":  (*signalScene).holdStoreExclusive,
		"write lock": (*signalScene).holdStore,
	}
	for name, hold := range holds {
		t.Run(name, func(t *testing.T) {
			scene := newSignalScene(t, binary)
			start, end := scene.payload(t, "SessionStart"), scene.payload(t, "SessionEnd")
			session, _ := payloadField(t, end, "session_id").(string)
			if session == "" || payloadField(t, start, "session_id") != session {
				t.Fatalf("the SessionStart and SessionEnd payloads must share a session_id; SessionEnd has %q", session)
			}
			wantQuietExit(t, scene.start(t, start)) // the sessions row exists before the store is held
			release := hold(scene, t)
			released := false
			defer func() {
				if !released {
					release()
				}
			}()

			// The store stays held, so the run ends only by giving up its own wait
			// (storeWait, held inside the hook's timeout by its own test).
			proc := scene.start(t, end)
			wantQuietExit(t, proc)
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line: another run has the event", got)
			}
			if rows := rowsOf(t, scene.logs, "errors.jsonl", "store-busy-gave-up"); len(rows) != 0 {
				t.Errorf("store-busy-gave-up rows = %v, want none: nothing is lost", rows)
			}

			release()
			released = true
			scene.wantRecordedOnce(t, callmeter.EventSessionEnd, 2) // the run that gave up ended too
			reason := payloadField(t, end, "reason")
			if got := scene.lab.row("SELECT end_reason FROM sessions WHERE session_id = ?1", session)["end_reason"]; got != reason {
				t.Errorf("sessions.end_reason = %q, want the payload's %q", got, reason)
			}
		})
	}
}

// TestProcessStoreBusyGiveUpIsAnError: a hook that gives up on a locked store
// lost its event: one store-busy-gave-up error row, and, when its missed.log
// line cannot be appended, one more saying the loss went uncounted.
func TestProcessStoreBusyGiveUpIsAnError(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, binary)

	for _, queued := range []bool{true, false} {
		t.Run(fmt.Sprintf("queued=%t", queued), func(t *testing.T) {
			scene := newSignalScene(t, binary)
			start := scene.payload(t, "SessionStart")
			wantQuietExit(t, scene.start(t, start))
			unwritten := 0
			if !queued {
				unwritten = 1
				if err := os.MkdirAll(paths.Missed(scene.logs), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			release := scene.holdStoreExclusive(t)
			defer release()
			wantQuietExit(t, scene.start(t, start))
			for event, want := range map[string]int{"store-busy-gave-up": 1, "append-missed": unwritten} {
				if rows := rowsOf(t, scene.logs, "errors.jsonl", event); len(rows) != want {
					t.Errorf("%s rows = %v, want %d", event, rows, want)
				}
			}
		})
	}
}

// TestIngestCommitWaitsForTheTerminationHold: the hook's missed.log ingest
// commits and moves its claim under the signal state's lock, so a signal
// handler holding it (about to exit) never sees faults committed whose claim
// is still in place for the next run to ingest again. The payload does not
// decode, so the run takes the lock first at its ingest, not to name itself.
func TestIngestCommitWaitsForTheTerminationHold(t *testing.T) {
	scene := newSignalScene(t, "")
	lab := scene.lab
	payload := "not a hook payload"
	lab.count("SELECT COUNT(*) FROM faults") // the store exists before the run
	if err := os.MkdirAll(filepath.Dir(lab.missed()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lab.missed(), []byte("1790000001\tStop\tbinary exited 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := lab.state(io.Discard)
	state.mu.Lock() // the signal handler, deciding
	ran := make(chan int, 1)
	go func() { ran <- lab.feedWithState(state, payload) }()
	time.Sleep(300 * time.Millisecond)
	if n := lab.count("SELECT COUNT(*) FROM faults WHERE stage = 'binary'"); n != 0 {
		t.Errorf("binary faults committed while the handler held the lock = %d, want 0", n)
	}
	state.mu.Unlock()
	if code := <-ran; code != 0 {
		t.Errorf("run exit code = %d, want 0", code)
	}
	if n := lab.count("SELECT COUNT(*) FROM faults WHERE stage = 'binary'"); n != 1 {
		t.Errorf("binary faults after the run = %d, want 1", n)
	}
}

// TestProcessSignalOnABusyStoreBeatsTheKill drives Claude Code's cancel of an
// async hook into a PostToolUse waiting on a write-locked store, with a binary
// whose wait never gives up: the run ends only because the wait gives way to
// the signal, exit 0 with its `terminated by SIGTERM` line, and no row is
// written for it, even once the store frees.
func TestProcessSignalOnABusyStoreBeatsTheKill(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, binary, patient)
	scene := newSignalScene(t, binary)
	payload := scene.payload(t, "PostToolUse")
	session, _ := payloadField(t, payload, "session_id").(string)
	id, _ := payloadField(t, payload, "tool_use_id").(string)
	release := scene.holdStore(t)
	proc := scene.startBlocked(t, exec.Command(scene.binary, "hook"), payload)
	proc.signal(t, syscall.SIGTERM)
	wantQuietExit(t, proc)
	scene.wantTerminatedLine(t, proc, "PostToolUse", "SIGTERM", session)
	release()
	if n := scene.lab.count("SELECT COUNT(*) FROM calls WHERE tool_use_id = ?", id); n != 0 {
		t.Errorf("calls holds %d rows for %s, want none: the run gave its batch up at the signal", n, id)
	}
}

// asyncLockHold is how long TestProcessAsyncHooksOutwaitALongWriteLock holds the
// store's write lock: past callmeter.BusyTimeout, which an async hook used to
// give up at.
const asyncLockHold = callmeter.BusyTimeout + 1500*time.Millisecond

// TestProcessAsyncHooksOutwaitALongWriteLock: async hooks started while a
// writer holds the store's write lock past callmeter.BusyTimeout (a report's
// write transaction on a large store) wait it out. Once the lock frees every
// process has exited 0 with nothing on stdout, recorded its event, and left
// neither a `terminated by store busy` line in missed.log nor a
// failure on stderr (the store-busy-gave-up row's source).
func TestProcessAsyncHooksOutwaitALongWriteLock(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, binary)
	scene := newSignalScene(t, binary)
	events := []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "PostToolBatch"}
	release := scene.holdStore(t)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	var procs []*hookProcess
	for _, event := range events {
		procs = append(procs, scene.start(t, scene.payload(t, event)))
	}
	time.Sleep(asyncLockHold)
	release()
	released = true
	for i, proc := range procs {
		t.Run(events[i], func(t *testing.T) { wantQuietExit(t, proc) })
	}
	if got := scene.missedLines(t); got != "" {
		t.Errorf("missed.log = %q, want none: no async hook gave its event up", got)
	}
	for i, proc := range procs {
		if proc.stderr.Len() != 0 {
			t.Errorf("%s said on stderr: %q", events[i], proc.stderr)
		}
	}
	for table, event := range map[string]string{"calls": "", "events": "UserPromptSubmit"} {
		query := "SELECT COUNT(*) FROM " + table
		if event != "" {
			query += " WHERE event = '" + event + "'"
		}
		if n := scene.lab.count(query); n == 0 {
			t.Errorf("%s holds no row after the lock freed", table)
		}
	}
	if n := scene.lab.count("SELECT COUNT(*) FROM faults WHERE stage IN ('store', 'terminated')"); n != 0 {
		t.Errorf("%d store or terminated faults:\n%s", n, strings.Join(scene.lab.dump()["faults"], "\n"))
	}
}

// batchStall is the gate of callmeter_test_stall, a SQL function a test's
// trigger calls inside a run's batch: with no gate it returns at once,
// otherwise it closes entered once and returns when release closes.
type batchStall struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

var currentStall atomic.Pointer[batchStall]

func init() {
	sqlite.MustRegisterScalarFunction("callmeter_test_stall", 0,
		func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			if stall := currentStall.Load(); stall != nil {
				stall.once.Do(func() { close(stall.entered) })
				<-stall.release
			}
			return nil, nil
		})
}

// TestTerminationHoldIsNotTakenAcrossABusyWait: a run whose batch or fault row
// waits on a write-locked store holds nothing the signal handler waits on, so
// a signal during that wait is decided at once; once the store frees, the run
// records as usual.
func TestTerminationHoldIsNotTakenAcrossABusyWait(t *testing.T) {
	for _, tc := range []struct {
		name, event string // event "" feeds an undecodable payload, which faults
		want        string
	}{
		{"a batch", "PreToolUse", "SELECT COUNT(*) FROM calls"},
		{"a fault", "", "SELECT COUNT(*) FROM faults WHERE stage = '" + callmeter.StagePayload + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scene := newSignalScene(t, "")
			lab := scene.lab
			payload := "not a hook payload"
			if tc.event != "" {
				payload = scene.payload(t, tc.event)
			}
			release := scene.holdStore(t)
			state := lab.state(io.Discard)
			ran := make(chan int, 1)
			go func() { ran <- lab.feedWithState(state, payload) }()
			// Inside the wait of both: an undecodable payload's is 0.8 s.
			time.Sleep(200 * time.Millisecond)
			// The store stays held and the run's wait never ends before release:
			// a hold kept across it blocks this for good.
			state.mu.Lock()
			state.mu.Unlock()
			release()
			if code := <-ran; code != 0 {
				t.Errorf("run exit code = %d, want 0", code)
			}
			if n := lab.count(tc.want); n != 1 {
				t.Errorf("%s = %d after the store freed, want 1", tc.want, n)
			}
			if got := scene.missedLines(t); got != "" {
				t.Errorf("missed.log = %q, want no line for a run that recorded", got)
			}
		})
	}
}

// TestTerminationHoldIsNotKeptFromAFailedBatchIntoItsFaultsWait: a batch that
// held the store's write lock and failed lets the signal handler go before its
// fault row waits on a store another writer took meanwhile, so a signal during
// that wait is decided at once; once the store frees, the fault row lands.
func TestTerminationHoldIsNotKeptFromAFailedBatchIntoItsFaultsWait(t *testing.T) {
	scene := newSignalScene(t, "")
	lab := scene.lab
	payload := scene.payload(t, "PreToolUse")
	if _, err := lab.db().DB().ExecContext(lab.ctx, "CREATE TRIGGER stall_calls BEFORE INSERT ON calls BEGIN "+
		"SELECT RAISE(ABORT, 'refused by the test'); END"); err != nil {
		t.Fatalf("create the refusing trigger: %v", err)
	}
	competitor, err := sqlitedb.OpenReadWrite(paths.Store(scene.home), 0)
	if err != nil {
		t.Fatalf("open the competing writer: %v", err)
	}
	defer func() {
		if err := competitor.Close(); err != nil {
			t.Errorf("close the competing writer: %v", err)
		}
	}()
	conn, err := competitor.Conn(lab.ctx)
	if err != nil {
		t.Fatalf("take a connection: %v", err)
	}
	defer func() { _ = conn.Close() }()

	grabbed := make(chan error, 1)
	var once sync.Once
	stderr := writerFunc(func(data []byte) (int, error) {
		if strings.Contains(string(data), "refused by the test") {
			once.Do(func() {
				_, err := conn.ExecContext(lab.ctx, "BEGIN IMMEDIATE")
				grabbed <- err
			})
		}
		return len(data), nil
	})
	state := lab.state(io.Discard)
	ran := make(chan int, 1)
	go func() {
		shared := filepath.Join(lab.home, ".claude")
		// No log directory: every error row goes to the screen, where stderr meets it.
		ctx := pluginlog.With(lab.ctx, pluginlog.New("callmeter", "", "", stderr, nil).Bind(""))
		ran <- runCallmeter(withTerminationState(ctx, state), strings.NewReader(payload),
			lab.files(), lab.clock, callmeterSeat{dir: lab.seatDir, configDir: &shared}, mapEnv(lab.env))
	}()
	if err := <-grabbed; err != nil {
		t.Fatalf("take the store the failed batch freed: %v", err)
	}
	// The run's wait never ends here: a hold kept across it blocks this for good.
	state.mu.Lock()
	state.mu.Unlock()
	for range 30 {
		if !state.mu.TryLock() {
			t.Error("the run took the signal state's lock again during its fault's wait on the busy store")
			break
		}
		state.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := conn.ExecContext(lab.ctx, "ROLLBACK"); err != nil {
		t.Fatalf("release the store: %v", err)
	}
	if code := <-ran; code != 0 {
		t.Errorf("run exit code = %d, want 0", code)
	}
	if n := lab.count("SELECT COUNT(*) FROM faults WHERE stage = ? AND error LIKE '%refused by the test%'", callmeter.StageStore); n != 1 {
		t.Errorf("store faults of the refused batch = %d, want 1", n)
	}
	if got := scene.missedLines(t); got != "" {
		t.Errorf("missed.log = %q, want no line: the fault row accounts for the event", got)
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(data []byte) (int, error) { return w(data) }

// The archive trigger holds phase 1 open while a real SessionEnd writes the
// main WAL. This makes overlap observable even on a fast host.
func TestProcessPruneLetsASessionEndLand(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "callmeter")
	buildCallmeter(ctx, t, binary)
	scene := newSignalScene(t, binary)
	wantQuietExit(t, scene.start(t, scene.payload(t, "SessionStart")))
	store := scene.lab.db()
	cutoff := time.Now().Add(-24 * time.Hour)
	// Create the archive through the production path before installing its gate.
	if _, err := store.DB().Exec("INSERT INTO calls (tool_use_id, ts) VALUES ('archive-init', ?)", cutoff.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Prune(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		"INSERT INTO calls (tool_use_id, ts, tool) SELECT 'call-' || n, ?1, 'Bash' FROM rows",
		"INSERT INTO requests (request_id, ts) SELECT 'request-' || n, ?1 FROM rows",
		"INSERT INTO events (event_id, ts, event) SELECT 'event-' || n, ?1, 'Notification' FROM rows",
		"INSERT INTO turns (event_id, ts, event) SELECT 'turn-' || n, ?1, 'Stop' FROM rows",
		"INSERT INTO sessions (session_id, first_ts, last_ts) SELECT 'session-' || n, ?1, ?1 FROM rows",
	} {
		if _, err := tx.ExecContext(ctx, "WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n < 10000) "+statement, cutoff.Add(-time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	archive, err := sqlitedb.OpenReadWrite(filepath.Join(filepath.Dir(scene.lab.storePath), callmeter.ArchiveFile), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Exec("CREATE TRIGGER pause_archive AFTER INSERT ON calls BEGIN SELECT callmeter_test_stall(); END"); err != nil {
		archive.Close()
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	stall := &batchStall{entered: make(chan struct{}), release: make(chan struct{})}
	currentStall.Store(stall)
	defer currentStall.Store(nil)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stall.release) }) }
	defer release()
	type pruneResult struct {
		removed int64
		err     error
	}
	done := make(chan pruneResult, 1)
	started := time.Now()
	go func() { n, err := store.Prune(ctx, cutoff); done <- pruneResult{n, err} }()
	select {
	case <-stall.entered:
	case result := <-done:
		t.Fatalf("prune ended before the archive gate: %v", result.err)
	}
	proc := scene.start(t, scene.payload(t, "SessionEnd"))
	wantQuietExit(t, proc)
	probe, err := sqlitedb.OpenReadWrite(scene.lab.storePath, 0)
	if err != nil {
		release()
		<-done
		t.Fatal(err)
	}
	var events int
	err = probe.QueryRow("SELECT COUNT(*) FROM events WHERE event = ?", callmeter.EventSessionEnd).Scan(&events)
	probe.Close()
	if err != nil {
		t.Errorf("read live SessionEnd events: %v", err)
	}
	if events != 1 {
		t.Errorf("SessionEnd events during archive = %d, want 1", events)
	}
	if n := len(scene.missedLines(t)); n != 0 {
		t.Errorf("missed.log holds %d bytes, want none", n)
	}
	t.Logf("archive held open for hook observation: %v; hook elapsed %v", time.Since(started), time.Since(proc.started))
	release()
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.removed < 50000 {
		t.Errorf("prune removed %d, want at least the 50000 seeded expired rows", result.removed)
	}
	if got := scene.lab.count("SELECT COUNT(*) FROM events WHERE event = ?", callmeter.EventSessionEnd); got != 1 {
		t.Errorf("SessionEnd events after prune = %d, want 1", got)
	}
}
