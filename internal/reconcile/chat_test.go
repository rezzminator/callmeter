package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/selfcheck"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

func exec1(t *testing.T, db, query string) {
	t.Helper()
	handle, err := sqlitedb.OpenReadWrite(db, 0)
	if err != nil {
		t.Fatalf("open %s: %v", db, err)
	}
	defer handle.Close()
	if _, err := handle.ExecContext(context.Background(), query); err != nil {
		t.Fatalf("%q: %v", query, err)
	}
}

const missingPrompt = "differs: prompts missing from the store 1"

// queuedLine is a prompt typed while a turn ran and sent after it.
func queuedLine(t *testing.T, sec float64, source string) string {
	return jsonLine(t, map[string]any{"type": "user", "timestamp": fxTS(sec), "sessionId": fxSession, "entrypoint": "cli",
		"promptId": fxPrompt2, "promptSource": source, "message": map[string]any{"role": "user", "content": fxSecret}})
}

// early is the UserPromptSubmit row of a prompt typed at sec, under the prompt
// running then, off bytes longer than queuedLine's.
func early(sec float64, off int) string {
	return fmt.Sprintf(`INSERT INTO events(event_id, event, ts, session_id, prompt_id, prompt_bytes) VALUES('early%d', 'UserPromptSubmit', %d, '%s', '%s', %d)`,
		fxMS(sec), fxMS(sec), fxSession, fxPrompt, len(fxSecret)+off)
}

func queuedSetup(sec float64, source string, rows ...string) func(*testing.T, fixture) {
	return func(t *testing.T, f fixture) {
		if source == "" {
			source = "queued"
		}
		writeLines(t, f.main, append(mainLines(t), queuedLine(t, sec, source)))
		for _, row := range rows {
			exec1(t, f.db, row)
		}
	}
}

const missingTurn = "differs: turns in the transcript but not recorded 1"

// turnMark is what tells one turn_duration line's turn from another's.
type turnMark struct {
	sec             float64
	duration, count int
}

// turnsSetup replaces the fixture's one turn_duration line with a line per
// mark, each under its own uuid.
func turnsSetup(marks ...turnMark) func(t *testing.T, f fixture) {
	return func(t *testing.T, f fixture) {
		t.Helper()
		lines := mainLines(t)
		lines = lines[:len(lines)-1]
		for i, m := range marks {
			lines = append(lines, jsonLine(t, map[string]any{"type": "system", "subtype": "turn_duration", "uuid": fmt.Sprintf("turn-%d", i),
				"timestamp": fxTS(m.sec), "durationMs": m.duration, "messageCount": m.count, "sessionId": fxSession, "entrypoint": "cli"}))
		}
		writeLines(t, f.main, lines)
	}
}

func TestCommandJudgesEachChat(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f fixture)
		want  string // the chat's whole line, after "chat {id} "
	}{
		{name: "the store matches its transcripts", want: "equal"},
		{name: "tokens, a tool call and a prompt differ", setup: func(t *testing.T, f fixture) {
			exec1(t, f.db, `UPDATE requests SET output_tokens = 45 WHERE request_id = 'msg_A1'`)
			exec1(t, f.db, `DELETE FROM calls WHERE tool_use_id = 'toolu_B1'`)
			exec1(t, f.db, `DELETE FROM events WHERE event_id = 'e2'`)
		}, want: "differs: output tokens, store minus transcript -5; tool calls missing from the store 1; prompts missing from the store 1"},
		{name: "a request and the turn's end were never stored", setup: func(t *testing.T, f fixture) {
			exec1(t, f.db, `DELETE FROM requests WHERE request_id = 'msg_A1'`)
			exec1(t, f.db, `DELETE FROM events WHERE event_id = 'e5'`)
		}, want: "differs: requests missing from the store 1; turns in the transcript but not recorded 1"},
		{name: "a stored call the transcript never issued", setup: func(t *testing.T, f fixture) {
			exec1(t, f.db, `INSERT INTO calls (tool_use_id, session_id, request_id) VALUES ('toolu_ghost', '`+fxSession+`', 'msg_A1')`)
		}, want: "differs: tool calls the transcript does not hold 1"},
		{name: "every request still pending", setup: func(t *testing.T, f fixture) {
			exec1(t, f.db, `UPDATE requests SET pending = 1`)
		}, want: "unknowable: every request is still pending: no tokens to compare"},
		{name: "a chat that may still run", setup: func(t *testing.T, f fixture) {
			exec1(t, f.db, fmt.Sprintf(`UPDATE sessions SET last_ts = %d`, fxBase.Add(2*3600e9).UnixMilli()-1))
		}, want: "equal: the chat may still be running: rows not landed yet read as missing"},
		{name: "a queued prompt recorded when it was typed", setup: queuedSetup(22, "", early(21.5, 0)), want: "equal"},
		{name: "a queued prompt whose hook landed 2 s after it", setup: queuedSetup(22, "", early(24, 0)), want: "equal"},
		{name: "a hook landing later than that", setup: queuedSetup(22, "", early(24.001, 0)), want: missingPrompt},
		{name: "a queued prompt never recorded", setup: queuedSetup(22, ""), want: missingPrompt},
		{name: "a recorded prompt of another size", setup: queuedSetup(22, "", early(21.5, 1)), want: missingPrompt},
		{name: "a recorded prompt under a prompt not running", setup: queuedSetup(22, "", strings.ReplaceAll(early(21.4, 0), fxPrompt, "gone"),
			strings.ReplaceAll(early(21.5, 0), fxPrompt, "gone")), want: missingPrompt + "; prompts the transcript does not hold 1"},
		{name: "a prompt that was not queued", setup: queuedSetup(22, "typed", early(21.5, 0)), want: missingPrompt},
		{name: "one record for a queued prompt and one the model took mid-turn", setup: func(t *testing.T, f fixture) {
			queuedSetup(22, "", early(20.5, 0))(t, f)
			writeLines(t, f.main, append(mainLines(t), jsonLine(t, map[string]any{"type": "attachment", "timestamp": fxTS(20.8), "sessionId": fxSession,
				"attachment": map[string]any{"type": "queued_command", "prompt": fxSecret}}), queuedLine(t, 22, "queued")))
		}, want: missingPrompt},
		{name: "no transcript", setup: func(t *testing.T, f fixture) {
			if err := os.Remove(f.main); err != nil {
				t.Fatal(err)
			}
		}, want: "unknowable: no transcript"},
		{name: "a transcript line that cannot be read", setup: func(t *testing.T, f fixture) {
			writeLines(t, f.main, append(mainLines(t), "{broken"))
		}, want: "unknowable: transcript unreadable (1 items, the first: parse transcript "},
		// Claude Code at times writes one turn_duration line twice, under two
		// uuids: one turn. A line differing in any of the three is another.
		{name: "a turn line written twice", setup: turnsSetup(turnMark{21, 900, 6}, turnMark{21, 900, 6}), want: "equal"},
		{name: "turn lines differing in their time", setup: turnsSetup(turnMark{21, 900, 6}, turnMark{21.001, 900, 6}), want: missingTurn},
		{name: "turn lines differing in their duration", setup: turnsSetup(turnMark{21, 900, 6}, turnMark{21, 901, 6}), want: missingTurn},
		{name: "turn lines differing in their message count", setup: turnsSetup(turnMark{21, 900, 6}, turnMark{21, 900, 7}), want: missingTurn},
		{name: "a turn line written twice, its Stop never stored", setup: func(t *testing.T, f fixture) {
			turnsSetup(turnMark{21, 900, 6}, turnMark{21, 900, 6})(t, f)
			exec1(t, f.db, `DELETE FROM events WHERE event_id = 'e5'`)
		}, want: missingTurn},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, nil, nil)
			if c.setup != nil {
				c.setup(t, f)
			}
			home := t.TempDir()
			var out, errOut bytes.Buffer
			code := Command(context.Background(), []string{"--session", fxSession, "--projects", f.projects}, f.db, home, fxBase.Add(2*3600e9), &out, &errOut)
			line := strings.TrimSuffix(out.String(), "\n")
			want := "chat " + fxSession + " " + c.want
			if strings.HasSuffix(c.want, " ") {
				if !strings.HasPrefix(line, want) {
					t.Errorf("got %q, want prefix %q", line, want)
				}
			} else if line != want {
				t.Errorf("got %q, want %q", line, want)
			}
			if code != 0 || strings.Contains(out.String(), fxSecret) {
				t.Errorf("exit %d, stderr %q, output %q", code, errOut.String(), out.String())
			}
			if _, err := os.Stat(selfcheck.ReconcilePath(home)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("one chat stored a sample result: %v", err)
			}
		})
	}
}

func TestCommandSampleStoresItsCounts(t *testing.T) {
	now := fxBase.Add(2 * 3600e9)
	f := newFixture(t, nil, []string{
		// A second quiet chat with no transcript, and one still running.
		fmt.Sprintf(`INSERT INTO sessions(session_id, first_ts, last_ts) VALUES('gone', %d, %d)`, fxMS(1), fxMS(2)),
		fmt.Sprintf(`INSERT INTO sessions(session_id, first_ts, last_ts) VALUES('running', %d, %d)`, fxMS(1), now.UnixMilli()-1),
	})
	home := t.TempDir()
	var out, errOut bytes.Buffer
	code := Command(context.Background(), []string{"--sample", "20", "--seed", "7", "--projects", f.projects}, f.db, home, now, &out, &errOut)
	want := "reconcile: seed 7, chats 2: 1 equal, 0 differs, 1 unknowable\n"
	if code != 0 || !strings.HasSuffix(out.String(), want) || strings.Contains(out.String(), "running") {
		t.Fatalf("exit %d, stderr %q, output:\n%s", code, errOut.String(), out.String())
	}
	var got selfcheck.Reconcile
	found, err := selfcheck.Read(selfcheck.ReconcilePath(home), &got)
	if stored := (selfcheck.Reconcile{TS: now.UnixMilli(), Compared: 1, Equal: 1, Unknowable: 1, Seed: 7}); !found || err != nil || got != stored {
		t.Fatalf("stored %+v found=%t err=%v, want %+v", got, found, err, stored)
	}
}

func TestCommandThatCouldNotLookSaysSo(t *testing.T) {
	f := newFixture(t, nil, nil)
	missing := filepath.Join(t.TempDir(), "callmeter.db")
	for _, c := range []struct {
		name string
		args []string
		db   string
		code int
		want string
	}{
		{"no store", []string{"--sample", "1"}, missing, 1, "reconcile: open callmeter store: "},
		{"no such chat", []string{"--session", "nope"}, f.db, 1, "reconcile: session nope: the store has no such chat"},
		{"neither flag", nil, f.db, 2, "usage: callmeter reconcile "},
		{"both flags", []string{"--session", "a", "--sample", "1"}, f.db, 2, "usage: callmeter reconcile "},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			var out, errOut bytes.Buffer
			code := Command(context.Background(), c.args, c.db, home, fxBase.Add(2*3600e9), &out, &errOut)
			if code != c.code || !strings.HasPrefix(errOut.String(), c.want) || out.String() != "" {
				t.Fatalf("exit %d stderr %q stdout %q, want %d and %q", code, errOut.String(), out.String(), c.code, c.want)
			}
		})
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the missing store was created: %v", err)
	}
}
