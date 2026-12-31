package ingest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/paths"
)

// secret stands in every prompt, answer, file content, script and result text
// of the fixtures: a store that holds it keeps text of a chat.
const secret = "SECRETWORDS"

type m = map[string]any

// file is a session file being written; at is its clock, ms.
type file struct {
	path  string
	at    int64
	n     int
	lines []string
}

const (
	chatID  = "01aaaaaa-0000-7000-8000-000000000001"
	account = "11111111-2222-4333-8444-555555555555"
)

// epoch is when the first chat of a test began: a while ago, so its last calls
// are not yet given up.
var epoch = ago(10 * time.Minute)

func stamp(ms int64) string { return omp.Time(ms).String() }

// newFile opens a session file: title slot and header.
func newFile(path, id string, at int64, header m) *file {
	f := &file{path: path, at: at}
	f.lines = append(f.lines, `{"type":"title","v":1,"title":"`+secret+`","updatedAt":"`+stamp(at)+`","pad":"   "}`)
	h := m{"version": 3, "id": id, "timestamp": stamp(at), "cwd": "/work/repo"}
	for k, v := range header {
		h[k] = v
	}
	f.raw("session", h)
	return f
}

// raw writes an entry of type kind with its type first, as omp does.
func (f *file) raw(kind string, fields m) {
	encoded, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	f.lines = append(f.lines, `{"type":"`+kind+`",`+string(encoded[1:]))
}

// add writes an entry gap ms after the last one and returns its id.
func (f *file) add(gap int64, kind string, fields m) string {
	f.at += gap
	f.n++
	id := fmt.Sprintf("%08x", f.n)
	fields["id"], fields["timestamp"] = id, stamp(f.at)
	f.raw(kind, fields)
	return id
}

func (f *file) custom(gap int64, kind string, data m) string {
	return f.add(gap, "custom", m{"customType": kind, "data": data})
}

func (f *file) user(gap int64, text string, more m) string {
	message := m{"role": "user", "content": []m{{"type": "text", "text": text + " " + secret}}, "attribution": "user", "timestamp": f.at}
	for k, v := range more {
		message[k] = v
	}
	return f.add(gap, "message", m{"message": message})
}

type call struct {
	id, name string
	args     m
}

// reply writes an answer with fixed usage and starts its calls.
func (f *file) reply(gap int64, stop, response string, more m, calls ...call) string {
	content := []m{{"type": "thinking", "thinking": secret}, {"type": "text", "text": "DONE " + secret}}
	for _, c := range calls {
		content = append(content, m{"type": "toolCall", "id": c.id, "name": c.name, "arguments": c.args})
	}
	message := m{"role": "assistant", "provider": "anthropic", "model": "claude-opus-5-6", "stopReason": stop, "content": content,
		"usage": m{"input": 10, "output": 20, "cacheRead": 1000, "cacheWrite": 100, "totalTokens": 1130, "reasoningTokens": 5,
			"cttl": m{"ephemeral1h": 100}, "cost": m{"total": 0.00144}},
		"credentialId": 1, "duration": 900, "requestId": "req_" + response, "requestControls": m{"effort": m{"tail": "high"}}}
	if response != "" {
		message["responseId"] = response
	}
	for k, v := range more {
		message[k] = v
	}
	id := f.add(gap, "message", m{"message": message})
	for _, c := range calls {
		f.custom(5, "tool_execution_start", m{"toolCallId": c.id, "toolName": c.name, "startedAt": stamp(f.at + 5)})
	}
	return id
}

func (f *file) result(gap int64, id, tool, text string, details m, isError bool) {
	f.add(gap, "message", m{"message": m{"role": "toolResult", "toolCallId": id, "toolName": tool,
		"content": []m{{"type": "text", "text": text}}, "details": details, "isError": isError}})
}

// home is a made-up omp home and a scratch store.
type home struct {
	t     *testing.T
	user  string
	dir   string // …/.omp/agent
	store string // CALLMETER_HOME
	files []*file
}

func newHome(t *testing.T) *home {
	t.Helper()
	h := &home{t: t, user: t.TempDir()}
	h.dir = filepath.Join(h.user, ".omp", "agent")
	h.store = filepath.Join(h.user, "store")
	for _, dir := range []string{filepath.Join(h.dir, "sessions", "-work-repo-"), h.store} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.agentDB()
	return h
}

// agentDB is omp's own database, with one account whose meters were read.
func (h *home) agentDB() {
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "agent.db"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, statement := range []string{
		`CREATE TABLE usage_history (id INTEGER PRIMARY KEY, recorded_at INTEGER, provider TEXT, account_key TEXT, email TEXT, account_id TEXT,
			limit_id TEXT, label TEXT, window_label TEXT, used_fraction REAL, status TEXT, resets_at INTEGER)`,
		`CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY, provider TEXT, credential_type TEXT, data TEXT, identity_key TEXT)`,
		`INSERT INTO usage_history VALUES (1, 1789990000000, 'anthropic', 'oauth|account:` + account + `|email:a@example.com|org:org-1', 'a@example.com', '` + account + `',
			'anthropic:7d', 'Claude 7 Day', '7 Day', 0.5, 'ok', 1790500000000)`,
		`INSERT INTO auth_credentials VALUES (1, 'anthropic', 'oauth', 'ciphertext', 'email:a@example.com|org:org-1')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *home) main(id string, at int64, header m) *file {
	name := strings.ReplaceAll(strings.ReplaceAll(stamp(at), ":", "-"), ".", "-") + "_" + id + ".jsonl"
	f := newFile(filepath.Join(h.dir, "sessions", "-work-repo-", name), id, at, header)
	h.files = append(h.files, f)
	return f
}

// agent opens at at the file of sub-agent name (a path below the chat's folder).
func (h *home) agent(main *file, at int64, name, id, parentCall string) *file {
	f := newFile(filepath.Join(strings.TrimSuffix(main.path, ".jsonl"), name+".jsonl"), id, at, m{"parentSession": chatID, "forkTrigger": "task"})
	f.add(1, "model_change", m{"model": "anthropic/claude-opus-5-6"})
	f.add(1, "session_init", m{"systemPrompt": []string{secret}, "task": secret, "agent": "reviewer", "parentToolCallId": parentCall, "resolvedModel": "anthropic/claude-opus-5-6"})
	h.files = append(h.files, f)
	return f
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *home) write() {
	for _, f := range h.files {
		write(h.t, f.path, strings.Join(f.lines, "\n")+"\n")
	}
}

func (h *home) getenv(store string) paths.Getenv {
	return func(name string) string {
		return map[string]string{"HOME": h.user, "CALLMETER_HOME": store, "PLUGIN_LOG_DIR": filepath.Join(store, "logs")}[name]
	}
}

func (h *home) ingest(store string, request Request) Summary {
	h.t.Helper()
	request.Getenv = h.getenv(store)
	summary, err := Run(context.Background(), request)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, warning := range summary.Warnings {
		h.t.Error(warning)
	}
	return summary
}

func openStore(t *testing.T, dir string) *callmeter.Store {
	t.Helper()
	store, err := callmeter.OpenDB(context.Background(), filepath.Join(dir, "callmeter.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// query is the rows of a query, each its values joined by `|`.
func query(t *testing.T, dir, statement string, args ...any) []string {
	t.Helper()
	rows, err := openStore(t, dir).DB().Query(statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, _ := rows.Columns()
	var out []string
	for rows.Next() {
		values, into := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		text := make([]string, len(values))
		for i, value := range values {
			text[i] = "-"
			if value.Valid {
				text[i] = value.String
			}
		}
		out = append(out, strings.Join(text, "|"))
	}
	return out
}

func want(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %s\n want %s", what, strings.Join(got, "\n      "), strings.Join(want, "\n      "))
	}
}

// uncompared are the tables and columns that say how the reading went, not what
// the chats did.
var uncompared = map[string]bool{"run_counts": true, "omp_files": true, "missed_counters": true, "sqlite_sequence": true,
	"transcript_state_count": true, "transcript_state_last_ts": true, "transcript_state_first_ts": true, "fault_id": true}

// dump is every fact of the store, a line a row.
func dump(t *testing.T, dir string) string {
	t.Helper()
	var all []string
	for _, table := range query(t, dir, "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name") {
		if uncompared[table] {
			continue
		}
		columns := slices.DeleteFunc(query(t, dir, "SELECT name FROM pragma_table_info(?)", table), func(c string) bool { return uncompared[c] })
		rows := query(t, dir, "SELECT "+strings.Join(columns, ", ")+" FROM "+table)
		slices.Sort(rows)
		for _, row := range rows {
			all = append(all, table+": "+row)
		}
	}
	return strings.Join(all, "\n")
}

func sameDump(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	left, right := strings.Split(got, "\n"), strings.Split(want, "\n")
	only := func(side string, in, out []string) {
		n := 0
		for _, line := range in {
			if n < 5 && !slices.Contains(out, line) {
				t.Errorf("%s: %s %.300s", what, side, line)
				n++
			}
		}
	}
	only("only here", left, right)
	only("missing  ", right, left)
	if !t.Failed() {
		t.Errorf("%s: a row is stored more than once", what)
	}
}

func ago(d time.Duration) int64 { return time.Now().Add(-d).UnixMilli() }
