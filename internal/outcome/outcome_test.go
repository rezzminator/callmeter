package outcome_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
)

var root = filepath.Join("..", "..")

// began is a run's start in every test here, 30 minutes into its hour.
var began = time.Date(2026, 11, 1, 12, 30, 0, 0, time.UTC)

// TestEveryEntryHasAnOutcome: every hook event the plugin registers, every
// command main.go's switch answers and every report topic is an operation, or
// a command named as uncounted; and no operation names an entry that is gone.
func TestEveryEntryHasAnOutcome(t *testing.T) {
	want := map[string]bool{outcome.UnknownHook: true, "report.unknown": true}
	raw, err := os.ReadFile(filepath.Join(root, "plugins", "callmeter", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registered struct {
		Hooks map[string][]struct{ Hooks []struct{ Args []string } }
	}
	if err := json.Unmarshal(raw, &registered); err != nil || len(registered.Hooks) == 0 {
		t.Fatalf("hooks.json names %d events, %v", len(registered.Hooks), err)
	}
	commands := mainCommands(t)
	for event, groups := range registered.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				if len(hook.Args) == 0 || !slices.ContainsFunc(commands, func(names []string) bool { return slices.Contains(names, hook.Args[0]) }) {
					t.Errorf("%s runs %q, a command main.go does not answer", event, hook.Args)
				} else if hook.Args[0] == "hook" {
					want["hook."+event] = true
				}
			}
		}
	}
	topics := strings.Split(regexp.MustCompile(`report \{([^}]+)\}`).FindStringSubmatch(command.Usage)[1], "|")
	for _, topic := range topics {
		if got := command.Topic([]string{"report", topic}); got != topic {
			t.Errorf("the usage names the topic %q, the command knows it as %q", topic, got)
		}
		want["report."+topic] = true
	}
	for _, names := range commands {
		if names[0] == "hook" || names[0] == "report" { // counted by event and by topic
			continue
		}
		if outcome.Uncounted[names[0]] == "" {
			want[names[0]] = true
		}
	}
	for op := range want {
		if outcome.Ops[op] == "" {
			t.Errorf("%s has no operation in outcome.Ops, or one with no watch row", op)
		}
	}
	for op := range outcome.Ops {
		if !want[op] {
			t.Errorf("outcome.Ops holds %s, which no hook, command or topic runs", op)
		}
	}
}

// mainCommands are the names of each case of the switch over args[0] in
// cmd/callmeter/main.go.
func mainCommands(t *testing.T) (commands [][]string) {
	t.Helper()
	path := filepath.Join(root, "cmd", "callmeter", "main.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(node ast.Node) bool {
		sw, ok := node.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		index, ok := sw.Tag.(*ast.IndexExpr)
		if !ok {
			return true
		}
		if name, ok := index.X.(*ast.Ident); !ok || name.Name != "args" {
			return true
		}
		for _, stmt := range sw.Body.List {
			var names []string
			for _, expr := range stmt.(*ast.CaseClause).List {
				literal, ok := expr.(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s: a command's case is no string literal", path)
				}
				name, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				names = append(names, name)
			}
			if len(names) > 0 {
				commands = append(commands, names)
			}
		}
		return true
	})
	if len(commands) == 0 {
		t.Fatalf("%s holds no switch over args[0]", path)
	}
	return commands
}

// scene is one run of hook.PostToolUse over a store of its own.
type scene struct {
	t     *testing.T
	ctx   context.Context
	store *callmeter.Store
	clock *clock.Fake
	files outcome.Files
	run   *outcome.Run
}

var ids = outcome.IDs{Session: "s-1", Agent: "a-1", Call: "toolu_1"}

func newScene(t *testing.T) *scene {
	t.Helper()
	home := t.TempDir()
	store, err := callmeter.OpenDB(t.Context(), filepath.Join(home, "callmeter.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	s := &scene{t: t, ctx: t.Context(), store: store, clock: clock.NewFake(began)}
	s.files = outcome.Files{Home: home, Logs: filepath.Join(home, "logs"), Clock: s.clock}
	s.run = outcome.Start(s.ctx, "hook.PostToolUse", ids, s.files)
	return s
}

var errRolledBack = errors.New("rolled back")

// end ends the run in a transaction that fails with fail.
func (s *scene) end(word outcome.Word, cause outcome.Cause, fail error) {
	s.t.Helper()
	err := s.store.Batch(s.ctx, func(tx *callmeter.Tx) error {
		if err := s.run.End(s.ctx, tx, word, cause); err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) {
		s.t.Fatalf("Batch = %v, want %v", err, fail)
	}
	if fail == nil {
		s.run.Committed()
	}
}

// counts is run_counts, one `op outcome/cause n ms_sum ms_max` a row.
func (s *scene) counts() (rows []string) {
	s.t.Helper()
	found, err := s.store.DB().QueryContext(s.ctx, "SELECT op, outcome, cause, n, ms_sum, ms_max FROM run_counts ORDER BY op, outcome, cause")
	if err != nil {
		s.t.Fatal(err)
	}
	defer found.Close()
	for found.Next() {
		var op, word, cause string
		var n, sum, longest int64
		if err := found.Scan(&op, &word, &cause, &n, &sum, &longest); err != nil {
			s.t.Fatal(err)
		}
		rows = append(rows, fmt.Sprintf("%s %s/%s %d %d %d", op, word, cause, n, sum, longest))
	}
	if err := found.Err(); err != nil {
		s.t.Fatal(err)
	}
	return rows
}

// lines are the lines of missed.log.
func (s *scene) lines() []string {
	s.t.Helper()
	raw, err := os.ReadFile(outcome.MissedPath(s.files.Logs))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// TestARunCountsOnce: whatever a run does before it closes, one outcome of it
// is counted, in the store or as a line of missed.log.
func TestARunCountsOnce(t *testing.T) {
	line := func(reason string) []string {
		return []string{fmt.Sprintf("+%d\tPostToolUse\t%s (pid %d)\ts-1\ta-1\ttoolu_1", began.Unix(), reason, os.Getpid())}
	}
	for _, tc := range []struct {
		name          string
		do            func(s *scene)
		counts, lines []string
	}{
		{"ended in two transactions", func(s *scene) {
			s.clock.Advance(20 * time.Millisecond)
			s.end(outcome.Done, outcome.Stored, nil)
			s.clock.Advance(30 * time.Millisecond)
			s.end(outcome.Done, outcome.Stored, nil)
		}, []string{"hook.PostToolUse done/stored 1 50 50"}, nil},
		{"ended with another verdict", func(s *scene) {
			s.end(outcome.Done, outcome.Stored, nil)
			s.clock.Advance(40 * time.Millisecond)
			s.end(outcome.Cut, outcome.BudgetSpent, nil)
		}, []string{"hook.PostToolUse cut/budget-spent 1 40 40"}, nil},
		{"rolled back, then missed", func(s *scene) {
			s.end(outcome.Done, outcome.Stored, errRolledBack)
			_ = s.run.Missed(outcome.Failed, outcome.StoreBusy)
		}, nil, line("terminated by store busy")},
		{"missed twice", func(s *scene) {
			_ = s.run.Missed(outcome.Cut, outcome.Signal, "terminated by SIGTERM")
			_ = s.run.Missed(outcome.Failed, outcome.Panic)
		}, nil, line("terminated by SIGTERM")},
		{"missed, then ended", func(s *scene) {
			_ = s.run.Missed(outcome.Failed, outcome.Panic)
			s.end(outcome.Done, outcome.Stored, nil)
		}, nil, line("panic")},
		{"ended, then missed", func(s *scene) {
			s.end(outcome.Done, outcome.NothingOwed, nil)
			_ = s.run.Missed(outcome.Failed, outcome.Panic)
		}, []string{"hook.PostToolUse done/nothing-owed 1 0 0"}, nil},
		{"never ended", func(*scene) {}, nil, line("failed: unnamed")},
		{"kept for a later run", func(s *scene) { s.run.Kept() }, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScene(t)
			tc.do(s)
			s.run.Close()
			if got := s.counts(); !slices.Equal(got, tc.counts) {
				t.Errorf("run_counts = %q, want %q", got, tc.counts)
			}
			if got := s.lines(); !slices.Equal(got, tc.lines) {
				t.Errorf("missed.log = %q, want %q", got, tc.lines)
			}
			raised, _, err := outcome.Raised(s.files.Logs)
			if err != nil || raised != int64(len(tc.lines)) {
				t.Errorf("missed.count = %d, %v, want %d", raised, err, len(tc.lines))
			}
		})
	}
}

// TestALossReadsBackFromItsLine: the word and cause a run is missed with are
// the ones the next run reads out of its line.
func TestALossReadsBackFromItsLine(t *testing.T) {
	for _, tc := range []struct {
		word   outcome.Word
		cause  outcome.Cause
		reason string
	}{
		{outcome.Failed, outcome.StoreBusy, ""}, {outcome.Failed, outcome.Panic, ""}, {outcome.Failed, outcome.StoreFull, ""},
		{outcome.Failed, outcome.StoreFull, "store unavailable: full"}, {outcome.Failed, outcome.StoreCorrupt, "store unavailable: corrupt"},
		{outcome.Failed, outcome.Schema, "store unavailable: newer schema"}, {outcome.Failed, outcome.StoreIO, "store unavailable: readonly"},
		{outcome.Cut, outcome.Signal, "terminated by SIGHUP"}, {outcome.Cut, outcome.BudgetSpent, ""},
		{outcome.Done, outcome.Answered, ""}, {outcome.Refused, outcome.UnknownTopic, ""},
	} {
		s := newScene(t)
		if err := s.run.Missed(tc.word, tc.cause, tc.reason); err != nil {
			t.Fatal(err)
		}
		text := s.lines()[0]
		line, ok := outcome.ParseLine(text)
		word, cause := line.Verdict()
		if !ok || word != tc.word || cause != tc.cause || line.IDs != ids || line.Event != "PostToolUse" || line.TS != began.UnixMilli() || !line.Raised || line.Torn {
			t.Errorf("%q reads as %+v, %s/%s, %v; want %s/%s with its ids", text, line, word, cause, ok, tc.word, tc.cause)
		}
	}
}

// TestParseLineOfOtherWriters: a line cut short, an older binary's and the
// wrapper's.
func TestParseLineOfOtherWriters(t *testing.T) {
	for _, tc := range []struct {
		text string
		want outcome.Line
		ok   bool
		end  string // the verdict of a line that is read
	}{
		{"+1700000000\tStop\tdownload failed (pid 7)\ts-1\t\t", outcome.Line{TS: 1700000000000, Event: "Stop", Reason: "download failed (pid 7)", IDs: outcome.IDs{Session: "s-1"}, Raised: true}, true, "failed/binary-missing"},
		{"+1700000000\tStop\tkilled by signal (pid 7)\t\t\t", outcome.Line{TS: 1700000000000, Event: "Stop", Reason: "killed by signal (pid 7)", Raised: true}, true, "cut/signal"},
		{"+1700000000\tStop\tterminated by SIGTERM (pid 7)\ts-", outcome.Line{TS: 1700000000000, Event: "Stop", Reason: "terminated by SIGTERM (pid 7)", Raised: true, Torn: true}, true, "failed/unnamed"},
		{"+1700000000\tSto", outcome.Line{TS: 1700000000000, Raised: true, Torn: true}, false, ""},
		{"+17", outcome.Line{Raised: true, Torn: true}, false, ""},
		{"1700000000\tStop\tterminated by SIGTERM (pid 7)\ts-1", outcome.Line{TS: 1700000000000, Event: "Stop", Reason: "terminated by SIGTERM (pid 7)", IDs: outcome.IDs{Session: "s-1"}}, true, "cut/signal"},
		{"1700000000\tStop\ttwo\twords here", outcome.Line{TS: 1700000000000, Event: "Stop", Reason: "two\twords here"}, true, "failed/binary-missing"},
		{"not a line", outcome.Line{}, false, ""},
		{"", outcome.Line{}, false, ""},
	} {
		got, ok := outcome.ParseLine(tc.text)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseLine(%q) = %+v, %v; want %+v, %v", tc.text, got, ok, tc.want, tc.ok)
		}
		if word, cause := got.Verdict(); ok && string(word)+"/"+string(cause) != tc.end {
			t.Errorf("%q ended %s/%s, want %s", tc.text, word, cause, tc.end)
		}
	}
}

// TestMissedCountNeverChangesSize: raising it on a full disk takes no new
// space; a file that holds no numbers is an error, never zero losses.
func TestMissedCountNeverChangesSize(t *testing.T) {
	s := newScene(t)
	path := outcome.CountPath(s.files.Logs)
	for want := int64(0); want < 3; want++ {
		raised, _, err := outcome.Raised(s.files.Logs)
		if err != nil || raised != want {
			t.Fatalf("Raised = %d, %v, want %d", raised, err, want)
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() != 8192 || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s = %v, %v, want 8192 bytes, mode 600", path, info, err)
		}
		if err := outcome.Start(s.ctx, "meter", outcome.IDs{}, s.files).Missed(outcome.Failed, outcome.StoreBusy); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, _, err := outcome.Raised(s.files.Logs); err == nil {
		t.Errorf("Raised over an emptied count = %d and no error", n)
	}
	if err := os.WriteFile(path, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, _, err := outcome.Raised(s.files.Logs); err == nil {
		t.Errorf("Raised over garbage = %d and no error", n)
	}
}

// TestHeartbeat: a commit makes the file, moves its time at most once a minute
// and leaves the state in it to its writer.
func TestHeartbeat(t *testing.T) {
	s := newScene(t)
	path := outcome.HeartbeatPath(s.files.Home)
	for i, step := range []struct {
		after time.Duration
		state string
		want  time.Time
	}{
		{0, "ok\n", began},
		{59 * time.Second, "disk-nearly-full\n", began},
		{time.Second, "disk-nearly-full\n", began.Add(time.Minute)},
	} {
		s.clock.Advance(step.after)
		s.end(outcome.Done, outcome.Stored, nil)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		state, err := os.ReadFile(path)
		if err != nil || string(state) != step.state || !info.ModTime().Equal(step.want) {
			t.Errorf("step %d: %s = %q at %v, %v; want %q at %v", i, path, state, info.ModTime().UTC(), err, step.state, step.want)
		}
		if i == 0 {
			if err := errors.Join(os.WriteFile(path, []byte("disk-nearly-full\n"), 0o600), os.Chtimes(path, began, began)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestEndTakesTheLongestHold: a run's count holds how long its transaction had
// the write lock when it ended.
func TestEndTakesTheLongestHold(t *testing.T) {
	s := newScene(t)
	const held = 3 * time.Millisecond
	if err := s.store.Batch(s.ctx, func(tx *callmeter.Tx) error {
		for since := time.Now(); time.Since(since) <= held; {
			time.Sleep(time.Millisecond)
		}
		return s.run.End(s.ctx, tx, outcome.Done, outcome.Stored)
	}); err != nil {
		t.Fatal(err)
	}
	var hold int64
	if err := s.store.DB().QueryRowContext(s.ctx, "SELECT hold_ms_max FROM run_counts").Scan(&hold); err != nil || hold < held.Milliseconds() {
		t.Errorf("hold_ms_max = %d, %v, want at least %d", hold, err, held.Milliseconds())
	}
}
