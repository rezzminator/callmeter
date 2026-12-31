package reconcile

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

const ompChat = "0198-omp"

// ompEntry is one entry of an omp file at sec.
func ompEntry(t *testing.T, sec float64, id string, fields map[string]any) string {
	fields["id"], fields["timestamp"] = id, fxTS(sec)
	return jsonLine(t, fields)
}

func ompReply(t *testing.T, sec float64, id, response, stop string, output int, calls ...string) string {
	content := []map[string]any{}
	for _, call := range calls {
		content = append(content, map[string]any{"type": "toolCall", "id": call, "name": "bash"})
	}
	message := map[string]any{"role": "assistant", "model": "claude-opus-5-5", "stopReason": stop, "content": content,
		"usage": map[string]any{"input": 10, "output": output, "cacheRead": 5, "cacheWrite": 2, "cost": map[string]any{"total": 0.0025}}}
	if response != "" {
		message["responseId"] = response
	}
	return ompEntry(t, sec, id, map[string]any{"type": "message", "message": message})
}

// ompFixture writes an omp chat of two prompts (one typed, one a finished
// job's notice), a call and a sub-agent, and the rows it owes the store.
func ompFixture(t *testing.T, f fixture) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "sessions", "-w", "2026_"+ompChat+".jsonl")
	header := func(id string) string {
		return ompEntry(t, 1, id, map[string]any{"type": "session"})
	}
	for file, lines := range map[string][]string{
		path: {`{"type":"title","v":1,"title":"x"}`, header(ompChat),
			ompReply(t, 0.5, "old", "resp-parent", "stop", 999), // history copied from the chat this one was forked from
			ompEntry(t, 2, "p1", map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": fxSecret}}),
			ompReply(t, 3, "a1", "resp-1", "toolUse", 20, "call-1"),
			ompEntry(t, 3.5, "n0", map[string]any{"type": "custom_message", "customType": "mid-turn"}),
			ompEntry(t, 4, "t1", map[string]any{"type": "message", "message": map[string]any{"role": "toolResult", "toolCallId": "call-1"}}),
			ompReply(t, 5, "a2", "", "stop", 30),
			ompEntry(t, 6, "n0", map[string]any{"type": "custom_message", "customType": "eval-state-context"}),
			ompEntry(t, 6, "n1", map[string]any{"type": "custom_message", "customType": "async-result"}),
			ompEntry(t, 6, "n2", map[string]any{"type": "message", "message": map[string]any{"role": "user", "synthetic": true}}),
			ompReply(t, 7, "a3", "resp-3", "stop", 40)},
		strings.TrimSuffix(path, ".jsonl") + "/changes.jsonl": {`{"path":"/w/a.go","kind":"edit"}`}, // no session
		strings.TrimSuffix(path, ".jsonl") + "/Anna.jsonl":    {header("anna-id"), ompReply(t, 4, "b1", "", "stop", 50)},
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		writeLines(t, file, lines)
	}
	exec1(t, f.db, fmt.Sprintf(`INSERT INTO sessions (session_id, engine, transcript_path, first_ts, last_ts, seat_dir) VALUES ('%s', 'omp', '%s', %d, %d, '/u/.omp/agent')`,
		ompChat, path, fxMS(1), fxMS(7)))
	for _, r := range []struct {
		id, agent string
		sec       float64
		output    int
		calls     int
	}{{"resp-1", "", 3, 20, 1}, {ompChat + ":a2", "", 5, 30, 0}, {"resp-3", "", 7, 40, 0}, {"anna-id:b1", ompChat + "/Anna", 4, 50, 0}} {
		exec1(t, f.db, fmt.Sprintf(`INSERT INTO requests (request_id, session_id, agent_id, ts, model, source, pending, input_tokens, output_tokens,
			cache_read_tokens, cache_creation_tokens, calls, cost_usd_micros, cost_source)
			VALUES ('%s', '%s', NULLIF('%s', ''), %d, 'claude-opus-5-5', 'hook', 0, 10, %d, 5, 2, %d, 2500, 'omp')`,
			r.id, ompChat, r.agent, fxMS(r.sec), r.output, r.calls))
	}
	exec1(t, f.db, fmt.Sprintf(`INSERT INTO requests (request_id, session_id, ts, source, pending, cost_usd_micros, cost_source) VALUES ('side', '%s', %d, 'ledger', 0, 9, 'omp')`, ompChat, fxMS(3)))
	exec1(t, f.db, fmt.Sprintf(`INSERT INTO calls (tool_use_id, session_id, request_id, ts, tool) VALUES ('call-1', '%s', 'resp-1', %d, 'Bash')`, ompChat, fxMS(3)))
	for i, e := range []struct {
		event, prompt string
		sec           float64
	}{{"UserPromptSubmit", "p1", 2}, {"Stop", "p1", 5}, {"UserPromptSubmit", "n1", 6}, {"Stop", "n1", 7}} {
		exec1(t, f.db, fmt.Sprintf(`INSERT INTO events (event_id, event, ts, session_id, prompt_id) VALUES ('omp%d', '%s', %d, '%s', '%s:%s')`,
			i, e.event, fxMS(e.sec), ompChat, ompChat, e.prompt))
	}
	return path
}

func TestCommandJudgesAnOmpChat(t *testing.T) {
	for name, c := range map[string]struct{ change, want string }{
		"the store matches the files": {"", "equal"},
		"tokens and price": {`UPDATE requests SET output_tokens = 49, cost_usd_micros = 2400 WHERE request_id = 'anna-id:b1'`,
			"differs: output tokens, store minus transcript -1; price in USD micros, store minus transcript -100"},
		"a request, a call and a prompt": {`DELETE FROM requests WHERE request_id = 'resp-3'; DELETE FROM calls WHERE tool_use_id = 'call-1'; DELETE FROM events WHERE event_id = 'omp2'`,
			"differs: requests missing from the store 1; tool calls missing from the store 1; prompts missing from the store 1"},
		"a request of the parent chat": {`INSERT INTO requests (request_id, session_id, ts, pending) SELECT 'resp-parent', session_id, first_ts, 0 FROM sessions WHERE engine = 'omp'`,
			"differs: requests the transcript does not hold 1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil, nil)
			ompFixture(t, f)
			if c.change != "" {
				exec1(t, f.db, c.change)
			}
			var out, errOut bytes.Buffer
			code := Command(context.Background(), []string{"--session", ompChat}, f.db, t.TempDir(), fxBase.Add(2*3600e9), &out, &errOut)
			if want := "chat " + ompChat + " " + c.want + "\n"; code != 0 || out.String() != want {
				t.Errorf("exit %d, got %q, want %q\n%s", code, out.String(), want, errOut.String())
			}
		})
	}
}

// TestCommandPricesAnOmpRequestOmpHasNoPriceFor: a zero total beside tokens is
// no price, and the table's stands, as the ingest stores it.
func TestCommandPricesAnOmpRequestOmpHasNoPriceFor(t *testing.T) {
	f := newFixture(t, nil, nil)
	path := ompFixture(t, f)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(text), `"cost":{"total":0.0025}`, `"cost":{"total":0},"cttl":{"ephemeral1h":2,"ephemeral5m":0}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	none, hour := int64(0), int64(2)
	for id, output := range map[string]int64{"resp-1": 20, ompChat + ":a2": 30, "resp-3": 40} {
		price, ok := callmeter.PriceMicros("claude-opus-5-5", 10, output, 5, 2, &none, &hour)
		if !ok {
			t.Fatal("the price table lost claude-opus-5-5")
		}
		exec1(t, f.db, fmt.Sprintf("UPDATE requests SET cost_usd_micros = %d, cost_source = 'table' WHERE request_id = '%s'", price, id))
	}
	var out, errOut bytes.Buffer
	Command(context.Background(), []string{"--session", ompChat}, f.db, t.TempDir(), fxBase.Add(2*3600e9), &out, &errOut)
	if want := "chat " + ompChat + " equal\n"; out.String() != want {
		t.Errorf("got %q, want %q\n%s", out.String(), want, errOut.String())
	}
}

// TestAuditJudgesOmpChatsApart: an omp chat's rows never meet the comparisons
// made for Claude Code's hooks, and one that differs is one mismatch.
func TestAuditJudgesOmpChatsApart(t *testing.T) {
	f := newFixture(t, nil, nil)
	audit := func() string {
		var out, errOut bytes.Buffer
		Audit([]string{"--db", f.db, "--projects", f.projects, "--allowlist", f.allow, "--scratch", ""}, &out, &errOut)
		return out.String() + errOut.String()
	}
	before := strings.Count(audit(), "MISMATCH ")
	ompFixture(t, f)
	if got := audit(); strings.Count(got, "MISMATCH ") != before || !strings.Contains(got, "sessions compared 2,") {
		t.Errorf("with an equal omp chat, %d mismatches before:\n%s", before, got)
	}
	exec1(t, f.db, `DELETE FROM calls WHERE tool_use_id = 'call-1'`)
	if got := audit(); strings.Count(got, "MISMATCH ") != before+1 || !strings.Contains(got, "MISMATCH omp-chat-differs session="+ompChat+" tool calls missing from the store 1") {
		t.Errorf("with one that differs:\n%s", got)
	}
}
