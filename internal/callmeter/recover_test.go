package callmeter

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/outcome"
)

// The result and message texts below must appear nowhere in the store: only
// sizes, flags and labels are stored (docs/testing.md § Bug classes, Privacy).
const (
	secretResult  = "SECRET-RESULT-TEXT"
	secretMessage = "SECRET-MESSAGE-TEXT"
	secretPrompt  = "SECRET-PROMPT-TEXT"
	failedResult  = "Exit code 1\n" + secretResult // SanitizeError stores its first line
)

// markers is every fault row but the ones that say a hook was lost: what
// recovery could not settle.
const markers = "faults WHERE stage <> 'recovered'"

// stamp is a transcript entry's timestamp, as Claude Code writes it.
func stamp(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

// The line builders copy the shapes of a captured transcript
// (testdata/transcript.jsonl and the gym S2 capture): a prompt, an assistant
// entry per content block carrying the message's usage so far, a tool_result.
func promptLine(promptID, text string, at time.Time) string {
	return fmt.Sprintf(`{"type":"user","promptId":%q,"message":{"role":"user","content":%q},"timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1"}`,
		promptID, text, stamp(at))
}

func toolUseLine(messageID, toolUseID string, output int, at time.Time) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"model":"claude-haiku-4-5-20251001","id":%q,"type":"message","role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":"false","description":"Fail"}}],"usage":{"input_tokens":10,"cache_creation_input_tokens":10789,"cache_read_input_tokens":13689,"output_tokens":%d}},"requestId":"req_demo_1","timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1"}`,
		messageID, toolUseID, output, stamp(at))
}

func textLine(messageID, text string, output int, at time.Time) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"model":"claude-haiku-4-5-20251001","id":%q,"type":"message","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"cache_creation_input_tokens":10789,"cache_read_input_tokens":13689,"output_tokens":%d}},"requestId":"req_demo_1","timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1"}`,
		messageID, text, output, stamp(at))
}

func quietResultLine(toolUseID, text string, isError bool, at time.Time) string {
	flag := ""
	if isError {
		flag = `"is_error":true,`
	}
	return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":%q,%s"tool_use_id":%q}]},"timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1"}`,
		text, flag, toolUseID, stamp(at))
}

// quietStore is a session whose hooks stopped after PreToolUse: a main-chat
// call and a sub-agent's, each with its start columns only, and the
// transcripts the two ran in.
type quietStore struct {
	store    *Store
	now      time.Time
	main     string // the main transcript
	sub      string // the sub-agent a1's transcript
	callTS   int64
	firstTS  int64
	toolMain string
	toolSub  string
}

// newQuietStore builds the store and the transcripts: the session's last hook
// was lastHook before now, and every transcript was last written mtimeAge
// before now.
func newQuietStore(t *testing.T, lastHook, mtimeAge time.Duration) quietStore {
	t.Helper()
	ctx := context.Background()
	q := quietStore{store: openTestStore(t), now: time.Now(), toolMain: "toolu_main", toolSub: "toolu_sub"}
	dir := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj")
	q.main = filepath.Join(dir, "sess-1.jsonl")
	q.sub = filepath.Join(dir, "sess-1", "subagents", "agent-a1.jsonl")
	start := q.now.Add(-2 * time.Hour)
	q.firstTS = start.Add(-time.Minute).UnixMilli()
	q.callTS = start.UnixMilli()
	// Two lines of one message: the later line's usage is the final one.
	q.writeTranscript(t, q.main,
		promptLine("prompt-1", secretPrompt, start),
		toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)),
		textLine("msg_main", secretMessage, 77, start.Add(2*time.Second)),
		quietResultLine(q.toolMain, failedResult, true, start.Add(3*time.Second)),
	)
	q.writeTranscript(t, q.sub,
		toolUseLine("msg_sub", q.toolSub, 31, start.Add(4*time.Second)),
		quietResultLine(q.toolSub, secretResult, false, start.Add(5*time.Second)),
	)
	mtime := q.now.Add(-mtimeAge)
	for _, file := range []string{q.main, q.sub} {
		if err := os.Chtimes(file, mtime, mtime); err != nil {
			t.Fatalf("set mtime of %s: %v", file, err)
		}
	}
	err := q.store.Batch(ctx, func(tx *Tx) error {
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: q.firstTS, TranscriptPath: Ptr(q.main),
			SeatDir: Ptr("/tmp/demo-seat"), ConfigDir: Ptr("/tmp/demo-config")}); err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: q.now.Add(-lastHook).UnixMilli()}); err != nil {
			return err
		}
		for _, call := range []Call{
			{ToolUseID: q.toolMain, SessionID: Ptr("sess-1"), TS: Ptr(q.callTS), Tool: Ptr("Bash"), Source: Ptr(SourceHook)},
			{ToolUseID: q.toolSub, SessionID: Ptr("sess-1"), AgentID: Ptr("a1"), AgentType: Ptr("Explore"), TS: Ptr(q.callTS),
				Tool: Ptr("Bash"), Source: Ptr(SourceHook)},
		} {
			if err := tx.UpsertCall(ctx, call, Overwrite); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed the quiet session: %v", err)
	}
	return q
}

func (q quietStore) writeTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (q quietStore) recover(t *testing.T) RecoverSummary {
	t.Helper()
	summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
	if err != nil {
		t.Fatalf("RecoverQuiet: %v", err)
	}
	if len(summary.Skipped) != 0 {
		t.Fatalf("RecoverQuiet skipped %v, want nothing skipped", summary.Skipped)
	}
	return summary
}

// snapshot is every calls and requests row, for an unchanged-store check.
func (q quietStore) snapshot(t *testing.T) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for _, where := range [][2]string{
		{"calls", "tool_use_id = 'toolu_main'"}, {"calls", "tool_use_id = 'toolu_sub'"},
		{"requests", "request_id = 'msg_main'"}, {"requests", "request_id = 'msg_sub'"},
	} {
		rows = append(rows, row(t, q.store, where[0], where[1]))
	}
	return rows
}

func TestRecoverQuietSettlesAKilledSessionFromItsTranscripts(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	summary := q.recover(t)
	if summary.Sessions != 1 || summary.Calls != 2 || summary.Requests != 2 {
		t.Fatalf("RecoverQuiet = %+v, want 1 session, 2 calls, 2 requests", summary)
	}

	main := row(t, q.store, "calls", "tool_use_id = 'toolu_main'")
	if main["bytes_delivered"] != int64(len(failedResult)) || main["failed"] != int64(1) ||
		main["error"] != "Exit code 1" || main["request_id"] != "msg_main" || main["ts"] != q.callTS {
		t.Errorf("main call = bytes_delivered %v failed %v error %v request_id %v ts %v, want %d, 1, %q, msg_main, %d",
			main["bytes_delivered"], main["failed"], main["error"], main["request_id"], main["ts"],
			len(failedResult), "Exit code 1", q.callTS)
	}
	if main["bytes_real"] != int64(len(failedResult)) {
		t.Errorf("main call bytes_real = %v, want %d: a failure's text is its whole output, as PostToolUseFailure stores it", main["bytes_real"], len(failedResult))
	}
	sub := row(t, q.store, "calls", "tool_use_id = 'toolu_sub'")
	if sub["bytes_delivered"] != int64(len(secretResult)) || sub["failed"] != int64(0) || sub["error"] != nil ||
		sub["request_id"] != "msg_sub" {
		t.Errorf("sub-agent call = bytes_delivered %v failed %v error %v request_id %v, want %d, 0, NULL, msg_sub",
			sub["bytes_delivered"], sub["failed"], sub["error"], sub["request_id"], len(secretResult))
	}
	if sub["bytes_real"] != nil {
		t.Errorf("sub-agent call bytes_real = %v, want NULL: a success's delivered text may be cut, never its real size", sub["bytes_real"])
	}

	request := row(t, q.store, "requests", "request_id = 'msg_main'")
	want := map[string]any{
		"output_tokens": int64(77), "input_tokens": int64(10), "cache_read_tokens": int64(13689),
		"cache_creation_tokens": int64(10789), "context_tokens": int64(24488), "source": SourceTranscript,
		"pending": int64(0), "calls": int64(1), "session_id": "sess-1", "prompt_id": "prompt-1", "agent_id": nil,
		"seat_dir": "/tmp/demo-seat", "config_dir": "/tmp/demo-config",
		"model": "claude-haiku-4-5-20251001",
	}
	for column, value := range want {
		if request[column] != value {
			t.Errorf("request msg_main %s = %v, want %v", column, request[column], value)
		}
	}
	subRequest := row(t, q.store, "requests", "request_id = 'msg_sub'")
	if subRequest["agent_id"] != "a1" || subRequest["output_tokens"] != int64(31) || subRequest["source"] != SourceTranscript ||
		subRequest["calls"] != int64(1) {
		t.Errorf("request msg_sub = agent %v output %v source %v calls %v, want a1, 31, %s, 1",
			subRequest["agent_id"], subRequest["output_tokens"], subRequest["source"], subRequest["calls"], SourceTranscript)
	}

	// A second pass finds nothing to settle and changes nothing.
	before := q.snapshot(t)
	again := q.recover(t)
	if again.Calls != 0 || again.Requests != 0 || again.Sessions != 0 {
		t.Errorf("second RecoverQuiet = %+v, want 0 sessions, 0 calls, 0 requests", again)
	}
	if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Errorf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
	}
}

func TestRecoverQuietLeavesALiveSessionAlone(t *testing.T) {
	for name, fixture := range map[string]struct{ lastHook, mtimeAge time.Duration }{
		"transcript written just now":   {lastHook: 2 * time.Hour, mtimeAge: 0},
		"transcript written 59 min ago": {lastHook: 2 * time.Hour, mtimeAge: 59 * time.Minute},
		"hook ran 10 min ago":           {lastHook: 10 * time.Minute, mtimeAge: 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			q := newQuietStore(t, fixture.lastHook, fixture.mtimeAge)
			before := q.snapshot(t)
			if summary := q.recover(t); summary.Sessions != 0 || summary.Calls != 0 || summary.Requests != 0 {
				t.Errorf("RecoverQuiet = %+v, want nothing written for a live session", summary)
			}
			if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
				t.Errorf("RecoverQuiet changed a live session:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestRecoverQuietLeavesALiveSubagentSessionAlone(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	if err := os.Chtimes(q.sub, q.now, q.now); err != nil {
		t.Fatal(err)
	}
	before := q.snapshot(t)
	if summary := q.recover(t); summary.Sessions != 0 || summary.Calls != 0 || summary.Requests != 0 {
		t.Errorf("RecoverQuiet = %+v, want nothing written while a sub-agent transcript is live", summary)
	}
	if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Errorf("RecoverQuiet changed a session with a live sub-agent:\nbefore %v\nafter  %v", before, after)
	}
}

func TestRecoverQuietNeverOverwritesAStoredValue(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	ctx := context.Background()
	if err := q.store.UpsertRequest(ctx, Request{
		RequestID: "msg_main", SessionID: Ptr("sess-1"), TS: Ptr(q.callTS + 1000), OutputTokens: Ptr(int64(999)),
		Pending: Ptr(false), Source: Ptr(SourceHook),
	}, Overwrite); err != nil {
		t.Fatal(err)
	}
	if err := q.store.UpsertCall(ctx, Call{ToolUseID: q.toolMain, Error: Ptr("Exit code 9"), Failed: Ptr(false)}, Overwrite); err != nil {
		t.Fatal(err)
	}
	q.recover(t)

	request := row(t, q.store, "requests", "request_id = 'msg_main'")
	if request["output_tokens"] != int64(999) || request["source"] != SourceHook || request["ts"] != q.callTS+1000 {
		t.Errorf("stored request = output %v source %v ts %v, want 999, hook, %d untouched",
			request["output_tokens"], request["source"], request["ts"], q.callTS+1000)
	}
	if request["input_tokens"] != int64(10) {
		t.Errorf("stored request input_tokens = %v, want 10: an empty column still fills", request["input_tokens"])
	}
	call := row(t, q.store, "calls", "tool_use_id = 'toolu_main'")
	if call["error"] != "Exit code 9" || call["failed"] != int64(0) {
		t.Errorf("stored call = error %v failed %v, want Exit code 9 and 0 untouched", call["error"], call["failed"])
	}
	if call["bytes_delivered"] != int64(len(failedResult)) || call["request_id"] != "msg_main" {
		t.Errorf("stored call = bytes_delivered %v request_id %v, want %d and msg_main filled",
			call["bytes_delivered"], call["request_id"], len(failedResult))
	}
}

func TestRecoverQuietStoresNoTranscriptText(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	if summary := q.recover(t); summary.Calls != 2 {
		t.Fatalf("RecoverQuiet = %+v, want 2 calls settled before the scan means anything", summary)
	}
	assertNoTranscriptText(t, q.store)
}

func assertNoTranscriptText(t *testing.T, store *Store) {
	t.Helper()
	tables, err := store.DB().Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := tables.Close(); err != nil {
		t.Fatal(err)
	}
	for _, table := range names {
		rows, err := store.DB().Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				t.Fatal(err)
			}
			for i, value := range values {
				text := fmt.Sprint(value)
				if b, ok := value.([]byte); ok {
					text = string(b)
				}
				for _, secret := range []string{secretResult, secretMessage, secretPrompt} {
					if strings.Contains(text, secret) {
						t.Errorf("%s.%s holds transcript text", table, columns[i])
					}
				}
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecoverQuietNamesAnUnreadableTranscriptAndGoesOn(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	q.writeTranscript(t, q.sub, `{"type":"user","message":{"content":[{"type":"tool_result" `+q.toolSub)
	mtime := q.now.Add(-2 * time.Hour)
	if err := os.Chtimes(q.sub, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	// sess-0, recovered first, fails at the store: that costs sess-0 alone.
	gone := filepath.Join(t.TempDir(), "sess-0.jsonl")
	if _, err := q.store.DB().Exec(`INSERT INTO sessions(session_id, transcript_path, last_ts) VALUES('sess-0', ?, 1)`, gone); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.DB().Exec(`CREATE TRIGGER sess0_fails BEFORE UPDATE ON sessions WHEN old.session_id = 'sess-0'
		BEGIN SELECT RAISE(ABORT, 'invented store failure'); END`); err != nil {
		t.Fatal(err)
	}
	summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
	if err != nil {
		t.Fatalf("RecoverQuiet: %v", err)
	}
	if len(summary.Skipped) < 2 {
		t.Fatalf("RecoverQuiet skipped %v, want sess-0's failure and sess-1's unreadable line", summary.Skipped)
	}
	if want := "session sess-0: " + gone + ": callmeter store " + q.store.path +
		`: mark session "sess-0" ended with no SessionEnd: constraint failed: invented store failure (1811)`; summary.Skipped[0].Error() != want {
		t.Errorf("RecoverQuiet skipped first %v, want %s", summary.Skipped[0], want)
	}
	if !strings.Contains(summary.Skipped[1].Error(), "session sess-1") || !strings.Contains(summary.Skipped[1].Error(), q.sub) {
		t.Fatalf("RecoverQuiet skipped %v, want an error naming session sess-1 and %s", summary.Skipped, q.sub)
	}
	if main := row(t, q.store, "calls", "tool_use_id = 'toolu_main'"); main["bytes_delivered"] != int64(len(failedResult)) {
		t.Errorf("main call bytes_delivered = %v, want %d: the readable transcript still settles", main["bytes_delivered"], len(failedResult))
	}

	// A `[` in the transcript's directory is read as written: its sub-agents
	// are listed and read. A sub-agent transcript that cannot be statted costs
	// that file alone and leaves the session not read in full, so nothing is
	// marked.
	for _, c := range []struct {
		name    string
		break_  func(t *testing.T, q quietStore) (path, skipped string)
		subSize any
	}{
		{"a [ in the transcript's directory", func(t *testing.T, q quietStore) (string, string) {
			projects := filepath.Dir(filepath.Dir(q.main))
			weird := filepath.Join(projects, "-tmp-we[ird")
			if err := os.Rename(filepath.Dir(q.main), weird); err != nil {
				t.Fatal(err)
			}
			if _, err := q.store.DB().Exec("UPDATE sessions SET transcript_path = ?", filepath.Join(weird, "sess-1.jsonl")); err != nil {
				t.Fatal(err)
			}
			return "", ""
		}, int64(len(secretResult))},
		{"a sub-agent transcript that cannot be statted", func(t *testing.T, q quietStore) (string, string) {
			loop := filepath.Join(filepath.Dir(q.sub), "agent-loop.jsonl")
			if err := os.Symlink(loop, loop); err != nil {
				t.Fatal(err)
			}
			return loop, "stat transcript: stat " + loop + ": too many levels of symbolic links"
		}, int64(len(secretResult))},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
			path, skipped := c.break_(t, q)
			summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
			if err != nil {
				t.Fatalf("RecoverQuiet: %v", err)
			}
			var want []string
			if path != "" {
				want = []string{"session sess-1: " + path + ": " + skipped}
			}
			var got []string
			for _, entry := range summary.Skipped {
				got = append(got, entry.Error())
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("RecoverQuiet skipped %q, want %q", got, want)
			}
			if main := row(t, q.store, "calls", "tool_use_id = 'toolu_main'"); main["bytes_delivered"] != int64(len(failedResult)) {
				t.Errorf("main call bytes_delivered = %v, want %d: the main transcript is still read", main["bytes_delivered"], len(failedResult))
			}
			if sub := row(t, q.store, "calls", "tool_use_id = 'toolu_sub'"); sub["bytes_delivered"] != c.subSize {
				t.Errorf("sub-agent call bytes_delivered = %v, want %v", sub["bytes_delivered"], c.subSize)
			}
			if n := count(t, q.store, markers); n != 0 {
				t.Errorf("faults = %d, want 0: a session not read in full is never marked", n)
			}
		})
	}
}

func TestRecoverQuietSettlesAPendingRequestFromItsTranscript(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	ctx := context.Background()
	key := ProvisionalKey(q.toolMain)
	// What PostToolBatch stored when the message was not on disk yet.
	if err := q.store.Batch(ctx, func(tx *Tx) error {
		if err := tx.UpsertRequest(ctx, Request{RequestID: key, SessionID: Ptr("sess-1"), TS: Ptr(q.callTS), Pending: Ptr(true),
			Calls: Ptr(int64(1)), Source: Ptr(SourceHook)}, Overwrite); err != nil {
			return err
		}
		return tx.UpsertCall(ctx, Call{ToolUseID: q.toolMain, RequestID: Ptr(key), BytesDelivered: Ptr(int64(5))}, Overwrite)
	}); err != nil {
		t.Fatal(err)
	}
	// A malformed line naming the call costs that line alone: the request is
	// still resolved from the good ones, the line named as skipped.
	raw, err := os.ReadFile(q.main)
	if err != nil {
		t.Fatal(err)
	}
	bad := `{"type":"assistant","message":{"id":"msg_main","content":[{"type":"tool_use","id":"` + q.toolMain + `"` + "\n"
	q.writeTranscript(t, q.main, strings.TrimSuffix(bad+string(raw), "\n"))
	mtime := q.now.Add(-2 * time.Hour)
	if err := os.Chtimes(q.main, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	summary, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter)
	if err != nil {
		t.Fatalf("RecoverQuiet: %v", err)
	}
	lineErr := "session sess-1: " + q.main + ": 1 undecodable transcript line(s) skipped, the first: transcript " + q.main + " at byte 0: "
	var skipped []string
	for _, entry := range summary.Skipped {
		skipped = append(skipped, entry.Error())
	}
	if want := []string{
		lineErr + "malformed entry: unexpected end of JSON input",        // FindRequests
		lineErr + "decode transcript line: unexpected end of JSON input", // FindResults
		lineErr + "malformed entry: unexpected end of JSON input",        // ReadTranscript
	}; !reflect.DeepEqual(skipped, want) {
		t.Errorf("RecoverQuiet skipped %q, want %q: each read names the bad line", skipped, want)
	}
	if summary.Requests != 2 {
		t.Errorf("RecoverQuiet = %+v, want 2 requests: the pending one resolved and the sub-agent's written", summary)
	}
	if gone := row(t, q.store, "requests", "request_id = ?", key); gone != nil {
		t.Errorf("provisional request %s still stored: %v", key, gone)
	}
	request := row(t, q.store, "requests", "request_id = 'msg_main'")
	if request["pending"] != int64(0) || request["output_tokens"] == nil || request["calls"] != int64(1) {
		t.Errorf("resolved request = pending %v output %v calls %v, want 0, a value, 1",
			request["pending"], request["output_tokens"], request["calls"])
	}
	if call := row(t, q.store, "calls", "tool_use_id = 'toolu_main'"); call["request_id"] != "msg_main" {
		t.Errorf("main call request_id = %v, want msg_main", call["request_id"])
	}
	if request["api_request_id"] != "req_demo_1" || request["cost_source"] != CostSourceTable || request["cost_usd_micros"] == nil {
		t.Errorf("recovered request = api_request_id %v cost %v from %v, want req_demo_1 and a table price",
			request["api_request_id"], request["cost_usd_micros"], request["cost_source"])
	}
}

// TestRecoverQuietMarksAnOpenCallOnce: a call with no result in any transcript
// of its quiet session (the tool never returned, or its untyped agent wrote no
// transcript) is read once: one transcript fault names the call and the session
// stops being a candidate, so a later report never reads it again. Any later
// hook makes it a candidate again; a live session is never marked.
func TestRecoverQuietMarksAnOpenCallOnce(t *testing.T) {
	// open is a quiet store (transcripts written mtimeAge ago) with one more call
	// whose result is nowhere on disk, made by agent (none: the main chat).
	open := func(t *testing.T, mtimeAge time.Duration, agent *string) quietStore {
		t.Helper()
		q := newQuietStore(t, 2*time.Hour, mtimeAge)
		if err := q.store.UpsertCall(context.Background(), Call{
			ToolUseID: "toolu_open", SessionID: Ptr("sess-1"), AgentID: agent, TS: Ptr(q.callTS), Tool: Ptr("Bash"), Source: Ptr(SourceHook),
		}, Overwrite); err != nil {
			t.Fatal(err)
		}
		return q
	}
	want := "call toolu_open: " + UnfilledCall
	// marked is an open store after the pass that marks the call.
	marked := func(t *testing.T, agent *string) quietStore {
		t.Helper()
		q := open(t, 2*time.Hour, agent)
		if first := q.recover(t); first.Calls != 2 || first.Requests != 2 || first.Unfillable != 1 {
			t.Fatalf("first RecoverQuiet = %+v, want 2 calls, 2 requests and 1 unfillable: the open call", first)
		}
		lastHook := row(t, q.store, "sessions", "session_id = 'sess-1'")["last_ts"]
		fault := row(t, q.store, "faults", "stage = 'transcript'")
		if fault == nil || fault["session_id"] != "sess-1" || fault["tool_use_id"] != "toolu_open" || fault["ts"] != lastHook || fault["error"] != want {
			t.Fatalf("fault = %v, want session sess-1, tool_use_id toolu_open, ts %v (the session's last hook), error %q", fault, lastHook, want)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Fatalf("quietCandidates after the marker = %v, want none", got)
		}
		before := q.snapshot(t)
		if again := q.recover(t); again.Sessions != 0 || again.Calls != 0 || again.Requests != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
			t.Fatalf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
		}
		if n := count(t, q.store, markers); n != 1 {
			t.Fatalf("faults = %d, want 1: the marker is recorded once", n)
		}
		if call := row(t, q.store, "calls", "tool_use_id = 'toolu_open'"); call["bytes_delivered"] != nil || call["failed"] != nil {
			t.Errorf("open call = bytes_delivered %v failed %v, want both NULL: no result, no guess", call["bytes_delivered"], call["failed"])
		}
		return q
	}
	t.Run("a main-chat tool that never returned", func(t *testing.T) {
		marked(t, nil)
	})
	t.Run("a call of an untyped agent with no transcript", func(t *testing.T) {
		marked(t, Ptr("a-internal"))
	})
	t.Run("a later hook reopens it", func(t *testing.T) {
		q := marked(t, nil)
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			return tx.TouchSession(context.Background(), Session{SessionID: "sess-1", TS: q.now.Add(time.Second).UnixMilli()})
		}); err != nil {
			t.Fatal(err)
		}
		got, err := q.store.quietCandidates(context.Background(), q.now.Add(2*time.Hour).UnixMilli(), RecoverScope{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Errorf("quietCandidates after a later hook = %v, want the session again", got)
		}
		// The call itself is open again, not only the session's end, which the
		// later hook also reopens.
		calls, err := q.store.unmarkedOpenCalls(context.Background(), "sess-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].id != "toolu_open" || !calls[0].sizeOpen {
			t.Errorf("unmarkedOpenCalls after a later hook = %+v, want toolu_open with no size", calls)
		}
	})
	t.Run("a live session is never marked", func(t *testing.T) {
		q := open(t, 0, nil)
		if summary := q.recover(t); summary.Sessions != 0 || summary.Unfillable != 0 {
			t.Errorf("RecoverQuiet = %+v, want nothing for a live session", summary)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0: a live session's call may still return", n)
		}
		if got := q.candidates(t); len(got) != 1 {
			t.Errorf("quietCandidates = %v, want the live session kept", got)
		}
	})
}

// TestRecoverQuietRebuildsAnUnrecordedCall: a transcript tool_use no hook
// recorded (Claude Code records only a Bash call before it runs, so a session
// killed mid-call leaves any other call with no row) gets its row from the
// transcript once the session is quiet: its session, tool, request, prompt, ts
// and cwd, its input only through SanitizeInput, SourceTranscript. Its request
// counts it, the session takes that request's model, and its result settles it
// or, with none on disk or one that holds no toolUseResult to size it by, one
// call marker names it. Once: a second pass writes
// nothing.
func TestRecoverQuietRebuildsAnUnrecordedCall(t *testing.T) {
	lost := func(t *testing.T, answered bool) quietStore {
		t.Helper()
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		lines := []string{
			promptLine("prompt-1", secretPrompt, start),
			toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)),
			textLine("msg_main", secretMessage, 77, start.Add(2*time.Second)),
			quietResultLine(q.toolMain, failedResult, true, start.Add(3*time.Second)),
			toolUseLine("msg_lost", "toolu_lost", 9, start.Add(6*time.Second)),
		}
		if answered {
			lines = append(lines, resultWithUseResult("toolu_lost", secretResult, `{"stdout":"out","stderr":"","interrupted":false}`, start.Add(7*time.Second)))
		}
		q.writeTranscript(t, q.main, lines...)
		if err := os.Chtimes(q.main, start, start); err != nil {
			t.Fatal(err)
		}
		first := q.recover(t)
		if first.Rebuilt != 1 {
			t.Fatalf("RecoverQuiet = %+v, want 1 rebuilt call", first)
		}
		input, err := SanitizeInput("Bash", json.RawMessage(`{"command":"false","description":"Fail"}`))
		if err != nil {
			t.Fatal(err)
		}
		call := row(t, q.store, "calls", "tool_use_id = 'toolu_lost'")
		if call == nil || call["source"] != SourceTranscript || call["tool"] != "Bash" || call["request_id"] != "msg_lost" || call["session_id"] != "sess-1" ||
			call["prompt_id"] != "prompt-1" || call["cwd"] != "/tmp/demo-proj" || call["ts"] != start.Add(6*time.Second).UnixMilli() || call["input"] != string(input) || call["agent_id"] != nil {
			t.Fatalf("rebuilt call = %v, want the transcript's session, tool, request, prompt, ts, cwd, sanitized input and source %q", call, SourceTranscript)
		}
		if request := row(t, q.store, "requests", "request_id = 'msg_lost'"); request == nil || request["calls"] != int64(1) {
			t.Errorf("request msg_lost = %v, want it to count the rebuilt call", request)
		}
		if model := row(t, q.store, "sessions", "session_id = 'sess-1'")["model"]; model != "claude-haiku-4-5-20251001" {
			t.Errorf("session model = %v, want its latest main-chat request's", model)
		}
		before := q.snapshot(t)
		if again := q.recover(t); again.Sessions != 0 || again.Rebuilt != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
			t.Fatalf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
		}
		return q
	}
	t.Run("its result on disk settles it", func(t *testing.T) {
		q := lost(t, true)
		if call := row(t, q.store, "calls", "tool_use_id = 'toolu_lost'"); call["bytes_delivered"] == nil || call["failed"] != int64(0) {
			t.Errorf("rebuilt call = bytes_delivered %v failed %v, want its result's size and 0", call["bytes_delivered"], call["failed"])
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0", n)
		}
		counts, faults := lossesOf(t, q.store)
		if want := "recovered hook.PostToolUse lost recovered sess-1 - toolu_lost " + recoveredFault; counts != "hook.PostToolUse lost recovered 1" || faults != want {
			t.Errorf("the lost hook is counted %q, fault %q, want it once, fault %q", counts, faults, want)
		}
	})
	t.Run("a sub-agent transcript read past a bad line: rebuilt, never marked", func(t *testing.T) {
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		q.writeTranscript(t, q.main, promptLine("prompt-1", secretPrompt, start), toolUseLine("msg_lost", "toolu_lost", 9, start.Add(6*time.Second)))
		q.writeTranscript(t, q.sub, `{"type":"assistant","message":`)
		for _, file := range []string{q.main, q.sub} {
			if err := os.Chtimes(file, start, start); err != nil {
				t.Fatal(err)
			}
		}
		summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
		if err != nil {
			t.Fatalf("RecoverQuiet: %v", err)
		}
		want := "session sess-1: " + q.sub + ": 1 undecodable transcript line(s) skipped, the first: transcript " + q.sub +
			" at byte 0: malformed entry: unexpected end of JSON input"
		if len(summary.Skipped) != 1 || summary.Skipped[0].Error() != want {
			t.Errorf("RecoverQuiet skipped %v, want [%s]", summary.Skipped, want)
		}
		if summary.Rebuilt != 1 {
			t.Errorf("RecoverQuiet = %+v, want the main chat's lost call rebuilt", summary)
		}
		if call := row(t, q.store, "calls", "tool_use_id = 'toolu_lost'"); call == nil || call["request_id"] != "msg_lost" {
			t.Errorf("rebuilt call = %v, want it on request msg_lost", call)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0: a session not read in full is never marked", n)
		}
	})
	t.Run("a lost call whose message time is no RFC 3339: rebuilt, its time unknown", func(t *testing.T) {
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		q.writeTranscript(t, q.main, promptLine("prompt-1", secretPrompt, start),
			strings.Replace(toolUseLine("msg_lost", "toolu_lost", 9, start.Add(6*time.Second)), stamp(start.Add(6*time.Second)), "invented", 1))
		if err := os.Chtimes(q.main, start, start); err != nil {
			t.Fatal(err)
		}
		summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
		if err != nil {
			t.Fatalf("RecoverQuiet: %v", err)
		}
		at := len(promptLine("prompt-1", secretPrompt, start)) + 1
		want := fmt.Sprintf(`session sess-1: %[1]s: 1 undecodable transcript line(s) skipped, the first: transcript %[1]s at byte %[2]d: `+
			`assistant message "msg_lost": timestamp of 8 bytes is not RFC 3339`, q.main, at)
		if len(summary.Skipped) != 1 || summary.Skipped[0].Error() != want {
			t.Errorf("RecoverQuiet skipped %v, want [%s]", summary.Skipped, want)
		}
		if call := row(t, q.store, "calls", "tool_use_id = 'toolu_lost'"); call == nil || call["request_id"] != "msg_lost" || call["ts"] != nil {
			t.Errorf("rebuilt call = %v, want it on msg_lost with ts NULL", call)
		}
		if request := row(t, q.store, "requests", "request_id = 'msg_lost'"); request == nil || request["ts"] != nil || request["output_tokens"] != int64(9) {
			t.Errorf("request msg_lost = %v, want it written with ts NULL and output 9", request)
		}
	})
	t.Run("a stored call that names no request: its settled request fills it", func(t *testing.T) {
		q := lost(t, true)
		if _, err := q.store.DB().Exec("UPDATE calls SET request_id = NULL WHERE tool_use_id = 'toolu_lost'"); err != nil {
			t.Fatal(err)
		}
		q.recover(t)
		if got := row(t, q.store, "calls", "tool_use_id = 'toolu_lost'")["request_id"]; got != "msg_lost" {
			t.Errorf("request of the call = %v, want msg_lost", got)
		}
	})
	t.Run("no result: one call marker", func(t *testing.T) {
		q := lost(t, false)
		fault := row(t, q.store, "faults", "stage = 'transcript' AND tool_use_id = 'toolu_lost'")
		if fault == nil || fault["error"] != "call toolu_lost: "+UnfilledCall {
			t.Errorf("fault = %v, want the call marker of toolu_lost", fault)
		}
		if n := count(t, q.store, markers); n != 1 {
			t.Errorf("faults = %d, want 1", n)
		}
	})
}

// resultWithUseResult is a transcript's user line for one tool_result as Claude
// Code writes it: the block's content plus the top-level toolUseResult, the
// object PostToolUse's tool_response is.
func resultWithUseResult(toolUseID, text, useResult string, at time.Time) string {
	return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":%q,"tool_use_id":%q}]},"timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1","toolUseResult":%s}`,
		text, toolUseID, stamp(at), useResult)
}

// TestRecoverQuietSizesARebuiltCall: a rebuilt call whose transcript holds its
// tool_result is written in that same run with its size settled as PostToolUse
// would: bytes_real through RealBytes of the result's toolUseResult (the main
// chat's transcript, or the sub-agent's own), bytes_delivered, failed and no
// outcome label, and a second run changes nothing. One whose result is not on
// disk keeps the call marker (TestRecoverQuietRebuildsAnUnrecordedCall).
func TestRecoverQuietSizesARebuiltCall(t *testing.T) {
	type want struct{ real, delivered int64 }
	run := func(t *testing.T, id string, w want, build func(q quietStore, start time.Time)) {
		t.Helper()
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		build(q, start)
		for _, file := range []string{q.main, q.sub} {
			if err := os.Chtimes(file, start, start); err != nil {
				t.Fatal(err)
			}
		}
		if first := q.recover(t); first.Rebuilt != 1 {
			t.Fatalf("RecoverQuiet = %+v, want 1 rebuilt call", first)
		}
		where := "tool_use_id = '" + id + "'"
		call := row(t, q.store, "calls", where)
		if call == nil || call["bytes_real"] != w.real || call["bytes_delivered"] != w.delivered || call["failed"] != int64(0) || call["error"] != nil {
			t.Fatalf("rebuilt call = %v, want bytes_real %d bytes_delivered %d failed 0 and no outcome label", call, w.real, w.delivered)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0", n)
		}
		if again := q.recover(t); again.Sessions != 0 || again.Rebuilt != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := row(t, q.store, "calls", where); !reflect.DeepEqual(call, after) {
			t.Fatalf("second RecoverQuiet changed the call:\nbefore %v\nafter  %v", call, after)
		}
	}
	t.Run("a main-chat call", func(t *testing.T) {
		run(t, "toolu_lost", want{real: 4096, delivered: int64(len("preview of the output"))}, func(q quietStore, start time.Time) {
			q.writeTranscript(t, q.main,
				promptLine("prompt-1", secretPrompt, start),
				toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)),
				quietResultLine(q.toolMain, failedResult, true, start.Add(3*time.Second)),
				toolUseLine("msg_lost", "toolu_lost", 9, start.Add(6*time.Second)),
				resultWithUseResult("toolu_lost", "preview of the output", `{"stdout":"preview of the output","stderr":"","interrupted":false,"persistedOutputPath":"/tmp/x","persistedOutputSize":4096}`, start.Add(7*time.Second)),
			)
		})
	})
	t.Run("a sub-agent call", func(t *testing.T) {
		run(t, "toolu_lostsub", want{real: int64(len("the whole stdout line\n")), delivered: int64(len("sub"))}, func(q quietStore, start time.Time) {
			q.writeTranscript(t, q.sub,
				toolUseLine("msg_sub", q.toolSub, 31, start.Add(4*time.Second)),
				quietResultLine(q.toolSub, secretResult, false, start.Add(5*time.Second)),
				toolUseLine("msg_lostsub", "toolu_lostsub", 9, start.Add(6*time.Second)),
				resultWithUseResult("toolu_lostsub", "sub", `{"stdout":"the whole stdout line\n","stderr":"","interrupted":false}`, start.Add(7*time.Second)),
			)
		})
	})
}

// TestRecoverQuietSizesAnEarlierRebuiltCall: a call an earlier recovery
// rebuilt (source transcript, bytes_delivered set, bytes_real NULL, not failed)
// is still open for its real size. A quiet session holding it is a candidate
// even when every other call has a size; its result's toolUseResult fills
// bytes_real alone, leaving the delivered size as it is. A result with no
// toolUseResult cannot, so one call marker names it, and once marked it is no
// candidate. A second run writes nothing either way.
func TestRecoverQuietSizesAnEarlierRebuiltCall(t *testing.T) {
	earlier := func(t *testing.T, useResult string) quietStore {
		t.Helper()
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		// Every other call gets its size first, so only the rebuilt call is open.
		if first := q.recover(t); first.Calls != 2 {
			t.Fatalf("first RecoverQuiet = %+v, want the 2 recorded calls settled", first)
		}
		result := resultWithUseResult("toolu_lost", "preview of the output", useResult, start.Add(7*time.Second))
		if useResult == "" {
			result = quietResultLine("toolu_lost", "preview of the output", false, start.Add(7*time.Second))
		}
		q.writeTranscript(t, q.main,
			promptLine("prompt-1", secretPrompt, start),
			toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)),
			textLine("msg_main", secretMessage, 77, start.Add(2*time.Second)),
			quietResultLine(q.toolMain, failedResult, true, start.Add(3*time.Second)),
			toolUseLine("msg_lost", "toolu_lost", 9, start.Add(6*time.Second)),
			result,
		)
		if err := os.Chtimes(q.main, start, start); err != nil {
			t.Fatal(err)
		}
		rebuilt := RebuiltCall("sess-1", "", "", TranscriptRequest{MessageID: "msg_lost", PromptID: "prompt-1", TS: start.Add(6 * time.Second).UnixMilli(), Cwd: "/tmp/demo-proj"}, "toolu_lost", "Bash")
		rebuilt.BytesDelivered, rebuilt.Failed = Ptr(int64(674)), Ptr(false)
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			return tx.UpsertCall(context.Background(), rebuilt, FillEmpty)
		}); err != nil {
			t.Fatal(err)
		}
		if got := q.candidates(t); len(got) != 1 {
			t.Fatalf("quietCandidates = %v, want the session: its rebuilt call has no real size", got)
		}
		return q
	}
	where := "tool_use_id = 'toolu_lost'"
	t.Run("its toolUseResult fills the real size", func(t *testing.T) {
		q := earlier(t, `{"stdout":"preview of the output","persistedOutputSize":4096}`)
		if first := q.recover(t); first.Sessions != 1 {
			t.Fatalf("RecoverQuiet = %+v, want the session recovered", first)
		}
		call := row(t, q.store, "calls", where)
		if call["bytes_real"] != int64(4096) || call["bytes_delivered"] != int64(674) || call["failed"] != int64(0) || call["source"] != SourceTranscript || call["error"] != nil {
			t.Fatalf("call = %v, want bytes_real 4096 with bytes_delivered 674, failed 0 and source transcript untouched", call)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0", n)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Errorf("quietCandidates = %v, want none once sized", got)
		}
		if again := q.recover(t); again.Sessions != 0 || again.Calls != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := row(t, q.store, "calls", where); !reflect.DeepEqual(call, after) {
			t.Fatalf("second RecoverQuiet changed the call:\nbefore %v\nafter  %v", call, after)
		}
	})
	t.Run("no toolUseResult: one call marker", func(t *testing.T) {
		q := earlier(t, "")
		if first := q.recover(t); first.Unfillable != 1 {
			t.Fatalf("RecoverQuiet = %+v, want 1 unfillable call", first)
		}
		fault := row(t, q.store, "faults", "stage = 'transcript' AND tool_use_id = 'toolu_lost'")
		if fault == nil || fault["error"] != "call toolu_lost: "+UnfilledCall {
			t.Fatalf("fault = %v, want the call marker of toolu_lost", fault)
		}
		call := row(t, q.store, "calls", where)
		if call["bytes_real"] != nil || call["bytes_delivered"] != int64(674) {
			t.Errorf("call = %v, want bytes_real NULL and bytes_delivered 674", call)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Errorf("quietCandidates = %v, want none once marked", got)
		}
		if again := q.recover(t); again.Sessions != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if n := count(t, q.store, markers); n != 1 {
			t.Errorf("faults = %d, want 1", n)
		}
		if after := row(t, q.store, "calls", where); !reflect.DeepEqual(call, after) {
			t.Fatalf("second RecoverQuiet changed the call:\nbefore %v\nafter  %v", call, after)
		}
	})
}

func TestRecoverQuietFillsAgentMetaWithoutWaiting(t *testing.T) {
	for _, test := range []struct {
		name       string
		meta       string
		directory  bool
		parent     any
		agentType  any
		transcript *string
		moved      bool
		wantParent any
		wantType   any
		wantCount  int
		skipped    string // the Skipped entry each pass names, after "session sess-1: {sub-agent transcript}: "
	}{
		{name: "live session", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, wantParent: "toolu_meta", wantType: "Explore", wantCount: 1},
		{name: "meta absent"},
		{name: "meta directory", directory: true, skipped: "read sub-agent meta: read {meta}: is a directory"},
		{name: "meta bad JSON", meta: `{`, skipped: "sub-agent meta {meta}: unexpected end of JSON input"},
		{name: "meta empty", meta: `{}`},
		{name: "parent kept type filled", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, parent: "toolu_kept", wantParent: "toolu_kept", wantType: "Explore", wantCount: 1},
		{name: "type kept parent filled", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, agentType: "general-purpose", wantParent: "toolu_meta", wantType: "general-purpose", wantCount: 1},
		// No stored path: the transcript is found under the seat, as recovery finds it.
		{name: "transcript NULL", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, transcript: Ptr("NULL"), wantParent: "toolu_meta", wantType: "Explore", wantCount: 1},
		{name: "transcript empty", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, transcript: Ptr(""), wantParent: "toolu_meta", wantType: "Explore", wantCount: 1},
		{name: "type kept no parent named", meta: `{"agentType":"Explore"}`, agentType: "general-purpose", wantType: "general-purpose"},
		{name: "moved transcript", meta: `{"agentType":"Explore","toolUseId":"toolu_meta"}`, moved: true, wantParent: "toolu_meta", wantType: "Explore", wantCount: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := newQuietStore(t, time.Minute, 0)
			ctx := context.Background()
			meta := strings.TrimSuffix(q.sub, ".jsonl") + ".meta.json"
			if test.directory {
				if err := os.Mkdir(meta, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if test.meta != "" {
				// Claude Code's gym S2 meta shape: agentType and toolUseId.
				if err := os.WriteFile(meta, []byte(test.meta), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := q.store.Batch(ctx, func(tx *Tx) error {
				if _, err := tx.tx.ExecContext(ctx, `INSERT INTO agents(agent_id, session_id, parent_tool_use_id, agent_type) VALUES('a1', 'sess-1', ?1, ?2)`, test.parent, test.agentType); err != nil {
					return err
				}
				if test.transcript != nil {
					var path any = *test.transcript
					if *test.transcript == "NULL" {
						path = nil
					}
					_, err := tx.tx.ExecContext(ctx, `UPDATE sessions SET transcript_path = ?1, seat_dir = ?2 WHERE session_id = 'sess-1'`, path, filepath.Dir(filepath.Dir(filepath.Dir(q.main))))
					return err
				}
				if test.moved {
					_, err := tx.tx.ExecContext(ctx, `UPDATE sessions SET transcript_path = ?1, seat_dir = ?2 WHERE session_id = 'sess-1'`, filepath.Join(t.TempDir(), "missing", "sess-1.jsonl"), filepath.Dir(filepath.Dir(filepath.Dir(q.main))))
					return err
				}
				if _, err := tx.tx.ExecContext(ctx, `INSERT INTO sessions(session_id, transcript_path) VALUES('sess-no-path', '')`); err != nil {
					return err
				}
				_, err := tx.tx.ExecContext(ctx, `INSERT INTO agents(agent_id, session_id) VALUES('a2', 'sess-no-path')`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			pass := func() RecoverSummary {
				t.Helper()
				if test.skipped == "" {
					return q.recover(t)
				}
				summary, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter)
				if err != nil {
					t.Fatalf("RecoverQuiet: %v", err)
				}
				want := "session sess-1: " + q.sub + ": " + strings.ReplaceAll(test.skipped, "{meta}", meta)
				if len(summary.Skipped) != 1 || summary.Skipped[0].Error() != want {
					t.Errorf("RecoverQuiet skipped %v, want [%s]", summary.Skipped, want)
				}
				return summary
			}
			first := pass()
			if first.Parents != test.wantCount || first.Sessions != 0 {
				t.Errorf("RecoverQuiet Parents = %d, Sessions = %d; want %d, 0", first.Parents, first.Sessions, test.wantCount)
			}
			agent := row(t, q.store, "agents", "agent_id = 'a1'")
			if agent["parent_tool_use_id"] != test.wantParent || agent["agent_type"] != test.wantType {
				t.Errorf("agent parent = %v, type = %v; want %v, %v", agent["parent_tool_use_id"], agent["agent_type"], test.wantParent, test.wantType)
			}
			if n := count(t, q.store, markers); n != 0 {
				t.Errorf("faults = %d, want 0", n)
			}
			if test.transcript == nil && !test.moved {
				unread := row(t, q.store, "agents", "agent_id = 'a2'")
				if unread["parent_tool_use_id"] != nil || unread["agent_type"] != nil {
					t.Errorf("transcript-less agent parent = %v, type = %v; want NULL, NULL", unread["parent_tool_use_id"], unread["agent_type"])
				}
			}
			if again := pass(); again.Parents != 0 || again.Sessions != 0 {
				t.Errorf("second RecoverQuiet Parents = %d, Sessions = %d; want 0, 0", again.Parents, again.Sessions)
			}
		})
	}
}

func TestRecoverQuietAgentMetaStoreErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		sql  string
		want string
	}{
		{name: "scan", sql: `INSERT INTO agents(agent_id, session_id) VALUES(NULL, 'sess-1')`, want: "scan an agent missing meta"},
		{name: "upsert", sql: `CREATE TRIGGER refuse_agent_meta BEFORE UPDATE ON agents BEGIN SELECT RAISE(ABORT, 'test meta fill failure'); END`, want: "test meta fill failure"},
		{name: "query", sql: `DROP TABLE agents`, want: "list agents missing meta"},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := newQuietStore(t, time.Minute, 0)
			ctx := context.Background()
			if _, err := q.store.DB().ExecContext(ctx, `INSERT INTO agents(agent_id, session_id) VALUES('a1', 'sess-1')`); err != nil {
				t.Fatal(err)
			}
			// Claude Code's gym S2 meta shape: agentType and toolUseId.
			if err := os.WriteFile(strings.TrimSuffix(q.sub, ".jsonl")+".meta.json", []byte(`{"agentType":"Explore","toolUseId":"toolu_meta"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := q.store.DB().ExecContext(ctx, test.sql); err != nil {
				t.Fatal(err)
			}
			summary, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("RecoverQuiet error = %v, want %s", err, test.want)
			}
			if summary.Parents != 0 || summary.Sessions != 0 || len(summary.Skipped) != 0 {
				t.Errorf("RecoverQuiet Parents = %d, Sessions = %d, Skipped = %d; want 0, 0, 0", summary.Parents, summary.Sessions, len(summary.Skipped))
			}
			if test.name == "upsert" {
				agent := row(t, q.store, "agents", "agent_id = 'a1'")
				if agent["parent_tool_use_id"] != nil || agent["agent_type"] != nil {
					t.Errorf("failed fill parent = %v, type = %v; want NULL, NULL", agent["parent_tool_use_id"], agent["agent_type"])
				}
			}
		})
	}
}

// taskNoticeLine copies gym S2 main-transcript lines 38 (attachment.type,
// attachment.origin.kind, attachment.prompt) and 50 (origin.kind,
// message.content): both have a top-level timestamp and string notice body.
func taskNoticeLine(kind, agentID, status string, at time.Time) string {
	body := "<task-notification><task-id>" + agentID + "</task-id><status>" + status +
		"</status><summary>" + secretPrompt + "</summary><result>" + secretResult +
		"</result><usage><total_tokens>999999</total_tokens><tool_uses>999</tool_uses></usage></task-notification>"
	if kind == "attachment" {
		return fmt.Sprintf(`{"type":"attachment","timestamp":%q,"attachment":{"type":"queued_command","origin":{"kind":"task-notification"},"prompt":%q,"usage":{"totalTokens":999999,"toolUses":999}}}`, stamp(at), body)
	}
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"origin":{"kind":"task-notification"},"message":{"role":"user","content":%q}}`, stamp(at), body)
}

func TestRecoverQuietEndsAnAgentTurnAtItsNotice(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour).Truncate(time.Millisecond)
	notice := start.Add(20 * time.Second)
	for _, test := range []struct {
		name, kind, agent, status, badLine                        string
		offset                                                    time.Duration
		woken, several, ended, live, noID, noStatus, noTranscript bool
	}{
		{name: "attachment notice", kind: "attachment"},
		{name: "user-entry notice", kind: "user"},
		{name: "failed status", status: "failed"},
		{name: "killed status", status: "killed"},
		{name: "woken agent", woken: true},
		{name: "several notices after the start", several: true},
		{name: "notice exactly at the start", offset: -20 * time.Second},
		{name: "notice before the start only", offset: -time.Second * 21},
		{name: "another agent", agent: "a2"},
		{name: "without task-id", noID: true},
		{name: "without status", noStatus: true},
		{name: "transcript turn end exists", ended: true, offset: -18 * time.Second},
		// An assistant line with no message id, or whose content is no block
		// list, costs that line (or its tool uses) alone: the stop still
		// settles at the turn end, its totals kept.
		{name: "an id-less message beside the turn end", ended: true, offset: -18 * time.Second, badLine: "id-less"},
		{name: "a message whose content is no block list", ended: true, offset: -18 * time.Second, badLine: "text content"},
		{name: "notice usage differs"},
		{name: "privacy"},
		{name: "live session", live: true},
		// A background agent failing before it wrote its transcript still gets
		// a notice: no totals to read, so the turn is marked once, as before.
		{name: "no agent transcript", noTranscript: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind, agent, status := test.kind, test.agent, test.status
			if kind == "" {
				kind = "attachment"
			}
			if agent == "" {
				agent = "a1"
			}
			if status == "" {
				status = "completed"
			}
			noticeAt := notice.Add(test.offset)
			line := taskNoticeLine(kind, agent, status, noticeAt)
			if test.noID {
				line = strings.Replace(line, "<task-id>a1</task-id>", "", 1)
			}
			if test.noStatus {
				line = strings.Replace(line, "<status>completed</status>", "", 1)
			}
			mainLines := []string{line}
			if test.woken {
				mainLines = append(mainLines, taskNoticeLine(kind, "a1", status, start.Add(-time.Second)))
			}
			if test.several {
				// Deliberately out of time order: choose the earliest, not first.
				mainLines = append([]string{taskNoticeLine(kind, "a1", status, noticeAt.Add(time.Second))}, mainLines...)
			}
			subLines := []string{toolUseLine("msg_sub", "toolu_sub", 31, start.Add(time.Second)),
				quietResultLine("toolu_sub", secretResult, true, start.Add(1500*time.Millisecond)),
				strings.Replace(textLine("msg_sub", secretMessage, 77, start.Add(2*time.Second)), `"role":"assistant",`, `"role":"assistant","stop_reason":null,`, 1)}
			if test.offset == -20*time.Second {
				for i := range subLines {
					for _, offset := range []time.Duration{time.Second, 1500 * time.Millisecond, 2 * time.Second} {
						subLines[i] = strings.ReplaceAll(subLines[i], stamp(start.Add(offset)), stamp(start))
					}
				}
			}
			if test.woken {
				subLines = append([]string{endTurnLine("msg_old", 3, start.Add(-2*time.Second))}, subLines...)
			}
			wantEnd := noticeAt.UnixMilli()
			if test.ended {
				wantEnd = start.Add(3 * time.Second).UnixMilli()
				subLines = append(subLines, endTurnLine("msg_sub", 77, start.Add(3*time.Second)))
			}
			badAt := len(strings.Join(subLines, "\n")) + 1
			switch test.badLine {
			case "id-less":
				subLines = append(subLines, strings.Replace(textLine("msg_sub", secretMessage, 5, start.Add(4*time.Second)), `"id":"msg_sub",`, "", 1))
			case "text content":
				subLines = append(subLines, strings.Replace(textLine("msg_more", secretMessage, 5, start.Add(4*time.Second)),
					`[{"type":"text","text":`+fmt.Sprintf("%q", secretMessage)+`}]`, fmt.Sprintf("%q", secretMessage), 1))
			}
			ctx := context.Background()
			q := newUnfilledStore(t, 2*time.Hour, start.Add(-time.Minute), mainLines, subLines, func(tx *Tx) error {
				if _, err := tx.tx.ExecContext(ctx, `INSERT INTO agents(agent_id, session_id, started) VALUES('a1', 'sess-1', ?)`, start.UnixMilli()); err != nil {
					return err
				}
				events := []Event{{EventID: "agent-start", Event: EventSubagentStart, SessionID: Ptr("sess-1"), AgentID: Ptr("a1"), TS: start.UnixMilli()}}
				if test.woken {
					events = append(events,
						Event{EventID: "old-start", Event: EventSubagentStart, SessionID: Ptr("sess-1"), AgentID: Ptr("a1"), TS: start.Add(-3 * time.Second).UnixMilli()},
						Event{EventID: "old-stop", Event: EventSubagentStop, SessionID: Ptr("sess-1"), AgentID: Ptr("a1"), TS: start.Add(-2 * time.Second).UnixMilli()})
				}
				for _, event := range events {
					if _, err := tx.InsertEvent(ctx, event); err != nil {
						return err
					}
				}
				return tx.RebuildAgentTurns(ctx, "a1")
			})
			if test.live {
				if err := q.store.Batch(ctx, func(tx *Tx) error {
					return tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: q.now.Add(-time.Minute).UnixMilli()})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.noTranscript {
				if err := os.Remove(q.sub); err != nil {
					t.Fatal(err)
				}
			}
			summary, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter)
			if err != nil {
				t.Fatalf("RecoverQuiet: %v", err)
			}
			unfilled := test.offset < -20*time.Second || test.agent == "a2" || test.noID || test.noStatus || test.noTranscript
			var skipped, wantSkipped []string
			for _, entry := range summary.Skipped {
				skipped = append(skipped, entry.Error())
			}
			bad := fmt.Sprintf("session sess-1: %[1]s: 1 undecodable transcript line(s) skipped, the first: transcript %[1]s at byte %[2]d: ", q.sub, badAt)
			switch test.badLine {
			case "id-less":
				wantSkipped = []string{bad + "assistant message carries no id"}
			case "text content":
				wantSkipped = []string{
					bad + `assistant message "msg_more": content is not a block list: json: cannot unmarshal string into Go value of type []callmeter.toolUseBlock`,
					bad + `message "msg_more": content is not a block list: json: cannot unmarshal string into Go value of type []callmeter.contentBlock`,
				}
			}
			if !reflect.DeepEqual(skipped, wantSkipped) {
				t.Fatalf("RecoverQuiet skipped %q, want %q", skipped, wantSkipped)
			}
			if test.live || unfilled {
				wantFaults := 0
				if unfilled {
					wantFaults = 1
				}
				if summary.AgentStops != 0 || summary.Unfillable != wantFaults || count(t, q.store, markers) != wantFaults {
					t.Fatalf("RecoverQuiet = %+v, want no stops and %d unfillable faults", summary, wantFaults)
				}
				if turn := row(t, q.store, "agent_turns", "agent_id = 'a1' AND stopped IS NULL"); turn == nil {
					t.Fatal("open turn was closed")
				}
				if unfilled {
					if fault := row(t, q.store, "faults", "stage = 'transcript'"); fault["error"] != "agent a1 turn 1 open: "+UnfilledAgentStop {
						t.Fatal("unfilled stop fault text changed")
					}
					if again := q.recover(t); again.Unfillable != 0 || count(t, q.store, markers) != 1 {
						t.Fatal("unfillable turn was marked again")
					}
				}
				return
			}
			if summary.AgentStops != 1 || summary.Unfillable != 0 || count(t, q.store, markers) != 0 {
				t.Fatalf("RecoverQuiet = %+v, want 1 stop and no faults", summary)
			}
			stop := row(t, q.store, "events", "event = 'SubagentStop' AND detail = ?", RecoveredDetail)
			if stop == nil || stop["ts"] != wantEnd || stop["detail"] != RecoveredDetail {
				t.Fatalf("stop = %v, want recovered stop at %d", stop, wantEnd)
			}
			seq := 1
			if test.woken {
				seq = 2
			}
			turn := row(t, q.store, "agent_turns", "agent_id = 'a1' AND seq = ?", seq)
			if turn["stopped"] != wantEnd || turn["stop_event_id"] != stop["event_id"] {
				t.Fatal("agent turn did not close at the recovered stop")
			}
			if test.woken && row(t, q.store, "agent_turns", "agent_id = 'a1' AND seq = 1")["stopped"] != start.Add(-2*time.Second).UnixMilli() {
				t.Fatal("earlier turn changed")
			}
			totals, err := ReadAgentTotals(q.sub, "")
			if err != nil && !(test.badLine != "" && LinesSkipped(err)) {
				t.Fatal(err)
			}
			agentRow := row(t, q.store, "agents", "agent_id = 'a1'")
			if agentRow["total_tokens"] != totals.TotalTokens || agentRow["tool_uses"] != totals.ToolUses {
				t.Fatal("agent totals differ from its own transcript")
			}
			assertNoTranscriptText(t, q.store)
			if again := q.recover(t); again.AgentStops != 0 || again.Unfillable != 0 {
				t.Fatal("recovery repeated the stop")
			}
		})
	}
}

// TestRecoverQuietMarksAnOpenAgentTurnOnce: a sub-agent's latest turn with no
// SubagentStop, transcript turn end or qualifying task notice is marked once
// by one transcript fault. Its parent Agent call and type come from the meta
// file. A later hook reopens the turn; a transcript turn end rebuilds its
// missing SubagentStop at that end line's own ts, once.
func TestRecoverQuietMarksAnOpenAgentTurnOnce(t *testing.T) {
	want := "agent a1 turn 1 open: " + UnfilledAgentStop
	open := func(t *testing.T, subLines ...string) quietStore {
		t.Helper()
		q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
		start := q.now.Add(-2 * time.Hour)
		if subLines != nil {
			q.writeTranscript(t, q.sub, subLines...)
		}
		meta := strings.TrimSuffix(q.sub, ".jsonl") + ".meta.json"
		if err := os.WriteFile(meta, []byte(`{"agentType":"Explore","toolUseId":"toolu_parent"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{q.sub, meta} {
			if err := os.Chtimes(file, start, start); err != nil {
				t.Fatal(err)
			}
		}
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			if _, err := tx.tx.ExecContext(context.Background(), `INSERT INTO agents(agent_id, session_id, started) VALUES('a1', 'sess-1', ?1)`, start.UnixMilli()); err != nil {
				return err
			}
			_, err := tx.tx.ExecContext(context.Background(), `INSERT INTO agent_turns(agent_id, seq, session_id, started) VALUES('a1', 1, 'sess-1', ?1)`, start.UnixMilli())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return q
	}
	marked := func(t *testing.T) quietStore {
		t.Helper()
		q := open(t)
		if first := q.recover(t); first.Unfillable != 1 || first.Parents != 1 {
			t.Fatalf("RecoverQuiet = %+v, want 1 unfillable (the open turn) and 1 agent linked", first)
		}
		lastHook := row(t, q.store, "sessions", "session_id = 'sess-1'")["last_ts"]
		if fault := row(t, q.store, "faults", "stage = 'transcript'"); fault == nil || fault["error"] != want || fault["ts"] != lastHook {
			t.Fatalf("fault = %v, want %q at %v (the session's last hook)", fault, want, lastHook)
		}
		if agent := row(t, q.store, "agents", "agent_id = 'a1'"); agent["parent_tool_use_id"] != "toolu_parent" || agent["agent_type"] != "Explore" {
			t.Errorf("agent = %v, want parent toolu_parent and type Explore from its meta file", agent)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Fatalf("quietCandidates after the marker = %v, want none", got)
		}
		before := q.snapshot(t)
		if again := q.recover(t); again.Sessions != 0 || again.Unfillable != 0 || again.Parents != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
			t.Fatalf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
		}
		return q
	}
	t.Run("marked once", func(t *testing.T) { marked(t) })
	t.Run("a later hook reopens it", func(t *testing.T) {
		q := marked(t)
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			return tx.TouchSession(context.Background(), Session{SessionID: "sess-1", TS: q.now.Add(time.Second).UnixMilli()})
		}); err != nil {
			t.Fatal(err)
		}
		turns, err := q.store.unmarkedOpenAgentTurns(context.Background(), "sess-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 || turns[0].agentID != "a1" || turns[0].seq != 1 {
			t.Errorf("unmarkedOpenAgentTurns after a later hook = %+v, want a1's turn 1", turns)
		}
	})
	t.Run("a turn end in its transcript is no open turn", func(t *testing.T) {
		start := time.Now().Add(-2 * time.Hour)
		q := open(t, toolUseLine("msg_sub", "toolu_sub", 31, start.Add(4*time.Second)),
			quietResultLine("toolu_sub", secretResult, false, start.Add(5*time.Second)),
			textLine("msg_sub_end", secretMessage, 3, start.Add(6*time.Second)),
			endTurnLine("msg_sub_end", 7, start.Add(6500*time.Millisecond)))
		if first := q.recover(t); first.AgentStops != 1 {
			t.Errorf("RecoverQuiet = %+v, want 1 agent stop rebuilt", first)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0: the transcript shows the turn's end", n)
		}
		end := start.Add(6500 * time.Millisecond).UnixMilli() // the end line's own ts, not the message's first line
		stop := row(t, q.store, "events", "event = 'SubagentStop'")
		if stop == nil || stop["agent_id"] != "a1" || stop["session_id"] != "sess-1" || stop["ts"] != end || stop["detail"] != RecoveredDetail {
			t.Fatalf("SubagentStop event = %v, want agent a1 of sess-1 at %d, %s", stop, end, RecoveredDetail)
		}
		turn := row(t, q.store, "turns", "event = 'SubagentStop'")
		if turn == nil || turn["event_id"] != stop["event_id"] || turn["agent_id"] != "a1" || turn["ts"] != end || turn["last_assistant_message_bytes"] != nil {
			t.Errorf("SubagentStop turn = %v, want the event's id, agent a1 at %d, no reply size", turn, end)
		}
		agentTurn := row(t, q.store, "agent_turns", "agent_id = 'a1'")
		if agentTurn["stopped"] != end || agentTurn["stop_event_id"] != stop["event_id"] || count(t, q.store, "agent_turns") != 1 {
			t.Errorf("agent turn = %v, want its one turn stopped at %d by the rebuilt event", agentTurn, end)
		}
		agent := row(t, q.store, "agents", "agent_id = 'a1'")
		if agent["stopped"] != end || agent["tool_uses"] != int64(1) || agent["total_tokens"] == nil {
			t.Errorf("agent = %v, want stopped at %d, 1 tool use and its tokens from the transcript", agent, end)
		}
		if reply := row(t, q.store, "requests", "request_id = 'msg_sub_end'"); reply == nil || reply["agent_id"] != "a1" {
			t.Errorf("reply request = %v, want msg_sub_end of agent a1", reply)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Fatalf("quietCandidates after the rebuild = %v, want none", got)
		}
		before := q.snapshot(t)
		events := count(t, q.store, "events")
		if again := q.recover(t); again.Sessions != 0 || again.AgentStops != 0 || again.Unfillable != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := q.snapshot(t); !reflect.DeepEqual(before, after) || count(t, q.store, "events") != events {
			t.Fatalf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// TestRecoverQuietRebuildsALostTurnEnd: a session whose turn-end hook was lost
// (a headless exit cancels the async Stop hook) and that never reached a
// SessionEnd that could rebuild it gets its turn end from the transcript once
// quiet: a Stop, events and turns rows, when the answer is on disk; a
// StopFailure, never a Stop, when the turn ended on an API error; nothing for a
// turn whose answer is not on disk, or a session still written to. Once: a
// second pass writes nothing.
func TestRecoverQuietRebuildsALostTurnEnd(t *testing.T) {
	ctx := context.Background()
	start := time.Now().Add(-2 * time.Hour)
	answered := strings.Replace(textLine("msg_end", secretMessage, 9, start.Add(3*time.Second)),
		`"role":"assistant",`, `"role":"assistant","stop_reason":"end_turn",`, 1)
	refused := `{"type":"assistant","timestamp":"` + stamp(start.Add(2*time.Second)) + `","isApiErrorMessage":true,"error":"rate_limit",` +
		`"message":{"id":"msg-err","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","content":[{"type":"text","text":"` + secretMessage + `"}]}}`
	seed := func(t *testing.T, written time.Time, lines ...string) *Store {
		t.Helper()
		store := openTestStore(t)
		path := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-1.jsonl")
		quietStore{}.writeTranscript(t, path, lines...)
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
		if err := store.Batch(ctx, func(tx *Tx) error {
			if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: start.UnixMilli(), TranscriptPath: Ptr(path),
				SeatDir: Ptr("/tmp/demo-seat")}); err != nil {
				return err
			}
			_, err := tx.InsertEvent(ctx, promptEvent("u1", "sess-1", start.UnixMilli()))
			return err
		}); err != nil {
			t.Fatalf("seed the session: %v", err)
		}
		return store
	}
	pass := func(t *testing.T, store *Store) RecoverSummary {
		t.Helper()
		summary, err := store.RecoverQuiet(ctx, time.Now(), QuietAfter)
		if err != nil || len(summary.Skipped) != 0 {
			t.Fatalf("RecoverQuiet = %+v, %v", summary, err)
		}
		return summary
	}
	ends := func(store *Store) string {
		return keys(t, store.DB(), `SELECT e.event || '/' || COALESCE(e.prompt_id, '-') || '@' || (e.ts - `+fmt.Sprint(start.UnixMilli())+`) || '/' ||
			COALESCE(e.error_type, '-') || '/' || e.detail || '/' || (SELECT count(*) FROM turns t WHERE t.event_id = e.event_id)
			FROM events e WHERE e.event IN ('Stop', 'StopFailure') ORDER BY e.event`)
	}
	t.Run("answer on disk", func(t *testing.T) {
		store := seed(t, start.Add(time.Minute), promptLine("prompt-1", secretPrompt, start), answered)
		if got := pass(t, store); got.Sessions != 1 {
			t.Errorf("first RecoverQuiet = %+v, want 1 session", got)
		}
		want := "Stop/p-u1@3000/-/" + RecoveredDetail + "/1"
		if got := ends(store); got != want {
			t.Errorf("turn ends = %q, want %q", got, want)
		}
		if got := pass(t, store); got.Sessions != 0 {
			t.Errorf("second RecoverQuiet = %+v, want 0 sessions", got)
		}
		if got := ends(store); got != want {
			t.Errorf("turn ends after a second pass = %q, want %q", got, want)
		}
		var text int
		if err := store.DB().QueryRow(`SELECT count(*) FROM events WHERE detail LIKE '%' || ? || '%'`, secretMessage).Scan(&text); err != nil || text != 0 {
			t.Errorf("events holding the answer's text = %d, %v; want 0", text, err)
		}
	})
	t.Run("API error on disk", func(t *testing.T) {
		store := seed(t, start.Add(time.Minute), promptLine("prompt-1", secretPrompt, start), refused)
		pass(t, store)
		if got, want := ends(store), "StopFailure/p-u1@2000/rate_limit/"+RecoveredDetail+"/0"; got != want {
			t.Errorf("turn ends = %q, want %q", got, want)
		}
	})
	t.Run("answer not on disk", func(t *testing.T) {
		store := seed(t, start.Add(time.Minute), promptLine("prompt-1", secretPrompt, start),
			toolUseLine("msg_tool", "toolu_x", 5, start.Add(time.Second)))
		pass(t, store)
		if got := ends(store); got != "" {
			t.Errorf("turn ends = %q, want none", got)
		}
	})
	t.Run("transcript still written to", func(t *testing.T) {
		store := seed(t, time.Now(), promptLine("prompt-1", secretPrompt, start), answered)
		pass(t, store)
		if got := ends(store); got != "" {
			t.Errorf("turn ends = %q, want none: the session is not quiet", got)
		}
	})
}

// TestRecoverQuietWritesAWokenAgentsLostReply: an agent woken after its turn
// ended answered with one text reply whose line its SubagentStop read too
// early, and that stop was the agent's last: no later hook reads the reply.
// Every other row of the session is settled, so only the agent turn with no
// request between the previous stop and its own makes the session a
// candidate; recovery writes the reply, and a second pass finds nothing.
func TestRecoverQuietWritesAWokenAgentsLostReply(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	now := time.Now()
	start := now.Add(-2 * time.Hour)
	dir := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj")
	main := filepath.Join(dir, "sess-1.jsonl")
	sub := filepath.Join(dir, "sess-1", "subagents", "agent-a1.jsonl")
	q := quietStore{store: store, now: now}
	q.writeTranscript(t, main,
		promptLine("prompt-1", secretPrompt, start),
		textLine("msg_main", secretMessage, 12, start.Add(time.Second)),
	)
	q.writeTranscript(t, sub,
		promptLine("prompt-a1", secretPrompt, start.Add(2*time.Second)),
		textLine("msg_first", secretMessage, 20, start.Add(3*time.Second)),
		promptLine("prompt-wake", secretPrompt, start.Add(10*time.Second)),
		textLine("msg_lost", secretMessage, 60, start.Add(11*time.Second)),
	)
	for _, file := range []string{main, sub} {
		if err := os.Chtimes(file, start, start); err != nil {
			t.Fatalf("set mtime of %s: %v", file, err)
		}
	}
	firstStop, lastStop := start.Add(4*time.Second).UnixMilli(), start.Add(11*time.Second+43*time.Millisecond).UnixMilli()
	err := store.Batch(ctx, func(tx *Tx) error {
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: start.Add(-time.Minute).UnixMilli(), TranscriptPath: Ptr(main)}); err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: lastStop}); err != nil {
			return err
		}
		// Every request the hooks read, as their sweeps wrote it: all but the
		// woken turn's reply.
		for _, file := range []string{main, sub} {
			requests, _, err := ReadRequests(file)
			if err != nil {
				return err
			}
			for _, read := range requests {
				if read.MessageID == "msg_lost" {
					continue
				}
				request := Request{RequestID: read.MessageID, SessionID: Ptr("sess-1"), PromptID: presentString(read.PromptID),
					Pending: Ptr(false), Source: Ptr(SourceHook)}
				if file == sub {
					request.AgentID = Ptr("a1")
				}
				ApplyUsage(&request, read.RequestUsage)
				if err := tx.SettleRequest(ctx, request, read.ToolUseIDs, 0); err != nil {
					return err
				}
			}
		}
		_, err := tx.tx.ExecContext(ctx, `INSERT INTO agent_turns (agent_id, seq, session_id, agent_type, started, stopped)
			VALUES ('a1', 1, 'sess-1', 'Explore', ?1, ?2), ('a1', 2, 'sess-1', 'Explore', ?3, ?4)`,
			start.Add(2*time.Second).UnixMilli(), firstStop, start.Add(10*time.Second).UnixMilli(), lastStop)
		return err
	})
	if err != nil {
		t.Fatalf("seed the session: %v", err)
	}
	if summary := q.recover(t); summary.Sessions != 1 || summary.Requests != 1 {
		t.Fatalf("RecoverQuiet = %+v, want 1 session and 1 request: the woken turn's reply", summary)
	}
	lost := row(t, store, "requests", "request_id = 'msg_lost'")
	if lost["agent_id"] != "a1" || lost["output_tokens"] != int64(60) || lost["source"] != SourceTranscript || lost["calls"] != int64(0) {
		t.Errorf("recovered reply = agent %v output %v source %v calls %v, want a1, 60, %s, 0",
			lost["agent_id"], lost["output_tokens"], lost["source"], lost["calls"], SourceTranscript)
	}
	if again := q.recover(t); again.Sessions != 0 || again.Requests != 0 {
		t.Errorf("second RecoverQuiet = %+v, want nothing: every agent turn has its request", again)
	}
}

// TestRecoverQuietMarksASessionWithNoSessionEnd: Claude Code may end a session
// without running its SessionEnd hooks. Once quiet, a session whose latest run
// (from its latest SessionStart on) has no SessionEnd gets end_reason
// EndReasonNever, never a silent NULL, beside the turn end and calls recovery
// settles; once: a second pass writes nothing. A SessionEnd of the latest run
// keeps its reason; one of an earlier run only does not. A lost SessionEnd of
// the session (a binary or terminated fault naming it and the session) gets
// end_reason EndReasonLost, once, never over a stored reason; one naming no
// session within a minute of its last hook leaves the end unknown (NULL),
// never "never" nor "lost"; so does a session still running. A session whose
// transcript is gone is marked too.
func TestRecoverQuietMarksASessionWithNoSessionEnd(t *testing.T) {
	ctx := context.Background()
	start := time.Now().Add(-2 * time.Hour)
	answered := strings.Replace(textLine("msg_end", secretMessage, 9, start.Add(3*time.Second)),
		`"role":"assistant",`, `"role":"assistant","stop_reason":"end_turn",`, 1)
	at := func(d time.Duration) int64 { return start.Add(d).UnixMilli() }
	event := func(id, name string, d time.Duration) Event {
		e := Event{EventID: id, Event: name, SessionID: Ptr("sess-1"), TS: at(d)}
		if name == EventSessionEnd {
			e.Reason = Ptr("other")
		}
		if name == EventSessionStart {
			e.Source = Ptr("startup")
		}
		return e
	}
	seed := func(t *testing.T, written time.Time, transcript bool, events []Event, faults ...Fault) *Store {
		t.Helper()
		store := openTestStore(t)
		path := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-1.jsonl")
		if transcript {
			quietStore{}.writeTranscript(t, path, promptLine("prompt-1", secretPrompt, start.Add(time.Second)), answered)
			if err := os.Chtimes(path, written, written); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Batch(ctx, func(tx *Tx) error {
			if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: at(0), TranscriptPath: Ptr(path)}); err != nil {
				return err
			}
			if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: at(10 * time.Second)}); err != nil {
				return err
			}
			for _, e := range events {
				if _, err := tx.InsertEvent(ctx, e); err != nil {
					return err
				}
			}
			return tx.RefreshSession(ctx, "sess-1")
		}); err != nil {
			t.Fatalf("seed the session: %v", err)
		}
		for _, f := range faults {
			if err := store.AddFault(ctx, f); err != nil {
				t.Fatalf("AddFault: %v", err)
			}
		}
		return store
	}
	pass := func(t *testing.T, store *Store) RecoverSummary {
		t.Helper()
		summary, err := store.RecoverQuiet(ctx, time.Now(), QuietAfter)
		if err != nil || len(summary.Skipped) != 0 {
			t.Fatalf("RecoverQuiet = %+v, %v", summary, err)
		}
		return summary
	}
	endReason := func(t *testing.T, store *Store) string {
		t.Helper()
		var reason sql.NullString
		if err := store.DB().QueryRow(`SELECT end_reason FROM sessions WHERE session_id = 'sess-1'`).Scan(&reason); err != nil {
			t.Fatalf("read end_reason: %v", err)
		}
		if !reason.Valid {
			return "<NULL>"
		}
		return reason.String
	}
	quiet := start.Add(time.Minute)
	prompted := []Event{event("s1", EventSessionStart, 0), promptEvent("u1", "sess-1", at(time.Second))}
	t.Run("no SessionEnd", func(t *testing.T) {
		store := seed(t, quiet, true, prompted)
		if got := pass(t, store); got.Sessions != 1 || got.TurnEnds != 1 {
			t.Errorf("first RecoverQuiet = %+v, want 1 session and its turn end", got)
		}
		if got := endReason(t, store); got != EndReasonNever {
			t.Errorf("end_reason = %q, want %q", got, EndReasonNever)
		}
		if got := pass(t, store); got.Sessions != 0 {
			t.Errorf("second RecoverQuiet = %+v, want 0 sessions", got)
		}
		if got := endReason(t, store); got != EndReasonNever {
			t.Errorf("end_reason after a second pass = %q, want %q", got, EndReasonNever)
		}
	})
	t.Run("SessionEnd of the latest run", func(t *testing.T) {
		store := seed(t, quiet, true, append(slices.Clone(prompted), event("e1", EventSessionEnd, 5*time.Second)))
		pass(t, store)
		if got := endReason(t, store); got != "other" {
			t.Errorf("end_reason = %q, want the hook's other", got)
		}
	})
	t.Run("SessionEnd of an earlier run only", func(t *testing.T) {
		store := seed(t, quiet, true, append(slices.Clone(prompted),
			event("e1", EventSessionEnd, 2*time.Second), event("s2", EventSessionStart, 4*time.Second)))
		pass(t, store)
		if got := endReason(t, store); got != EndReasonNever {
			t.Errorf("end_reason = %q, want %q: the resumed run never ended", got, EndReasonNever)
		}
	})
	t.Run("lost SessionEnd in its SessionStart's second", func(t *testing.T) {
		// A missed.log line is stamped in whole seconds, so the fault of a
		// SessionEnd lost within a second of its SessionStart reads earlier
		// than that start; it is still this run's.
		late := event("s1", EventSessionStart, 0)
		late.TS = at(0)/1000*1000 + 999
		store := seed(t, quiet, true, []Event{late, promptEvent("u1", "sess-1", at(time.Second))},
			Fault{TS: at(0) / 1000 * 1000, SessionID: "sess-1",
				Stage: StageTerminated, Error: EventSessionEnd + ": " + outcome.TerminatedByStoreBusy})
		if got := pass(t, store); got.LostEnds != 1 || got.NoEnds != 0 {
			t.Errorf("RecoverQuiet = %+v, want its lost end", got)
		}
		if got := endReason(t, store); got != EndReasonLost {
			t.Errorf("end_reason = %q, want %q", got, EndReasonLost)
		}
	})
	t.Run("lost SessionEnd of the session", func(t *testing.T) {
		store := seed(t, quiet, true, prompted, Fault{TS: at(11 * time.Second), SessionID: "sess-1",
			Stage: StageTerminated, Error: EventSessionEnd + ": " + outcome.TerminatedReason + "SIGTERM"})
		if got := pass(t, store); got.Sessions != 1 || got.LostEnds != 1 || got.NoEnds != 0 {
			t.Errorf("first RecoverQuiet = %+v, want 1 session and its lost end", got)
		}
		if got := endReason(t, store); got != EndReasonLost {
			t.Errorf("end_reason = %q, want %q: its SessionEnd ran and was lost", got, EndReasonLost)
		}
		if got := pass(t, store); got.Sessions != 0 {
			t.Errorf("second RecoverQuiet = %+v, want 0 sessions", got)
		}
	})
	t.Run("lost SessionEnd of the session, a reason stored", func(t *testing.T) {
		store := seed(t, quiet, true, append(slices.Clone(prompted),
			event("e1", EventSessionEnd, 2*time.Second), event("s2", EventSessionStart, 4*time.Second)),
			Fault{TS: at(11 * time.Second), SessionID: "sess-1",
				Stage: StageTerminated, Error: EventSessionEnd + ": " + outcome.TerminatedReason + "SIGTERM"})
		pass(t, store)
		if got := endReason(t, store); got != "other" {
			t.Errorf("end_reason = %q, want the stored other: a lost end never overwrites a reason", got)
		}
	})
	t.Run("lost SessionEnd of the session, transcript gone", func(t *testing.T) {
		store := seed(t, quiet, false, prompted, Fault{TS: at(11 * time.Second), SessionID: "sess-1",
			Stage: StageBinary, Error: EventSessionEnd + ": binary unavailable"})
		if got := pass(t, store); got.Sessions != 1 || got.LostEnds != 1 {
			t.Errorf("RecoverQuiet = %+v, want 1 session and its lost end", got)
		}
		if got := endReason(t, store); got != EndReasonLost {
			t.Errorf("end_reason = %q, want %q", got, EndReasonLost)
		}
	})
	t.Run("lost SessionEnd naming no session", func(t *testing.T) {
		store := seed(t, quiet, true, prompted, Fault{TS: at(30 * time.Second),
			Stage: StageBinary, Error: EventSessionEnd + ": binary unavailable"})
		pass(t, store)
		if got := endReason(t, store); got != "<NULL>" {
			t.Errorf("end_reason = %q, want NULL: a lost SessionEnd naming no session a minute after its last hook may be its own, "+
				"never known to be", got)
		}
	})
	t.Run("lost SessionEnd of another time", func(t *testing.T) {
		store := seed(t, quiet, true, prompted, Fault{TS: at(30 * time.Minute),
			Stage: StageBinary, Error: EventSessionEnd + ": binary unavailable"})
		pass(t, store)
		if got := endReason(t, store); got != EndReasonNever {
			t.Errorf("end_reason = %q, want %q: the lost SessionEnd is past its reach", got, EndReasonNever)
		}
	})
	t.Run("still running", func(t *testing.T) {
		store := seed(t, time.Now(), true, prompted)
		pass(t, store)
		if got := endReason(t, store); got != "<NULL>" {
			t.Errorf("end_reason = %q, want NULL: the session is not quiet", got)
		}
	})
	t.Run("transcript gone", func(t *testing.T) {
		store := seed(t, quiet, false, prompted)
		if got := pass(t, store); got.Sessions != 1 {
			t.Errorf("RecoverQuiet = %+v, want 1 session", got)
		}
		if got := endReason(t, store); got != EndReasonNever {
			t.Errorf("end_reason = %q, want %q", got, EndReasonNever)
		}
	})
}

// unfilledAgentText and unfilledStopText are the fault texts the markers carry,
// as Go formats them: the SQL of agentTurnMarker and stopReplyMarker must produce
// the same bytes (docs/testing.md § Bug classes, Privacy: ids and counts only).
func unfilledAgentText(agentID string, stopped int64) string {
	return fmt.Sprintf("agent %s turn stopped %d: %s", agentID, stopped, UnfilledAgentTurn)
}

func unfilledStopText(promptID, eventID string) string {
	return fmt.Sprintf("prompt %s Stop %s: %s", promptID, eventID, UnfilledStopReply)
}

// TestRecoverQuietSettlesACutRunWhoseEventIsStored: a hook that ended a turn or
// a chat, stored its event and was stopped in its transcript reads lost nothing
// once a quiet chat's transcripts were read in full: its loss becomes one
// filled in from the transcript, its fault row kept. Any other cut run stays a
// loss.
func TestRecoverQuietSettlesACutRunWhoseEventIsStored(t *testing.T) {
	ctx := context.Background()
	const end = EventSessionEnd // newUnfilledStore's own, 2 h ago
	type cut struct {
		event, agent string
		after        time.Duration // after that SessionEnd
		cause        outcome.Cause
	}
	for name, tc := range map[string]struct {
		cut     cut
		events  []Event // TS is ms after that SessionEnd
		age     time.Duration
		badLine bool
		reason  string
		settled bool
	}{
		"a SessionEnd stopped by a signal":           {cut: cut{end, "", time.Second, outcome.Signal}, settled: true},
		"a SessionEnd that spent its budget":         {cut: cut{end, "", 0, outcome.BudgetSpent}, settled: true},
		"its line stamped in the event's own second": {cut: cut{end, "", -time.Second, outcome.Signal}, settled: true},
		"a line older than the event":                {cut: cut{end, "", -1001 * time.Millisecond, outcome.Signal}},
		"the longest a run is given after its event": {cut: cut{end, "", 10 * time.Second, outcome.Signal}, settled: true},
		"a line too late to be that event's":         {cut: cut{end, "", 10001 * time.Millisecond, outcome.Signal}},
		"a later chat run's end":                     {cut: cut{end, "", 3 * time.Second, outcome.Signal}, events: []Event{{Event: EventSessionStart, TS: 1000}}},
		"a Stop stopped by a signal":                 {cut: cut{EventStop, "", 2 * time.Second, outcome.Signal}, events: []Event{{Event: EventStop, TS: 1000}}, settled: true},
		"a later turn's Stop":                        {cut: cut{EventStop, "", 3 * time.Second, outcome.Signal}, events: []Event{{Event: EventStop, TS: 1000}, {Event: "UserPromptSubmit", TS: 2000}}},
		"a line saying nothing was stored": {cut: cut{EventStop, "", 2 * time.Second, outcome.Signal}, events: []Event{{Event: EventStop, TS: 1000}},
			reason: outcome.TerminatedReason + "SIGTERM" + outcome.BeforeStoring + " (pid 7)"},
		"a Stop never stored":                      {cut: cut{EventStop, "", time.Second, outcome.Signal}},
		"a sub-agent's stop":                       {cut: cut{EventSubagentStop, "a1", 2 * time.Second, outcome.Signal}, events: []Event{{Event: EventSubagentStop, AgentID: Ptr("a1"), TS: 1000}}, settled: true},
		"another sub-agent's stop":                 {cut: cut{EventSubagentStop, "a2", 2 * time.Second, outcome.Signal}, events: []Event{{Event: EventSubagentStop, AgentID: Ptr("a1"), TS: 1000}}},
		"a hook that ends nothing":                 {cut: cut{"PreCompact", "", 2 * time.Second, outcome.Signal}, events: []Event{{Event: "PreCompact", TS: 1000}}},
		"a transcript that cannot be read in full": {cut: cut{end, "", time.Second, outcome.Signal}, badLine: true},
		"a chat still writing its transcript":      {cut: cut{end, "", time.Second, outcome.Signal}, age: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now().Add(-2 * time.Hour)
			lines := []string{endTurnLine("msg_end", 9, start)}
			if tc.badLine {
				lines = append(lines, `{"type":"assistant","message":`)
			}
			if tc.age == 0 {
				tc.age = 2 * time.Hour
			}
			var fault Fault
			q := newUnfilledStore(t, tc.age, start.Add(-time.Minute), lines, nil, func(tx *Tx) error { return nil })
			var ended int64
			if err := q.store.DB().QueryRow("SELECT ts FROM events WHERE event_id = 'end'").Scan(&ended); err != nil {
				t.Fatal(err)
			}
			if err := q.store.Batch(ctx, func(tx *Tx) error {
				for i, e := range tc.events {
					e.EventID, e.SessionID, e.TS = fmt.Sprintf("e%d", i), Ptr("sess-1"), ended+e.TS
					if e.Event == "UserPromptSubmit" {
						e.PromptID = Ptr("prompt-2")
					}
					if _, err := tx.InsertEvent(ctx, e); err != nil {
						return err
					}
				}
				fault = Fault{TS: ended + tc.cut.after.Milliseconds(), SessionID: "sess-1", AgentID: tc.cut.agent, Stage: StageTerminated,
					Error: tc.cut.event + ": " + cmp.Or(tc.reason, "the reason"), Op: "hook." + tc.cut.event, Outcome: outcome.Cut, Cause: tc.cut.cause}
				_, err := tx.addMissedLine(ctx, missedLine{fault: fault})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter); err != nil {
				t.Fatalf("RecoverQuiet: %v", err)
			}
			verdict := fmt.Sprintf("cut %s", tc.cut.cause)
			if tc.settled {
				verdict = "lost recovered"
			}
			op := "hook." + tc.cut.event
			got := keys(t, q.store.DB(), "SELECT outcome || ' ' || cause || ' ' || n || ' ' || first_ts FROM run_counts WHERE op = '"+op+"'")
			if want := fmt.Sprintf("%s 1 %d", verdict, fault.TS); got != want {
				t.Errorf("run_counts of %s = %q, want %q", op, got, want)
			}
			got = keys(t, q.store.DB(), "SELECT outcome || ' ' || cause || ' ' || ts || ' ' || stage || ' ' || error FROM faults WHERE op = '"+op+"'")
			if want := fmt.Sprintf("%s %d %s %s", verdict, fault.TS, StageTerminated, fault.Error); got != want {
				t.Errorf("faults of %s = %q, want %q", op, got, want)
			}
			if tc.settled {
				if left := q.candidates(t); len(left) != 0 {
					t.Errorf("candidates after the settle = %+v, want none", left)
				}
			}
		})
	}
}

// newUnfilledStore is a quiet session whose only open row is what seed adds: its
// SessionEnd is stored (so endMissing is false) and no call, pending request or
// prompt is left, so a candidate is one by seed's rows alone. Its first hook is
// firstTS, its transcripts were last written mtimeAge before now.
func newUnfilledStore(t *testing.T, mtimeAge time.Duration, firstTS time.Time, mainLines, subLines []string, seed func(tx *Tx) error) quietStore {
	t.Helper()
	ctx := context.Background()
	q := quietStore{store: openTestStore(t), now: time.Now(), firstTS: firstTS.UnixMilli()}
	dir := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj")
	q.main = filepath.Join(dir, "sess-1.jsonl")
	q.sub = filepath.Join(dir, "sess-1", "subagents", "agent-a1.jsonl")
	q.writeTranscript(t, q.main, mainLines...)
	files := []string{q.main}
	if subLines != nil {
		q.writeTranscript(t, q.sub, subLines...)
		files = append(files, q.sub)
	}
	mtime := q.now.Add(-mtimeAge)
	for _, file := range files {
		if err := os.Chtimes(file, mtime, mtime); err != nil {
			t.Fatalf("set mtime of %s: %v", file, err)
		}
	}
	err := q.store.Batch(ctx, func(tx *Tx) error {
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: q.firstTS, TranscriptPath: Ptr(q.main)}); err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: q.now.Add(-2 * time.Hour).UnixMilli()}); err != nil {
			return err
		}
		if _, err := tx.InsertEvent(ctx, Event{EventID: "end", Event: EventSessionEnd, SessionID: Ptr("sess-1"),
			TS: q.now.Add(-2 * time.Hour).UnixMilli(), Reason: Ptr("other")}); err != nil {
			return err
		}
		return seed(tx)
	})
	if err != nil {
		t.Fatalf("seed the unfilled session: %v", err)
	}
	return q
}

func (q quietStore) candidates(t *testing.T) []quietSession {
	t.Helper()
	got, err := q.store.quietCandidates(context.Background(), q.now.Add(-QuietAfter).UnixMilli(), RecoverScope{})
	if err != nil {
		t.Fatalf("quietCandidates: %v", err)
	}
	return got
}

// unfilledTurnEndText is the fault text the turn-end marker carries, as Go
// formats it: the SQL of turnEndMarker must produce the same bytes.
func unfilledTurnEndText(promptID, eventID string) string {
	return fmt.Sprintf("prompt %s UserPromptSubmit %s: %s", promptID, eventID, UnfilledTurnEnd)
}

// submitPrompt stores a main-chat UserPromptSubmit event.
func submitPrompt(tx *Tx, eventID, promptID string, at time.Time) error {
	_, err := tx.InsertEvent(context.Background(), Event{EventID: eventID, Event: "UserPromptSubmit", SessionID: Ptr("sess-1"),
		PromptID: Ptr(promptID), TS: at.UnixMilli()})
	return err
}

func stopTurn(tx *Tx, eventID, promptID string, at time.Time) error {
	_, err := tx.InsertTurn(context.Background(), Turn{EventID: eventID, Event: EventStop, SessionID: Ptr("sess-1"),
		PromptID: Ptr(promptID), TS: at.UnixMilli(), LastAssistantMessageBytes: Ptr(int64(42))})
	return err
}

// endTurnLine is a text reply that ended its turn.
func endTurnLine(messageID string, output int, at time.Time) string {
	return strings.Replace(textLine(messageID, secretMessage, output, at), `"role":"assistant",`, `"role":"assistant","stop_reason":"end_turn",`, 1)
}

// TestRecoverQuietBackfillsAStopsReplyNeverStored: a main-chat Stop is stored
// (its hook ran) but the turn's final text reply never was, so the Stop's own
// turn end made turnEndMissing false and nothing made the session a candidate.
// The Stop with a reply size and no final request of its prompt is one; recovery
// writes the reply from the transcript, carrying the prompt, and once it is
// there the session is no candidate.
func TestRecoverQuietBackfillsAStopsReplyNeverStored(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour)
	q := newUnfilledStore(t, 2*time.Hour, start.Add(-time.Minute),
		[]string{promptLine("prompt-P", secretPrompt, start), endTurnLine("msg_reply", 9, start.Add(2*time.Second))}, nil,
		func(tx *Tx) error { return stopTurn(tx, "stop-1", "prompt-P", start.Add(3*time.Second)) })
	if got := q.candidates(t); len(got) != 1 {
		t.Fatalf("quietCandidates = %v, want the session: its Stop has no final reply request", got)
	}
	if summary := q.recover(t); summary.Sessions != 1 || summary.Requests != 1 || summary.Unfillable != 0 {
		t.Fatalf("RecoverQuiet = %+v, want 1 session and the 1 reply request, nothing unfillable", summary)
	}
	reply := row(t, q.store, "requests", "request_id = 'msg_reply'")
	if reply == nil || reply["prompt_id"] != "prompt-P" || reply["stop_reason"] != "end_turn" || reply["agent_id"] != nil ||
		reply["source"] != SourceTranscript {
		t.Errorf("recovered reply = %v, want prompt prompt-P, end_turn, no agent, source %s", reply, SourceTranscript)
	}
	if got := q.candidates(t); len(got) != 0 {
		t.Errorf("quietCandidates after recovery = %v, want none", got)
	}
	if again := q.recover(t); again.Sessions != 0 || again.Requests != 0 || again.Unfillable != 0 {
		t.Errorf("second RecoverQuiet = %+v, want nothing", again)
	}
	if n := count(t, q.store, markers); n != 0 {
		t.Errorf("faults = %d, want 0: the reply was filled", n)
	}
}

// TestRecoverQuietMarksAnUnfillableAgentTurnOnce: an agent turn with a stop and
// no request in its span whose transcript holds only a reply older than the
// session's first hook (requestUnsettled never reports it) is read in full and still
// cannot be filled: one transcript fault says so, and the session stops being a
// candidate, so a later report never reads it again.
func TestRecoverQuietMarksAnUnfillableAgentTurnOnce(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour)
	stopped := start.Add(time.Second).UnixMilli()
	q := newUnfilledStore(t, 2*time.Hour, start,
		[]string{promptLine("prompt-1", secretPrompt, start)},
		[]string{promptLine("prompt-a1", secretPrompt, start.Add(-3*time.Minute)), textLine("msg_old", secretMessage, 20, start.Add(-2*time.Minute))},
		func(tx *Tx) error {
			_, err := tx.tx.ExecContext(context.Background(), `INSERT INTO agent_turns (agent_id, seq, session_id, agent_type, started, stopped)
				VALUES ('a1', 1, 'sess-1', 'Explore', ?1, ?2)`, start.Add(-3*time.Minute).UnixMilli(), stopped)
			return err
		})
	if got := q.candidates(t); len(got) != 1 {
		t.Fatalf("quietCandidates = %v, want the session: its agent turn has no request", got)
	}
	if summary := q.recover(t); summary.Sessions != 1 || summary.Requests != 0 || summary.Unfillable != 1 {
		t.Fatalf("RecoverQuiet = %+v, want 1 session, 0 requests, 1 unfillable", summary)
	}
	fault := row(t, q.store, "faults", "stage = 'transcript'")
	if fault == nil || fault["session_id"] != "sess-1" || fault["ts"] != stopped || fault["error"] != unfilledAgentText("a1", stopped) {
		t.Errorf("fault = %v, want session sess-1, ts %d, error %q", fault, stopped, unfilledAgentText("a1", stopped))
	}
	if n := count(t, q.store, "requests"); n != 0 {
		t.Errorf("requests = %d, want 0: the only reply predates the session", n)
	}
	if got := q.candidates(t); len(got) != 0 {
		t.Errorf("quietCandidates after the marker = %v, want none", got)
	}
	if again := q.recover(t); again.Sessions != 0 || again.Unfillable != 0 {
		t.Errorf("second RecoverQuiet = %+v, want nothing", again)
	}
	if n := count(t, q.store, markers); n != 1 {
		t.Errorf("faults = %d, want 1: the marker is recorded once", n)
	}
}

// TestRecoverQuietMarksAnUnfillableStopOnce: the same for a Stop whose prompt
// has no reply request and whose main transcript holds none at or after the
// session's first hook.
func TestRecoverQuietMarksAnUnfillableStopOnce(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour)
	stopAt := start.Add(time.Second)
	q := newUnfilledStore(t, 2*time.Hour, start,
		[]string{promptLine("prompt-P", secretPrompt, start.Add(-3*time.Minute)), endTurnLine("msg_old", 9, start.Add(-2*time.Minute))}, nil,
		func(tx *Tx) error { return stopTurn(tx, "stop-1", "prompt-P", stopAt) })
	if got := q.candidates(t); len(got) != 1 {
		t.Fatalf("quietCandidates = %v, want the session: its Stop has no final reply request", got)
	}
	if summary := q.recover(t); summary.Sessions != 1 || summary.Requests != 0 || summary.Unfillable != 1 {
		t.Fatalf("RecoverQuiet = %+v, want 1 session, 0 requests, 1 unfillable", summary)
	}
	fault := row(t, q.store, "faults", "stage = 'transcript'")
	if want := unfilledStopText("prompt-P", "stop-1"); fault == nil || fault["session_id"] != "sess-1" ||
		fault["ts"] != stopAt.UnixMilli() || fault["error"] != want {
		t.Errorf("fault = %v, want session sess-1, ts %d, error %q", fault, stopAt.UnixMilli(), want)
	}
	if n := count(t, q.store, "requests"); n != 0 {
		t.Errorf("requests = %d, want 0: the only reply predates the session", n)
	}
	if got := q.candidates(t); len(got) != 0 {
		t.Errorf("quietCandidates after the marker = %v, want none", got)
	}
	if again := q.recover(t); again.Sessions != 0 || again.Unfillable != 0 {
		t.Errorf("second RecoverQuiet = %+v, want nothing", again)
	}
	if n := count(t, q.store, markers); n != 1 {
		t.Errorf("faults = %d, want 1: the marker is recorded once", n)
	}
}

// TestRecoverQuietMarksAnUnendedPromptOnce: a latest prompt with no Stop or
// StopFailure whose quiet main transcript shows no turn end after it is read
// once: one transcript fault names the prompt and the session stops being a
// candidate, so a later report never reads the transcript again. A later prompt
// or any later hook makes it a candidate again.
func TestRecoverQuietMarksAnUnendedPromptOnce(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour)
	// toolu_x, the call running when the session went quiet, has its row: this
	// test is about the prompt alone (TestRecoverQuietRebuildsAnUnrecordedCall).
	seed := func(tx *Tx) error {
		if err := tx.UpsertCall(context.Background(), Call{ToolUseID: "toolu_x", SessionID: Ptr("sess-1"), RequestID: Ptr("msg_tool"),
			Tool: Ptr("Bash"), BytesReal: Ptr(int64(3)), Source: Ptr(SourceHook)}, Overwrite); err != nil {
			return err
		}
		return submitPrompt(tx, "prompt-ev", "prompt-P", start)
	}
	want := unfilledTurnEndText("prompt-P", "prompt-ev")
	// marked is a store whose prompt recovery has marked, after its first pass.
	marked := func(t *testing.T, mainLines ...string) quietStore {
		t.Helper()
		q := newUnfilledStore(t, 2*time.Hour, start.Add(-time.Minute), mainLines, nil, seed)
		if got := q.candidates(t); len(got) != 1 {
			t.Fatalf("quietCandidates = %v, want the session: its latest prompt has no turn end", got)
		}
		if summary := q.recover(t); summary.Unfillable != 1 {
			t.Fatalf("RecoverQuiet = %+v, want 1 unfillable: the unended prompt", summary)
		}
		// The fault sits inside the session's own span: at its last hook, not at the
		// report's marking time.
		lastHook := row(t, q.store, "sessions", "session_id = 'sess-1'")["last_ts"]
		fault := row(t, q.store, "faults", "stage = 'transcript'")
		if fault == nil || fault["session_id"] != "sess-1" || fault["ts"] != lastHook || fault["error"] != want {
			t.Fatalf("fault = %v, want session sess-1, ts %v (the session's last hook), error %q", fault, lastHook, want)
		}
		if got := q.candidates(t); len(got) != 0 {
			t.Fatalf("quietCandidates after the marker = %v, want none", got)
		}
		before := q.snapshot(t)
		if again := q.recover(t); again.Sessions != 0 || again.Unfillable != 0 || again.TurnEnds != 0 {
			t.Fatalf("second RecoverQuiet = %+v, want nothing", again)
		}
		if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
			t.Fatalf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
		}
		if n := count(t, q.store, markers); n != 1 {
			t.Fatalf("faults = %d, want 1: the marker is recorded once", n)
		}
		return q
	}
	running := []string{promptLine("prompt-P", secretPrompt, start), toolUseLine("msg_tool", "toolu_x", 5, start.Add(time.Second))}
	t.Run("a tool call and no turn end", func(t *testing.T) {
		marked(t, running...)
	})
	t.Run("a turn end older than the prompt", func(t *testing.T) {
		// The last message is an earlier turn's answer: RecoverTurnEnd refuses it.
		q := marked(t, promptLine("prompt-old", secretPrompt, start.Add(-3*time.Minute)), endTurnLine("msg_old", 9, start.Add(-2*time.Minute)))
		if n := count(t, q.store, "turns"); n != 0 {
			t.Errorf("turns = %d, want 0: the earlier answer is no turn end of this prompt", n)
		}
	})
	t.Run("a later prompt", func(t *testing.T) {
		q := marked(t, running...)
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			return submitPrompt(tx, "prompt-ev2", "prompt-Q", start.Add(time.Minute))
		}); err != nil {
			t.Fatal(err)
		}
		if got := q.candidates(t); len(got) != 1 {
			t.Errorf("quietCandidates after a later prompt = %v, want the session again", got)
		}
	})
	t.Run("a later hook", func(t *testing.T) {
		q := marked(t, running...)
		if err := q.store.Batch(context.Background(), func(tx *Tx) error {
			return tx.TouchSession(context.Background(), Session{SessionID: "sess-1", TS: q.now.Add(time.Second).UnixMilli()})
		}); err != nil {
			t.Fatal(err)
		}
		got, err := q.store.quietCandidates(context.Background(), q.now.Add(2*time.Hour).UnixMilli(), RecoverScope{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Errorf("quietCandidates after a later hook = %v, want the session again", got)
		}
	})
}

// TestRecoverQuietMarksNothingForALiveOrUnreadSession: a marker says recovery
// read every transcript in full. A session still written to is not read, and one
// whose sub-agent transcript cannot be read is not read in full: neither is
// marked, and the session stays a candidate.
func TestRecoverQuietMarksNothingForALiveOrUnreadSession(t *testing.T) {
	start := time.Now().Add(-2 * time.Hour)
	seedStop := func(tx *Tx) error { return stopTurn(tx, "stop-1", "prompt-P", start.Add(time.Second)) }
	old := []string{promptLine("prompt-P", secretPrompt, start.Add(-3*time.Minute)), endTurnLine("msg_old", 9, start.Add(-2*time.Minute))}
	t.Run("live", func(t *testing.T) {
		q := newUnfilledStore(t, 0, start, old, nil, seedStop)
		if summary := q.recover(t); summary.Sessions != 0 || summary.Requests != 0 || summary.Unfillable != 0 {
			t.Errorf("RecoverQuiet = %+v, want nothing for a live session", summary)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0", n)
		}
		if got := q.candidates(t); len(got) != 1 {
			t.Errorf("quietCandidates = %v, want the live session kept", got)
		}
	})
	t.Run("live with an unended prompt", func(t *testing.T) {
		q := newUnfilledStore(t, 0, start, []string{promptLine("prompt-P", secretPrompt, start)}, nil,
			func(tx *Tx) error { return submitPrompt(tx, "prompt-ev", "prompt-P", start) })
		if summary := q.recover(t); summary.Sessions != 0 || summary.Unfillable != 0 {
			t.Errorf("RecoverQuiet = %+v, want nothing for a live session", summary)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0: a live session's prompt may still end", n)
		}
	})
	t.Run("unreadable sub-agent transcript", func(t *testing.T) {
		q := newUnfilledStore(t, 2*time.Hour, start, old, []string{`{"type":"assistant" broken`}, seedStop)
		summary, err := q.store.RecoverQuiet(context.Background(), q.now, QuietAfter)
		if err != nil {
			t.Fatalf("RecoverQuiet: %v", err)
		}
		if len(summary.Skipped) != 1 || summary.Unfillable != 0 {
			t.Errorf("RecoverQuiet = %+v, want the one skipped transcript and no marker", summary)
		}
		if n := count(t, q.store, markers); n != 0 {
			t.Errorf("faults = %d, want 0: a transcript was not read", n)
		}
	})
}

// TestRecoverQuietSizesAHookCallFromItsToolUseResult: a hook-written call whose
// PostToolUse was lost (store busy) and that no Stop or SessionEnd sweep
// settled, its row the PreToolUse's alone or the batch's too, gets the real
// size PostToolUse would have stored: RealBytes of its result line's
// toolUseResult, not the delivered text's length. With no result on disk the
// call marker stands for it. A batch row with no ts (stored before every hook
// set one) keeps its batch size alone: recovery has no hook time to give it a
// ts, and sizing it would leave a sized call with none. Only sizes are stored,
// and a second pass writes nothing.
func TestRecoverQuietSizesAHookCallFromItsToolUseResult(t *testing.T) {
	stdout := secretResult + strings.Repeat("-", 40) // the delivered text is cut short of it
	for _, c := range []struct {
		name                string
		batch, noTS, result bool
	}{
		{name: "PreToolUse row only", result: true},
		{name: "batch row", batch: true, result: true},
		{name: "batch row with no ts", batch: true, noTS: true, result: true},
		{name: "no result on disk"},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
			start := time.UnixMilli(q.callTS)
			lines := []string{
				promptLine("prompt-1", secretPrompt, start),
				toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)),
				textLine("msg_main", secretMessage, 77, start.Add(2*time.Second)),
			}
			if c.result {
				lines = append(lines, fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":%q,"tool_use_id":%q}]},"toolUseResult":{"stdout":%q,"stderr":"","interrupted":false,"isImage":false},"timestamp":%q,"cwd":"/tmp/demo-proj","sessionId":"sess-1"}`,
					secretResult, q.toolMain, stdout, stamp(start.Add(3*time.Second))))
			}
			q.writeTranscript(t, q.main, lines...)
			mtime := q.now.Add(-2 * time.Hour)
			if err := os.Chtimes(q.main, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			if c.batch {
				if err := q.store.UpsertCall(context.Background(), Call{ToolUseID: q.toolMain,
					BytesDelivered: Ptr(int64(len(secretResult))), RequestID: Ptr("msg_main")}, Overwrite); err != nil {
					t.Fatal(err)
				}
			}
			if c.noTS {
				if _, err := q.store.DB().Exec("UPDATE calls SET ts = NULL WHERE tool_use_id = ?", q.toolMain); err != nil {
					t.Fatal(err)
				}
			}
			q.recover(t)

			main := row(t, q.store, "calls", "tool_use_id = ?", q.toolMain)
			marks := row(t, q.store, "faults", "tool_use_id = ? AND stage = ? AND error LIKE ?", q.toolMain, StageTranscript, "call "+q.toolMain+": %")
			switch {
			case c.noTS:
				// Its real size is looked up all the same; its ts stays unknown.
				if main["bytes_real"] != int64(len(stdout)) || main["ts"] != nil || main["bytes_delivered"] != int64(len(secretResult)) {
					t.Errorf("ts-less batch call = bytes_real %v ts %v bytes_delivered %v, want %d, NULL, %d",
						main["bytes_real"], main["ts"], main["bytes_delivered"], len(stdout), len(secretResult))
				}
			case c.result:
				if main["bytes_real"] != int64(len(stdout)) || main["bytes_delivered"] != int64(len(secretResult)) || main["failed"] != int64(0) {
					t.Errorf("main call = bytes_real %v bytes_delivered %v failed %v, want %d (its toolUseResult's stdout), %d, 0",
						main["bytes_real"], main["bytes_delivered"], main["failed"], len(stdout), len(secretResult))
				}
				if marks != nil {
					t.Errorf("a sized call was marked: %v", marks)
				}
			default:
				if main["bytes_real"] != nil || marks == nil {
					t.Errorf("main call with no result = bytes_real %v, marker %v: want NULL and the call marker", main["bytes_real"], marks)
				}
			}
			for _, column := range []string{"input", "error"} {
				if text := fmt.Sprint(main[column]); strings.Contains(text, secretResult) {
					t.Errorf("calls.%s holds the result text", column)
				}
			}

			before := q.snapshot(t)
			if again := q.recover(t); again.Calls != 0 {
				t.Errorf("second RecoverQuiet = %+v, want 0 calls", again)
			}
			if after := q.snapshot(t); !reflect.DeepEqual(before, after) {
				t.Errorf("second RecoverQuiet changed the store:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// Walker C: a long-lived session whose early rows were pruned gets them back
// from recovery, which reads from sessions.first_ts.
func TestRecoverQuietNeverResurrectsPrunedRows(t *testing.T) {
	ctx := context.Background()
	q := quietStore{store: openTestStore(t), now: time.Now()}
	q.store.SetRetention(testRetention)
	dir := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj")
	q.main = filepath.Join(dir, "sess-1.jsonl")
	old := q.now.Add(-40 * 24 * time.Hour)
	recent := q.now.Add(-2 * time.Hour)
	q.writeTranscript(t, q.main,
		promptLine("prompt-old", secretPrompt, old),
		toolUseLine("msg_old", "toolu_old", 5, old.Add(time.Second)),
		quietResultLine("toolu_old", "ok", false, old.Add(2*time.Second)),
		promptLine("prompt-new", secretPrompt, recent),
		toolUseLine("msg_new", "toolu_new", 5, recent.Add(time.Second)),
		quietResultLine("toolu_new", "ok", false, recent.Add(2*time.Second)),
	)
	if err := os.Chtimes(q.main, recent, recent); err != nil {
		t.Fatal(err)
	}
	err := q.store.Batch(ctx, func(tx *Tx) error {
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: old.UnixMilli(), TranscriptPath: Ptr(q.main)}); err != nil {
			return err
		}
		if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: recent.Add(3 * time.Second).UnixMilli()}); err != nil {
			return err
		}
		for _, c := range []Call{
			{ToolUseID: "toolu_old", SessionID: Ptr("sess-1"), TS: Ptr(old.Add(time.Second).UnixMilli()), Tool: Ptr("Bash"), Source: Ptr(SourceHook),
				RequestID: Ptr("msg_old"), BytesReal: Ptr(int64(2)), BytesDelivered: Ptr(int64(2)), Failed: Ptr(false)},
			{ToolUseID: "toolu_new", SessionID: Ptr("sess-1"), TS: Ptr(recent.Add(time.Second).UnixMilli()), Tool: Ptr("Bash"), Source: Ptr(SourceHook),
				RequestID: Ptr("msg_new"), BytesReal: Ptr(int64(2)), BytesDelivered: Ptr(int64(2)), Failed: Ptr(false)},
		} {
			if err := tx.UpsertCall(ctx, c, Overwrite); err != nil {
				return err
			}
		}
		for _, r := range []Request{
			{RequestID: "msg_old", SessionID: Ptr("sess-1"), TS: Ptr(old.Add(time.Second).UnixMilli()), Pending: Ptr(false), Source: Ptr(SourceHook), Model: Ptr("m"), StopReason: Ptr("tool_use"), InputTokens: Ptr(int64(1)), CacheReadTokens: Ptr(int64(1)), CacheCreationTokens: Ptr(int64(1)), ContextTokens: Ptr(int64(3)), OutputTokens: Ptr(int64(5)), Calls: Ptr(int64(1))},
			{RequestID: "msg_new", SessionID: Ptr("sess-1"), TS: Ptr(recent.Add(time.Second).UnixMilli()), Pending: Ptr(false), Source: Ptr(SourceHook), Model: Ptr("m"), StopReason: Ptr("tool_use"), Calls: Ptr(int64(1))},
		} {
			if err := tx.UpsertRequest(ctx, r, Overwrite); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := q.store.Prune(ctx, q.now.Add(-testRetention))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("prune 1 removed %d rows; calls=%d requests=%d", removed, count(t, q.store, "calls"), count(t, q.store, "requests"))
	if row(t, q.store, "calls", "tool_use_id = 'toolu_old'") != nil {
		t.Fatalf("prune kept toolu_old")
	}
	summary, err := q.store.RecoverQuiet(ctx, q.now, QuietAfter)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Skipped) != 0 {
		t.Fatalf("RecoverQuiet skipped %v", summary.Skipped)
	}
	c := row(t, q.store, "calls", "tool_use_id = 'toolu_old'")
	r := row(t, q.store, "requests", "request_id = 'msg_old'")
	t.Logf("after recovery: toolu_old=%v", c != nil)
	t.Logf("after recovery: msg_old=%v", r != nil)
	if c != nil {
		t.Logf("resurrected call source=%v ts=%v", c["source"], c["ts"])
	}
	cutoff := q.now.Add(-testRetention).UnixMilli()
	for _, table := range []string{"calls", "requests"} {
		var expired int
		if err := q.store.DB().QueryRow("SELECT COUNT(*) FROM "+table+" WHERE ts < ?", cutoff).Scan(&expired); err != nil {
			t.Fatal(err)
		}
		if expired != 0 {
			t.Errorf("recovery resurrected pruned rows: %s has %d expired rows", table, expired)
		}
	}
	if row(t, q.store, "requests", "request_id = 'msg_new'") == nil {
		t.Error("recovery lost the recent request")
	}
	if c != nil || r != nil {
		t.Errorf("recovery resurrected pruned rows: call %v request %v", c != nil, r != nil)
	}
}

// Walker C: a session row pruned and archived, then the session resumed and
// pruned again: the newer row is deleted while the archive keeps the old copy.

func TestRecoverQuietResolvedPendingRefreshesSessionModel(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	ctx := context.Background()
	key := ProvisionalKey(q.toolMain)
	if err := q.store.Batch(ctx, func(tx *Tx) error {
		if err := tx.UpsertRequest(ctx, Request{RequestID: key, SessionID: Ptr("sess-1"), TS: Ptr(q.callTS), Pending: Ptr(true),
			Calls: Ptr(int64(1)), Source: Ptr(SourceHook)}, Overwrite); err != nil {
			return err
		}
		return tx.UpsertCall(ctx, Call{ToolUseID: q.toolMain, RequestID: Ptr(key), BytesDelivered: Ptr(int64(5))}, Overwrite)
	}); err != nil {
		t.Fatal(err)
	}
	q.recover(t)
	req := row(t, q.store, "requests", "request_id = 'msg_main'")
	sess := row(t, q.store, "sessions", "session_id = 'sess-1'")
	t.Logf("resolved main request model=%v agent=%v; sessions.model=%v", req["model"], req["agent_id"], sess["model"])
	if req["model"] == nil || sess["model"] != req["model"] {
		t.Errorf("sessions.model stays NULL after recovery resolved the session's only main-chat request to model %v", req["model"])
	}
}

func TestRecoverQuietReadsTheNewestTranscriptPath(t *testing.T) {
	for i, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
			start := time.UnixMilli(q.firstTS).Add(time.Minute)
			q.writeTranscript(t, q.main, promptLine("prompt-1", secretPrompt, start), endTurnLine("msg_end", 9, start.Add(time.Second)))
			if err := os.Chtimes(q.main, start, start); err != nil {
				t.Fatal(err)
			}
			// A second run names the current file; the first run's root is gone.
			if _, err := q.store.DB().Exec("DELETE FROM sessions"); err != nil {
				t.Fatal(err)
			}
			runs := []Session{
				{SessionID: "sess-1", TS: q.firstTS, TranscriptPath: Ptr(filepath.Join(t.TempDir(), "gone", "sess-1.jsonl"))},
				{SessionID: "sess-1", TS: start.UnixMilli(), TranscriptPath: Ptr(q.main)},
			}
			if reverse {
				runs[0], runs[1] = runs[1], runs[0]
			}
			touchSessionRuns(t, q.store, runs)
			putRows(t, q.store, []Event{promptEvent("u1", "sess-1", start.UnixMilli())}, nil)
			q.recover(t)
			if n := countWhere(t, q.store, "SELECT COUNT(*) FROM turns WHERE event = 'Stop' AND session_id = 'sess-1'"); n != 1 {
				t.Errorf("rebuilt Stop rows = %d, want 1", n)
			}
		})
	}
}

func TestRecoverQuietFindsAMovedTranscript(t *testing.T) {
	for _, stored := range []string{"moved", "gone", "none"} {
		t.Run("stored path "+stored, func(t *testing.T) {
			q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
			start := time.UnixMilli(q.firstTS).Add(time.Minute)
			q.writeTranscript(t, q.main, promptLine("prompt-1", secretPrompt, start), endTurnLine("msg_end", 9, start.Add(time.Second)))
			if err := os.Chtimes(q.main, start, start); err != nil {
				t.Fatal(err)
			}
			projects := filepath.Dir(filepath.Dir(q.main))
			if err := os.Rename(filepath.Dir(q.main), filepath.Join(projects, "-tmp-moved-proj")); err != nil {
				t.Fatal(err)
			}
			if stored != "moved" {
				var path any // none: the session never named its transcript, only its seat
				if stored == "gone" {
					path = filepath.Join(t.TempDir(), "gone", "sess-1.jsonl")
				}
				if _, err := q.store.DB().Exec("UPDATE sessions SET transcript_path = ?, seat_dir = ?", path, filepath.Dir(projects)); err != nil {
					t.Fatal(err)
				}
			}
			putRows(t, q.store, []Event{promptEvent("u1", "sess-1", start.UnixMilli())}, nil)
			q.recover(t)
			if n := countWhere(t, q.store, "SELECT COUNT(*) FROM turns WHERE event = 'Stop' AND session_id = 'sess-1'"); n != 1 {
				t.Errorf("rebuilt Stop rows = %d, want 1", n)
			}
		})
	}
}

func TestResolveTranscriptKeepsTheStoredPathOrFindsTheFirstMatch(t *testing.T) {
	root := t.TempDir()
	stored := filepath.Join(root, "old-projects", "old", "s1.jsonl")
	first := filepath.Join(root, "old-projects", "a", "s1.jsonl")
	second := filepath.Join(root, "old-projects", "z", "s1.jsonl")
	seat := filepath.Join(root, "seat")
	seatPath := filepath.Join(seat, "projects", "a", "s1.jsonl")
	for _, path := range []string{stored, second, first, seatPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	finder := &TranscriptFinder{}
	check := func(name, path, seatDir, session, want string) {
		t.Helper()
		if got, err := finder.Resolve(path, seatDir, session); got != want || err != nil {
			t.Errorf("%s: finder path = %q, %v, want %q", name, got, err, want)
		}
		if got, err := ResolveTranscript(path, seatDir, session); got != want || err != nil {
			t.Errorf("%s: resolved path = %q, want %q", name, got, want)
		}
	}
	check("existing stored path wins", stored, seat, "s1", stored)
	bad := filepath.Join(root, "[")
	if got, err := ResolveTranscript("", bad, "s1"); got != "" || !errors.Is(err, filepath.ErrBadPattern) {
		t.Errorf("a search that could not run = %q, %v; want its error", got, err)
	}
	if got, err := finder.Resolve("", bad, "s1"); got != "" || !errors.Is(err, filepath.ErrBadPattern) {
		t.Errorf("a finder's search that could not run = %q, %v; want its error", got, err)
	}
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	finder = &TranscriptFinder{}
	check("stored root first sorted match", stored, seat, "s1", first)
	dead := filepath.Join(root, "gone-projects", "old", "s1.jsonl")
	check("seat root fallback", dead, seat, "s1", seatPath)
	check("empty stored path", "", seat, "s1", seatPath)
	check("no match preserves stored path", stored, seat, "absent", stored)
	check("no recorded roots", "", "", "s1", "")
}

func TestRecoverQuietSettlesAnEditWithoutARealSize(t *testing.T) {
	for _, response := range noRealOutputResponses(t) {
		for _, state := range []string{"lost PostToolUse", "batch only", "rebuilt", "landed"} {
			t.Run(response.name+"/"+state, func(t *testing.T) {
				q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
				start := time.UnixMilli(q.callTS)
				use := strings.Replace(toolUseLine("msg_main", q.toolMain, 5, start.Add(time.Second)), `"name":"Bash"`, `"name":"`+response.tool+`"`, 1)
				use = strings.Replace(use, `"input":{"command":"false","description":"Fail"}`, `"input":`+string(response.input), 1)
				q.writeTranscript(t, q.main,
					promptLine("prompt-1", secretPrompt, start), use,
					textLine("msg_main", secretMessage, 77, start.Add(2*time.Second)),
					resultWithUseResult(q.toolMain, secretResult, string(response.raw), start.Add(3*time.Second)),
				)
				if err := os.Chtimes(q.main, start, start); err != nil {
					t.Fatal(err)
				}
				call := Call{ToolUseID: q.toolMain, Tool: Ptr(response.tool)}
				if state == "batch only" {
					call.BytesDelivered = Ptr(int64(len(secretResult)))
				}
				if state == "landed" {
					call.Failed = Ptr(false)
					call.RequestID = Ptr("msg_main")
				}
				if state == "rebuilt" {
					if _, err := q.store.DB().Exec("DELETE FROM calls WHERE tool_use_id = ?", q.toolMain); err != nil {
						t.Fatal(err)
					}
				} else if err := q.store.UpsertCall(context.Background(), call, Overwrite); err != nil {
					t.Fatal(err)
				}
				first := q.recover(t)
				main := row(t, q.store, "calls", "tool_use_id = ?", q.toolMain)
				if main["bytes_real"] != nil || main["failed"] != int64(0) {
					t.Errorf("real=%v failed=%v, want NULL, 0", main["bytes_real"], main["failed"])
				}
				if state != "landed" && main["bytes_delivered"] != int64(len(secretResult)) {
					t.Errorf("delivered=%v, want %d", main["bytes_delivered"], len(secretResult))
				}
				if first.Unfillable != 0 {
					t.Errorf("RecoverQuiet unfillable=%d, want 0", first.Unfillable)
				}
				var n int
				if err := q.store.DB().QueryRow("SELECT COUNT(*) FROM faults WHERE tool_use_id = ? AND error LIKE ?", q.toolMain, "%"+UnfilledCall+"%").Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Errorf("call markers=%d, want 0", n)
				}
				if calls, err := q.store.UnfinishedCalls(context.Background(), "sess-1"); err != nil {
					t.Fatal(err)
				} else {
					for _, c := range calls {
						if c.ToolUseID == q.toolMain {
							t.Error("landed call remains unfinished")
						}
					}
				}
				if candidates := q.candidates(t); len(candidates) != 0 {
					t.Errorf("quietCandidates = %d, want 0", len(candidates))
				}
				before := q.snapshot(t)
				if again := q.recover(t); again.Sessions != 0 || again.Calls != 0 || again.Requests != 0 || again.Rebuilt != 0 || again.Unfillable != 0 {
					t.Errorf("second RecoverQuiet=%+v, want nothing to do", again)
				}
				if !reflect.DeepEqual(before, q.snapshot(t)) {
					t.Error("second recovery changed stored rows")
				}
				for _, r := range q.snapshot(t) {
					for _, value := range r {
						text := fmt.Sprint(value)
						if strings.Contains(text, secretResult) || strings.Contains(text, secretMessage) || strings.Contains(text, secretPrompt) {
							t.Fatal("transcript text stored")
						}
					}
				}
			})
		}
	}
}

// appendMarkLines appends the fixture's real mark lines (testdata/transcript-marks.jsonl)
// to a transcript, each restamped at `at` + its position and with its uuid
// suffixed by tag, so two transcripts hold distinct entries; the mtime is kept.
func (q quietStore) appendMarkLines(t *testing.T, path, tag string, at time.Time, kinds ...string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/transcript-marks.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stamped := regexp.MustCompile(`"timestamp":"[^"]*"`)
	uuid := regexp.MustCompile(`"uuid":"([^"]*)"`)
	var add []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		for _, kind := range kinds {
			if !strings.Contains(line, kind) {
				continue
			}
			line = stamped.ReplaceAllString(line, `"timestamp":"`+stamp(at.Add(time.Duration(len(add))*time.Second))+`"`)
			line = uuid.ReplaceAllString(line, `"uuid":"${1}-`+tag+`"`)
			add = append(add, line)
			break
		}
	}
	if len(add) < len(kinds) {
		t.Fatalf("fixture holds %d lines for the %d kinds %v", len(add), len(kinds), kinds)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Join(add, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverQuietWritesTheMarksOfAQuietSession(t *testing.T) {
	q := newQuietStore(t, 2*time.Hour, 2*time.Hour)
	at := q.now.Add(-2*time.Hour + time.Minute)
	q.appendMarkLines(t, q.main, "main", at, `"stop_hook_summary"`, `"turn_duration"`, `"compact_boundary"`, `"cost-state"`)
	q.appendMarkLines(t, q.sub, "sub", at, `"turn_duration"`)
	q.recover(t)

	for table, want := range map[string]int{"compactions": 1, "stop_hooks": 1, "stop_hook_runs": 4, "turn_durations": 2, "session_costs": 1} {
		if got := count(t, q.store, table); got != want {
			t.Errorf("%s rows = %d, want %d", table, got, want)
		}
	}
	hook := row(t, q.store, "stop_hooks", "1 = 1")
	if hook["session_id"] != "sess-1" || hook["agent_id"] != nil || hook["prompt_id"] != "prompt-1" || hook["hook_count"] != int64(4) ||
		hook["seat_dir"] != "/tmp/demo-seat" {
		t.Errorf("stop_hooks row = %v", hook)
	}
	main := row(t, q.store, "turn_durations", "agent_id IS NULL")
	if main["prompt_id"] != "prompt-1" || main["duration_ms"] != int64(81557) {
		t.Errorf("main turn_durations row = %v, want prompt-1 and 81557 ms", main)
	}
	if sub := row(t, q.store, "turn_durations", "agent_id = 'a1'"); sub == nil || sub["duration_ms"] != int64(81557) {
		t.Errorf("sub-agent turn_durations row = %v", sub)
	}
	cost := row(t, q.store, "session_costs", "session_id = 'sess-1'")
	if cost["cost_usd"] != 59.30682170000001 || cost["wall_ms"] != int64(53062358) || cost["ts"] != q.now.UnixMilli() {
		t.Errorf("session_costs row = %v, want the last cost-state stamped now", cost)
	}
	if row(t, q.store, "compactions", "pre_tokens = 333677 AND post_tokens = 18677") == nil {
		t.Errorf("no compaction row of the real numbers")
	}

	// Read again, the same marks write nothing and the stored cost stands, one a
	// hook stored later, of a longer wall time, too.
	if _, err := q.store.DB().Exec("UPDATE session_costs SET wall_ms = wall_ms + 1"); err != nil {
		t.Fatal(err)
	}
	// A lost call with none in the transcript keeps the chat a candidate.
	if _, err := q.store.DB().Exec(`INSERT INTO requests (request_id, session_id, ts, stop_reason, calls, pending)
		VALUES ('msg_uncalled', 'sess-1', 1, 'tool_use', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	again, err := q.store.RecoverScoped(context.Background(), q.now.Add(time.Hour), QuietAfter, RecoverScope{LostCalls: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.Sessions != 0 {
		t.Errorf("second RecoverScoped = %+v, want nothing written", again)
	}
	for table, want := range map[string]int{"compactions": 1, "stop_hooks": 1, "stop_hook_runs": 4, "turn_durations": 2, "session_costs": 1} {
		if got := count(t, q.store, table); got != want {
			t.Errorf("%s rows after a second pass = %d, want %d", table, got, want)
		}
	}
	if got := row(t, q.store, "session_costs", "session_id = 'sess-1'")["ts"]; got != q.now.UnixMilli() {
		t.Errorf("session_costs.ts after a second pass = %v, want it unchanged", got)
	}
}

// TestRequestFillsAMissingIteration: recovery rereads a request whose row is
// complete but which lacks a row for an iteration its transcript carries (a
// binary before request_iterations wrote it), and writes it; once written, the
// request has nothing left to fill.
func TestRequestFillsAMissingIteration(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	r := Request{RequestID: "msg_1", SessionID: Ptr("sess-1"), TS: Ptr(int64(1788019350229)), Model: Ptr("claude-opus-4-8"),
		Pending: Ptr(false), Iterations: []Iteration{fallbackIteration()}}
	stored := r
	stored.Iterations = nil
	if err := store.Batch(ctx, func(tx *Tx) error { return tx.SettleRequest(ctx, stored, nil, 0) }); err != nil {
		t.Fatal(err)
	}
	fills, err := store.requestUnsettled(ctx, store.db, r, nil, 0, FillEmpty)
	if err != nil || !fills {
		t.Fatalf("requestUnsettled without the iteration row = %v, %v; want true", fills, err)
	}
	if err := store.Batch(ctx, func(tx *Tx) error { return tx.RecoverRequest(ctx, r, nil, 0) }); err != nil {
		t.Fatal(err)
	}
	if fills, err = store.requestUnsettled(ctx, store.db, r, nil, 0, FillEmpty); err != nil || fills {
		t.Fatalf("requestUnsettled with the iteration stored = %v, %v; want false", fills, err)
	}
	// A stored request still fills a call of it that names no request.
	if _, err := store.DB().Exec(`INSERT INTO calls (tool_use_id, session_id, ts, tool, request_id)
		VALUES ('toolu_named', 'sess-1', 1, 'Read', 'msg_other'), ('toolu_unnamed', 'sess-1', 1, 'Read', NULL)`); err != nil {
		t.Fatal(err)
	}
	unnamed, err := store.unnamedCalls(ctx, []string{"toolu_named", "toolu_unnamed", "toolu_unknown"})
	if err != nil || !maps.Equal(unnamed, map[string]bool{"toolu_unnamed": true}) {
		t.Errorf("unnamedCalls = %v, %v; want toolu_unnamed alone", unnamed, err)
	}
	for id, want := range map[string]bool{"toolu_named": false, "toolu_unnamed": true} {
		if fills, err = store.requestUnsettled(ctx, store.db, r, []string{id}, 0, FillEmpty); err != nil || fills != want {
			t.Errorf("requestUnsettled of %s = %v, %v; want %v", id, fills, err, want)
		}
	}
	if got := count(t, store, "request_iterations"); got != 1 {
		t.Errorf("request_iterations holds %d rows, want 1", got)
	}
}

// TestRequestUnsettledIsWhatASettleWouldChange: a sweep skips exactly the
// requests its write would leave as they stand. Each case changes one thing of
// a settled request, or of what is read for it; once a request reported
// unsettled is written, it is settled.
func TestRequestUnsettledIsWhatASettleWouldChange(t *testing.T) {
	ctx := context.Background()
	const since = 100
	base := func() Request {
		return Request{
			RequestID: "msg_1", SessionID: Ptr("sess-1"), PromptID: Ptr("p-1"), TS: Ptr(int64(since)), Model: Ptr("claude-opus-4-8"),
			InputTokens: Ptr(int64(3)), OutputTokens: Ptr(int64(5)), APIRequestID: Ptr("req_1"),
			Pending: Ptr(false), Source: Ptr(SourceHook), Iterations: []Iteration{fallbackIteration()},
		}
	}
	for _, tc := range []struct {
		name   string
		stored string // a statement run over the settled request
		read   func(*Request)
		mode   Mode
		want   bool
	}{
		{name: "settled"},
		{name: "settled, filling", mode: FillEmpty},
		{name: "other tokens", read: func(r *Request) { r.OutputTokens = Ptr(int64(6)) }, want: true},
		{name: "other tokens, filling", read: func(r *Request) { r.OutputTokens = Ptr(int64(6)) }, mode: FillEmpty},
		{name: "still pending", stored: "UPDATE requests SET pending = 1", want: true},
		{name: "missing tokens, filling", stored: "UPDATE requests SET output_tokens = NULL", mode: FillEmpty, want: true},
		{name: "missing prompt", stored: "UPDATE requests SET prompt_id = NULL", want: true},
		{name: "other prompt", read: func(r *Request) { r.PromptID = Ptr("p-2") }},
		{name: "another session's row", read: func(r *Request) { r.SessionID, r.OutputTokens = Ptr("sess-2"), Ptr(int64(0)) }},
		{name: "another agent's row", read: func(r *Request) { r.AgentID, r.OutputTokens = Ptr("a1"), Ptr(int64(0)) }},
		{name: "absent before the window", stored: "DELETE FROM requests", read: func(r *Request) { r.TS = Ptr(int64(since - 1)) }},
		{name: "absent at the window's start", stored: "DELETE FROM requests", want: true},
		{name: "absent with no time", stored: "DELETE FROM requests", read: func(r *Request) { r.TS = nil }, want: true},
		{name: "call naming no request", stored: "UPDATE calls SET request_id = NULL", want: true},
		{name: "call naming no request, uncounted", stored: "UPDATE calls SET request_id = NULL; UPDATE requests SET calls = 0", want: true},
		{name: "wrong count of calls", stored: "UPDATE requests SET calls = 2", want: true},
		{name: "missing iteration", stored: "DELETE FROM request_iterations", want: true},
		{name: "other iteration", stored: "UPDATE request_iterations SET output_tokens = output_tokens + 1", want: true},
		{name: "other iteration, filling", stored: "UPDATE request_iterations SET output_tokens = output_tokens + 1", mode: FillEmpty},
		{name: "ledger row to adopt", stored: "INSERT INTO requests (request_id, source) VALUES ('req_1', 'ledger')", want: true},
		{name: "ledger row, priced by the ledger already",
			stored: "INSERT INTO requests (request_id, source) VALUES ('req_1', 'ledger'); UPDATE requests SET cost_source = 'ledger'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openTestStore(t)
			settle := func(r Request, mode Mode) {
				t.Helper()
				if err := store.Batch(ctx, func(tx *Tx) error { return tx.settleRequest(ctx, r, []string{"toolu_1"}, since, mode) }); err != nil {
					t.Fatal(err)
				}
			}
			unsettled := func(r Request) bool {
				t.Helper()
				got, err := store.requestUnsettled(ctx, store.db, r, []string{"toolu_1"}, since, tc.mode)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			if err := store.UpsertCall(ctx, Call{ToolUseID: "toolu_1", SessionID: Ptr("sess-1"), TS: Ptr(int64(since))}, Overwrite); err != nil {
				t.Fatal(err)
			}
			settle(base(), Overwrite)
			if tc.stored != "" {
				if _, err := store.db.ExecContext(ctx, tc.stored); err != nil {
					t.Fatal(err)
				}
			}
			r := base()
			if tc.read != nil {
				tc.read(&r)
			}
			if got := unsettled(r); got != tc.want {
				t.Fatalf("unsettled = %v, want %v", got, tc.want)
			}
			if settle(r, tc.mode); unsettled(r) {
				t.Errorf("unsettled after its write, want settled")
			}
		})
	}
}

// TestUnfilledTurnIgnoresLedgerRows: an agent turn with no transcript request
// in its span stays unfilled although the cost ledger holds a call of that
// agent in the span: the ledger's rows are side calls, not the turn's reply.
func TestUnfilledTurnIgnoresLedgerRows(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	for _, stmt := range []string{
		`INSERT INTO agent_turns (agent_id, seq, session_id, started, stopped) VALUES ('a1', 1, 'sess-1', 100, 200)`,
		`INSERT INTO requests (request_id, session_id, agent_id, ts, source) VALUES ('req_invented_side', 'sess-1', 'a1', 150, 'ledger')`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.unfilledPending(ctx, "sess-1")
	if err != nil || !pending {
		t.Fatalf("unfilledPending = %v, %v; want true: only a ledger row sits in the turn", pending, err)
	}
	if _, err := store.DB().Exec(`INSERT INTO requests (request_id, session_id, agent_id, ts, source) VALUES ('msg_a1', 'sess-1', 'a1', 160, 'hook')`); err != nil {
		t.Fatal(err)
	}
	if pending, err = store.unfilledPending(ctx, "sess-1"); err != nil || pending {
		t.Fatalf("unfilledPending = %v, %v; want false once a transcript request fills the turn", pending, err)
	}
}

// TestRecoveryLookupsReadOneSessionByIndex: quietCandidates runs at every
// report over every session in the store, and recovery's per-session
// statements once for each candidate. Their run time is the data's, never a
// test's, so the plan is pinned: the store holds no ANALYZE statistics, so
// SQLite plans from the query's shape alone, and a fresh store plans as a full
// one does. Three reads made a report on a 1.5 GB store spend seven minutes finding its candidates:
//   - a lookup of one session's events of one kind walking events_event_ts,
//     every session's events of that kind, never events_session_ts;
//   - a correlated subquery scanning a table, once per session: agent_turns,
//     which has no session index, and faults, for a lost SessionEnd naming no
//     session;
//   - a Stop's final reply looked up once per Stop through every request of
//     its session (requests_session_agent_ts on session_id alone).
func TestRecoveryLookupsReadOneSessionByIndex(t *testing.T) {
	store := openTestStore(t)
	const sessionScan = "requests_session_agent_ts (session_id=?)"
	perSession, perSessionArgs := stillCandidateQuery(true, 0, quietSession{id: "s", lostCalls: true})
	for _, step := range queryPlan(t, store, perSession, perSessionArgs...) {
		if step.detail == "SCAN t" || step.detail == "SCAN r" || strings.HasPrefix(step.detail, "SCAN t ") || strings.HasPrefix(step.detail, "SCAN r ") {
			t.Errorf("the check after each batch walks every chat's rows: %s", step.detail)
		}
	}
	for _, tc := range []struct {
		name, query string
		args        []any
		want        []string // indexes the plan must search, proving it reads what the test guards
	}{
		{"quietCandidates", quietCandidatesSQL(nil, false, orCutStored(RecoverScope{})), []any{int64(0)}, []string{"events_session_ts", "faults_session_stage", "LIST SUBQUERY"}},
		{"turnEndUnmarked", "SELECT " + turnEndUnmarked("?1"), []any{"s"}, []string{"events_session_ts"}},
		{"endMissing", "SELECT " + endMissing("?1"), []any{"s"}, []string{"events_session_ts", "faults_session_stage"}},
		{"endLost", "SELECT " + endLost("?1"), []any{"s"}, []string{"events_session_ts"}},
		{"stopReplyUnfilled", "SELECT 1 FROM turns t WHERE t.session_id = ?1 AND " + stopReplyUnfilled("t", "?1"), []any{"s"}, []string{sessionScan}},
		{"latestPromptSQL", latestPromptSQL, []any{"s"}, []string{"events_session_ts"}},
		{"rebuiltTurnEndSQL", rebuiltTurnEndSQL, []any{"s", RecoveredDetail, int64(10), ""}, []string{"events_session_ts"}},
		{"refreshSessionSQL", refreshSessionSQL, []any{"s", EventSessionStart, EventSessionEnd}, []string{"events_session_ts"}},
		{"sessionModel", "SELECT " + sessionModel("?1"), []any{"s"}, []string{"events_session_ts"}},
	} {
		plan := queryPlan(t, store, tc.query, tc.args...)
		joined := strings.Join(planDetails(plan), "\n")
		for _, want := range tc.want {
			if !strings.Contains(joined, want) {
				t.Errorf("%s plan:\n%s\nwant a step naming %s", tc.name, joined, want)
			}
		}
		parent := map[int]int{}
		detail := map[int]string{}
		for _, step := range plan {
			parent[step.id], detail[step.id] = step.parent, step.detail
		}
		correlated := func(id int) bool {
			for id = parent[id]; id != 0; id = parent[id] {
				if strings.HasPrefix(detail[id], "CORRELATED ") {
					return true
				}
			}
			return false
		}
		for _, step := range plan {
			switch {
			case strings.Contains(step.detail, "events_event_ts"):
				t.Errorf("%s plan:\n%s\nwant no walk of every session's events of one kind (events_event_ts): %s", tc.name, joined, step.detail)
			case strings.HasPrefix(step.detail, "SCAN ") && correlated(step.id):
				t.Errorf("%s plan:\n%s\nwant no table scan once per session: %s", tc.name, joined, step.detail)
			case strings.HasSuffix(step.detail, sessionScan) && correlated(step.id):
				t.Errorf("%s plan:\n%s\nwant no read of every request of a session once per row: %s", tc.name, joined, step.detail)
			}
		}
	}
}

// TestRecoverQuietHoldsTheStoreInShortBatches: recovery of a long chat commits
// fifty rows at a time, or fewer once its time is up, and leaves the store to
// the other writers between two batches; one cut there is finished by the next. When a batch would take the
// chat's last reason to be read again, the rest is written with it.
func TestRecoverQuietHoldsTheStoreInShortBatches(t *testing.T) {
	const replies = 120
	saved := ShortWrite
	t.Cleanup(func() { ShortWrite = saved })
	var upTo70 []int // the last fifty replies go with the chat's last write
	for n := range 70 {
		upTo70 = append(upTo70, n+1)
	}
	for _, tc := range []struct {
		name  string
		ended bool // a stored SessionEnd: the Stop's missing reply is the only thing to settle
		cut   bool // the run is cancelled at the first pause
		split bool // a second prompt follows msg_000, so only that reply can be the Stop's
		lost  bool // msg_lost is stored before its call, which the recovery rebuilds
		raced bool // a hook stores the last reply at the first pause
		slow  bool // every row takes a batch's whole time
		want  []int
	}{
		{name: "whole", want: []int{50, 100}},
		{name: "cut", cut: true, want: []int{50}},
		{name: "slow", slow: true, want: upTo70},
		{name: "last reason in the first batch", ended: true, want: nil},
		{name: "last reason held back alone", ended: true, split: true, want: []int{1, 3, 7, 15, 31, 63, 113}},
		{name: "a hook stores a reply between batches", raced: true, want: []int{51, 101}},
		{name: "cut after a rebuilt call", cut: true, lost: true, want: []int{50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ShortWrite = time.Hour; tc.slow {
				ShortWrite = 0
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store, now := openTestStore(t), time.Now()
			start := now.Add(-3 * time.Hour)
			main := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-1.jsonl")
			lines := []string{promptLine("prompt-1", secretPrompt, start)}
			for n := range replies {
				lines = append(lines, textLine(fmt.Sprintf("msg_%03d", n), secretMessage, 5, start.Add(time.Duration(n+1)*time.Second)))
				if tc.split && n == 0 {
					lines = append(lines, promptLine("prompt-2", secretPrompt, start.Add(1500*time.Millisecond)))
				}
			}
			if tc.lost {
				lost := toolUseLine("msg_lost", "toolu_lost", 5, start.Add(500*time.Millisecond))
				lines = append(lines, lost)
			}
			writeFile(t, main, strings.Join(lines, "\n")+"\n")
			if err := os.Chtimes(main, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := store.Batch(ctx, func(tx *Tx) error {
				if err := tx.TouchSession(ctx, Session{SessionID: "sess-1", TS: start.UnixMilli(), TranscriptPath: Ptr(main)}); err != nil || !tc.ended {
					return err
				}
				if _, err := tx.InsertTurn(ctx, Turn{EventID: "stop", Event: EventStop, SessionID: Ptr("sess-1"), PromptID: Ptr("prompt-1"),
					TS: start.Add(time.Hour).UnixMilli(), LastAssistantMessageBytes: Ptr(int64(2))}); err != nil {
					return err
				}
				_, err := tx.InsertEvent(ctx, Event{EventID: "end", Event: EventSessionEnd, SessionID: Ptr("sess-1"), TS: start.Add(time.Hour).UnixMilli()})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			total := replies
			storeReply := func() { // the transcript's last request, as a hook stores it
				reads, _, err := ReadRequests(main)
				if err != nil {
					t.Fatal(err)
				}
				read := reads[len(reads)-1]
				request := Request{RequestID: read.MessageID, SessionID: Ptr("sess-1"), PromptID: presentString(read.PromptID),
					Pending: Ptr(false), Source: Ptr(SourceTranscript)}
				ApplyUsage(&request, read.RequestUsage)
				if err := store.Batch(context.Background(), func(tx *Tx) error {
					return tx.UpsertRequest(context.Background(), request, Overwrite)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lost {
				total++
				// Stored whole, so only the rebuilt call makes the recovery write it.
				storeReply()
			}
			var stored []int
			saved := pauseClock
			t.Cleanup(func() { pauseClock = saved })
			pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) {
				if err := store.Batch(context.Background(), func(*Tx) error { return nil }); err != nil {
					t.Errorf("another writer between two batches: %v", err)
				}
				if tc.raced && len(stored) == 0 {
					storeReply()
				}
				stored = append(stored, count(t, store, "requests"))
				if tc.cut {
					cancel()
				}
			}}
			first, err := store.RecoverQuiet(ctx, now, QuietAfter)
			if !slices.Equal(stored, tc.want) {
				t.Errorf("requests stored at each pause = %v, want %v", stored, tc.want)
			}
			switch {
			case tc.cut:
				if first.Requests != 0 || len(first.Skipped) != 1 {
					t.Errorf("a cut run = %+v, %v; want its chat skipped", first, err)
				}
				pauseClock = saved
				rest, err := store.RecoverQuiet(context.Background(), now, QuietAfter)
				if tc.lost {
					if err != nil || len(rest.Skipped) != 0 {
						t.Errorf("the run after it = %+v, %v; want its chat read", rest, err)
					}
					if got := count(t, store, "calls"); got != 1 {
						t.Fatalf("calls = %d, want the rebuilt one", got)
					}
					if got := keys(t, store.DB(), "SELECT COALESCE(calls, 0) FROM requests WHERE request_id = 'msg_lost'"); got != "1" {
						t.Errorf("calls of the request stored before its call = %s, want 1", got)
					}
				} else if err != nil || rest.Requests != replies-50 || len(rest.Skipped) != 0 {
					t.Errorf("the run after it = %+v, %v; want the other %d requests", rest, err, replies-50)
				}
			case tc.raced:
				if err != nil || first.Requests != replies-1 {
					t.Errorf("recovery = %+v, %v; want the %d requests it stored itself", first, err, replies-1)
				}
			case err != nil || first.Requests != replies || len(first.Skipped) != 0:
				t.Errorf("recovery = %+v, %v; want %d requests", first, err, replies)
			}
			if n := count(t, store, "requests"); n != total {
				t.Errorf("requests = %d, want %d", n, total)
			}
			if got := keys(t, store.DB(), "SELECT model FROM sessions"); got != "claude-haiku-4-5-20251001" {
				t.Errorf("session model = %q, want the replies' model", got)
			}
		})
	}
}

// TestRecoverQuietAgentMetaWritesShortBatches: meta fills end a write by
// ShortWrite like every other, with WritePause between two.
func TestRecoverQuietAgentMetaWritesShortBatches(t *testing.T) {
	q := newQuietStore(t, time.Minute, 0) // too fresh for the chat itself to be settled
	if _, err := q.store.DB().Exec(`INSERT INTO agents(agent_id, session_id) VALUES('a1', 'sess-1'), ('a2', 'sess-1')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a1", "a2"} {
		writeFile(t, filepath.Join(filepath.Dir(q.sub), "agent-"+id+".meta.json"), `{"agentType":"Explore","toolUseId":"toolu_`+id+`"}`)
	}
	savedWrite, savedClock := ShortWrite, pauseClock
	t.Cleanup(func() { ShortWrite, pauseClock = savedWrite, savedClock })
	var typed []int
	ShortWrite, pauseClock = 0, steppedPause{Clock: clock.Real, onSleep: func(d time.Duration) {
		if d == WritePause {
			typed = append(typed, count(t, q.store, "agents WHERE agent_type = 'Explore'"))
		}
	}}
	if summary := q.recover(t); summary.Parents != 2 || !slices.Equal(typed, []int{1}) {
		t.Errorf("Parents = %d, agents filled at each pause = %v; want 2, [1]", summary.Parents, typed)
	}
	if n := count(t, q.store, "agents WHERE agent_type = 'Explore'"); n != 2 {
		t.Errorf("agents filled after the recovery = %d, want 2", n)
	}
}
