package wrappertest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
)

// buildReal builds the command at pkg, relative to the module's root.
func buildReal(t *testing.T, pkg string, flags ...string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "callmeter")
	cmd := exec.Command("go", append(append([]string{"build"}, flags...), "-o", binary, pkg)...)
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v: %s", pkg, err, out)
	}
	return binary
}

// recorded is the first payload of event Claude Code sent in the recorded
// session S2, of a sub-agent when agent says so, with the command text added.
func recorded(t *testing.T, event string, agent bool, command string) (payload string, ids outcome.IDs) {
	t.Helper()
	path := filepath.Join("..", "hookentry", "testdata", "gym", "S2", "payloads.jsonl")
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var fields map[string]any
		if err := json.Unmarshal(lines.Bytes(), &fields); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		id := func(name string) string { text, _ := fields[name].(string); return text }
		if id("hook_event_name") != event || (id("agent_id") != "") != agent {
			continue
		}
		if command != "" {
			fields["tool_name"], fields["tool_input"] = "Bash", map[string]any{"command": command}
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), outcome.IDs{Session: id("session_id"), Agent: id("agent_id"), Call: id("tool_use_id")}
	}
	t.Fatalf("%s holds no %s payload (sub-agent %v), %v", path, event, agent, lines.Err())
	return "", outcome.IDs{}
}

// TestEveryLossIsCountedOnce drives recorded payloads through the shipped
// wrapper and the real binary: a hook whose event is lost, for each way to
// lose one, is one counted run of the store the next healthy hook opens, with
// its cause and the ids of what was lost.
func TestEveryLossIsCountedOnce(t *testing.T) {
	binary := buildReal(t, "./cmd/callmeter")
	patient := buildReal(t, "./cmd/callmeter", "-ldflags=-X github.com/rezzminator/callmeter/internal/clock.boundFloorText=1h")
	fullDisk := buildReal(t, "./internal/wrappertest/testdata/fulldisk")
	endPayload, endIDs := recorded(t, "SessionEnd", false, "")
	callPayload, callIDs := recorded(t, "PostToolUse", true, "")
	bigPayload, bigIDs := recorded(t, "PostToolUse", true, "printf "+strings.Repeat("0123456789", 2000))
	startPayload, _ := recorded(t, "SessionStart", false, "")
	promptPayload, _ := recorded(t, "UserPromptSubmit", false, "")

	silent := func(t *testing.T, res result) {
		t.Helper()
		if res.code != 0 || res.stdout != "" {
			t.Errorf("a hook ended exit %d, stdout %q, stderr %q; want exit 0 and an empty stdout", res.code, res.stdout, res.stderr)
		}
	}
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, r *rig)
		want string // `op outcome/cause n`
		ids  outcome.IDs
	}{
		{"the store held past the wait", func(t *testing.T, r *rig) {
			release := r.holdStore(t)
			silent(t, r.run(endPayload, []string{"CALLMETER_BIN=" + binary}, "hook"))
			release()
		}, "hook.SessionEnd failed/store-busy 1", endIDs},
		{"the store's folder without write permission", func(t *testing.T, r *rig) {
			r.chmodHome(t, 0o500)
			silent(t, r.run(callPayload, []string{"CALLMETER_BIN=" + binary}, "hook"))
			r.chmodHome(t, 0o700)
		}, "hook.PostToolUse failed/store-io 1", callIDs},
		{"a full disk", func(t *testing.T, r *rig) {
			silent(t, r.run(bigPayload, []string{"CALLMETER_BIN=" + fullDisk}, "hook"))
		}, "hook.PostToolUse failed/store-full 1", bigIDs},
		{"a full disk that refuses the line too", func(t *testing.T, r *rig) {
			if err := os.Mkdir(r.missedPath(), 0o700); err != nil {
				t.Fatal(err)
			}
			silent(t, r.run(callPayload, nil, "hook"))
			if err := os.Remove(r.missedPath()); err != nil {
				t.Fatal(err)
			}
		}, "hook.unknown failed/unnamed 1", outcome.IDs{}},
		{"a killed process", func(t *testing.T, r *rig) {
			release := r.holdStore(t)
			run := r.start("sh", callPayload, []string{"CALLMETER_BIN=" + patient}, "hook")
			started := filepath.Join(filepath.Dir(r.missedPath()), "debug.jsonl")
			waitFor(t, "the hook's start row in "+started, func() bool {
				raw, err := os.ReadFile(started)
				return err == nil && strings.Contains(string(raw), `"hook.PostToolUse start"`)
			}, run)
			run.signal(syscall.SIGTERM)
			silent(t, run.wait())
			release()
		}, "hook.PostToolUse cut/signal 1", callIDs},
		{"a missing binary", func(t *testing.T, r *rig) {
			silent(t, r.run(callPayload, nil, "hook"))
		}, "hook.PostToolUse failed/binary-missing 1", callIDs},
		{"a line cut short", func(t *testing.T, r *rig) {
			silent(t, r.run(callPayload, nil, "hook"))
			cut := strings.Index(r.missed()[0], "download failed") + len("downl")
			if err := os.Truncate(r.missedPath(), int64(cut)); err != nil {
				t.Fatal(err)
			}
		}, "hook.PostToolUse failed/unnamed 1", outcome.IDs{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, rigOpts{status: http.StatusNotFound})
			healthy := []string{"CALLMETER_BIN=" + binary}
			silent(t, r.run(startPayload, healthy, "hook"))
			tc.lose(t, r)
			// A line may land a moment after its count: the count is read once it is quiet.
			r.age(outcome.CountPath(filepath.Dir(r.missedPath())), 3*time.Second)
			silent(t, r.run(promptPayload, healthy, "hook"))
			// Read again: nothing is counted twice.
			silent(t, r.run(promptPayload, healthy, "hook"))

			store := r.openStore(t)
			defer store.Close()
			losses := selectRows(t, store, `SELECT op || ' ' || outcome || '/' || cause || ' ' || SUM(n) FROM run_counts
				WHERE outcome IN ('failed', 'cut', 'lost') GROUP BY op, outcome, cause`)
			if !slices.Equal(losses, []string{tc.want}) {
				t.Errorf("losses = %q, want %q; missed.log %q", losses, tc.want, r.missed())
			}
			faults := selectRows(t, store, `SELECT op || ' ' || outcome || '/' || cause || ' ' || COALESCE(session_id, '') || ',' ||
				COALESCE(agent_id, '') || ',' || COALESCE(tool_use_id, '') FROM faults WHERE outcome IS NOT NULL`)
			want := fmt.Sprintf("%s %s,%s,%s", strings.TrimSuffix(tc.want, " 1"), tc.ids.Session, tc.ids.Agent, tc.ids.Call)
			if !slices.Equal(faults, []string{want}) {
				t.Errorf("faults = %q, want %q", faults, want)
			}
			if done := selectRows(t, store, `SELECT CAST(SUM(n) AS TEXT) FROM run_counts WHERE outcome = 'done'`); !slices.Equal(done, []string{"3"}) {
				t.Errorf("healthy runs = %q, want 3", done)
			}
		})
	}
}

func (r *rig) openStore(t *testing.T) *callmeter.Store {
	t.Helper()
	store, err := callmeter.OpenDB(t.Context(), filepath.Join(r.home, "callmeter.db"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// holdStore takes the store's write lock until release.
func (r *rig) holdStore(t *testing.T) (release func()) {
	t.Helper()
	store := r.openStore(t)
	conn, err := store.DB().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Error(err)
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}
}

func (r *rig) chmodHome(t *testing.T, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(r.home, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.home, 0o700) }) // or the test's own directory cannot be removed
}

// selectRows is the one text column of query.
func selectRows(t *testing.T, store *callmeter.Store, query string) (texts []string) {
	t.Helper()
	rows, err := store.DB().QueryContext(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return texts
}
