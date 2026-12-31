package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
	"github.com/rezzminator/callmeter/internal/testjail"
)

// doorCLI is a binary whose homes lie under a directory named by an email
// address: a path is stored as typed, and everything goes on working with one.
func doorCLI(t *testing.T, env map[string]string) cli {
	t.Helper()
	root := filepath.Join(t.TempDir(), "demo@"+"example.test")
	return cli{t: t, state: filepath.Join(root, "state"), user: filepath.Join(root, "user"), env: env}
}

// holdsNothing fails unless `redact --check` finds nothing in what c wrote.
func (c cli) holdsNothing() {
	c.t.Helper()
	if code, stdout, stderr := c.run("", "redact", "--check"); code != 0 || stdout != "callmeter redact --check: 0 found\n" {
		c.t.Errorf("redact --check = %d\n%s%s", code, stdout, stderr)
	}
}

// exec changes the store past the door, as an older version could have.
func (c cli) exec(statement string, args ...any) {
	c.t.Helper()
	db, err := sqlitedb.OpenReadWrite(c.store(), time.Minute)
	if err != nil {
		c.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement, args...); err != nil {
		c.t.Fatalf("%s: %v", statement, err)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func writeLines(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// hookPayloads is one payload of every event callmeter registers, a captured
// one where there is one, with a Bash call that holds all a command can.
func hookPayloads(t *testing.T, user string) map[string]string {
	t.Helper()
	payloads := map[string]string{}
	for op := range outcome.Ops {
		if event, ok := strings.CutPrefix(op, "hook."); ok && event != "unknown" {
			payloads[event] = `{"hook_event_name":"` + event + `","session_id":"s-door","agent_id":"a-door","agent_type":"helper","transcript_path":"/tmp/none.jsonl",
				"cwd":"/tmp","permission_mode":"default","prompt_id":"p-door","effort":{"level":"high"},"tool_name":"mcp__mail__send","tool_use_id":"t-door","tool_input":{"to":"x"},
				"source":"startup","model":"claude-demo","trigger":"auto","reason":"other","error":"rate_limit","error_details":"x","load_reason":"x","memory_type":"x",
				"file_path":"/tmp/x","trigger_file_path":"/tmp/x","command_name":"x","command_source":"x","expansion_type":"x","task_id":"x","task_subject":"x","notification_type":"x",
				"message":"x","title":"x","prompt":"x","custom_instructions":"x","last_assistant_message":"x","background_tasks":[{"id":"x","command":"x"}],
				"session_crons":[{"id":"x","schedule":"* * * * *","prompt":"x"}],"permission_suggestions":[{"type":"x","rules":["x"]}]}`
		}
	}
	for _, name := range []string{"scripted", "probe5", "probe6"} {
		for _, line := range readLines(t, filepath.Join("..", "..", "internal", "hookentry", "testdata", "callmeter", name+".jsonl")) {
			var head struct {
				Event string `json:"hook_event_name"`
				Tool  string `json:"tool_name"`
			}
			if err := json.Unmarshal([]byte(line), &head); err != nil {
				t.Fatal(err)
			}
			payloads[head.Event+" "+head.Tool] = strings.ReplaceAll(line, "/tmp/demo-home", user)
		}
	}
	command, err := json.Marshal("cat > /tmp/x <<EOF\n" + testjail.Dirt + "\nEOF\ngit commit -m '" + testjail.Dirt + "' && echo " + testjail.Dirt + " > /tmp/y; curl -H " + testjail.Dirt)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"PreToolUse", "PostToolUse", "PostToolUseFailure"} {
		payloads[event+" a command"] = `{"hook_event_name":"` + event + `","session_id":"s-door","cwd":"/tmp","tool_name":"Bash","tool_use_id":"t-` + event + `",
			"tool_input":{"command":` + string(command) + `,"description":"x"},"tool_response":{"stdout":"x","stderr":"x"},"error":"x"}`
	}
	for _, tool := range []string{"Grep", "WebFetch", "Agent", "Skill", "NotebookEdit", "Monitor"} {
		payloads["PostToolUse "+tool] = `{"hook_event_name":"PostToolUse","session_id":"s-door","cwd":"/tmp","tool_name":"` + tool + `","tool_use_id":"t-` + tool + `",
			"tool_input":{"pattern":"x","path":"x","glob":"x","url":"https://x.test/x","subagent_type":"x","model":"x","skill":"x","notebook_path":"/tmp/x","cell_id":"x","command":"x","type":"x"},"tool_response":"x"}`
	}
	return payloads
}

// Each kind of value that must not be stored or logged goes in by every way
// there is, in every field; nothing the weekly check looks for comes out.
func TestNothingTheCheckFindsIsEverWritten(t *testing.T) {
	ledger := readLines(t, filepath.Join("..", "..", "internal", "callmeter", "testdata", "ledger", "sample-15.jsonl"))
	chat := filepath.Join("..", "..", "internal", "hookentry", "testdata", "callmeter", "demo-home", ".claude", "projects", "-tmp-demo-proj")

	t.Run("hooks", func(t *testing.T) {
		payloads := hookPayloads(t, "/tmp/demo-home")
		for name, payload := range payloads {
			t.Run(name, func(t *testing.T) {
				c := doorCLI(t, nil)
				payload := strings.ReplaceAll(payload, `"cwd":"/tmp"`, `"cwd":"`+c.user+`"`)
				for _, dirt := range []string{testjail.Dirt, testjail.DirtyToken} {
					for i, soiled := range append(testjail.Soiled(payload, dirt), payload, dirt, payload[:len(payload)/2]+dirt) {
						// Rows of its own, which no later run writes over.
						for _, id := range []string{`"session_id":"`, `"agent_id":"`, `"tool_use_id":"`} {
							soiled = strings.ReplaceAll(soiled, id, fmt.Sprintf("%s%d-%d-", id, len(dirt), i))
						}
						if code, _, _ := c.run(soiled, "hook"); code != 0 {
							t.Fatalf("hook = %d", code)
						}
					}
				}
				c.holdsNothing()
				if n := c.count("SELECT count(*) FROM sessions WHERE cwd LIKE '%demo@" + "example.test%'"); strings.Contains(payload, c.user) && n == 0 {
					t.Error("a directory is not stored as typed")
				}
			})
		}
	})

	t.Run("transcripts, by backfill and by reports", func(t *testing.T) {
		c := doorCLI(t, nil)
		// Signed in, so the user's .claude is a config home weekly-limit reads.
		writeLines(t, filepath.Join(c.user, ".claude.json"), []string{`{"oauthAccount":{"accountUuid":"u"}}`})
		files := map[string]string{"main": "406b5ade-ce88-4f9f-8ea1-7e9aa4fd2a31.jsonl", "marks": "marks-transcript.jsonl",
			"sub": "b2c7b094-91c1-4b76-8621-258b240b695a/subagents/agent-a06aef038839fab57.jsonl"}
		n := 0
		for name, file := range files {
			for i, lines := range testjail.SoiledCopies(readLines(t, filepath.Join(chat, file)), testjail.Dirt, 60) {
				session := fmt.Sprintf("%s-%d", name, i)
				// Every copy is a chat of its own, with requests and calls of its own.
				own := strings.NewReplacer("msg_", "msg_"+session, "toolu_", "toolu_"+session, "req_", "req_"+session, `"uuid":"`, `"uuid":"`+session, `"parentUuid":"`, `"parentUuid":"`+session,
					"406b5ade-ce88-4f9f-8ea1-7e9aa4fd2a31", session, "b2c7b094-91c1-4b76-8621-258b240b695a", session, "sess-demo", session)
				for j := range lines {
					lines[j] = own.Replace(lines[j])
				}
				path := filepath.Join(c.user, ".claude", "projects", "-tmp", session+".jsonl")
				payload := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": session, "transcript_path": path, "cwd": c.user, "prompt": testjail.Dirt}
				if name == "sub" {
					agent := "a" + session
					writeLines(t, filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-"+agent+".jsonl"), lines)
					lines = []string{`{"type":"user","sessionId":"` + session + `","uuid":"` + session + `","message":{"role":"user","content":"x"}}`}
					payload["hook_event_name"], payload["agent_id"] = "SubagentStart", agent
				}
				writeLines(t, path, lines)
				if n++; n%6 == 5 {
					continue // a chat no hook ran in: weekly-limit alone finds it
				}
				stdin, _ := json.Marshal(payload)
				c.run(string(stdin), "hook")
			}
		}
		// The chats began before their transcripts' first entries and are quiet now.
		began := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		c.exec("UPDATE sessions SET first_ts = ?1, last_ts = last_ts - ?2", began, (2 * time.Hour).Milliseconds())
		c.exec("UPDATE events SET ts = ?1", began)
		c.exec("UPDATE agents SET started = ?1", began)
		c.exec("UPDATE agent_turns SET started = ?1", began)
		for _, args := range [][]string{{"backfill"}, {"report", "files"}, {"report", "cost"}, {"report", "weekly-limit"}} {
			if code, _, stderr := c.run("", args...); code != 0 {
				t.Fatalf("%v = %d, %s", args, code, stderr)
			}
		}
		c.holdsNothing()
		for _, read := range []string{"requests WHERE source = 'transcript' AND agent_id IS NULL", "requests WHERE agent_id IS NOT NULL", "calls", "unhooked_requests", "stop_hook_runs", "compactions", "turn_durations", "session_costs"} {
			if n := c.count("SELECT count(*) FROM " + read); n < 10 {
				t.Errorf("%d %s were read: the case proves little", n, read)
			}
		}
	})

	t.Run("cost ledger", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "ledger@"+"example.test")
		c := doorCLI(t, map[string]string{"CALLMETER_COST_LEDGER_DIR": dir})
		c.seed()
		for i, lines := range testjail.SoiledCopies(ledger, testjail.Dirt, 20) {
			writeLines(t, filepath.Join(dir, fmt.Sprintf("00000000-0000-4000-8000-%012d.jsonl", i)), append(lines, testjail.Dirt, `{"request_id":"`+testjail.DirtyToken+`"}`))
		}
		writeLines(t, filepath.Join(dir, "s-hook.jsonl"), append(ledger, testjail.Dirt))
		c.run(`{"hook_event_name":"SessionEnd","session_id":"s-hook","cwd":"/tmp","reason":"other"}`, "hook")
		if err := os.MkdirAll(filepath.Join(dir, "s-broken.jsonl"), 0o700); err != nil { // no file: a fault naming its path
			t.Fatal(err)
		}
		c.run(`{"hook_event_name":"SessionEnd","session_id":"s-broken","cwd":"/tmp","reason":"other"}`, "hook")
		c.run("", "backfill")
		c.run("", "report", "cost")
		c.holdsNothing()
		if n := c.count("SELECT count(*) FROM requests WHERE source = 'ledger'"); n == 0 {
			t.Error("no ledger line was read: the case proves nothing")
		}
	})

	t.Run("meter", func(t *testing.T) {
		c := doorCLI(t, map[string]string{})
		seat := filepath.Join(c.user, "seat")
		c.env["CLAUDE_CONFIG_DIR"] = seat
		c.seed()
		payload := `{"session_id":"sess","model":{"id":"m"},"rate_limits":{"five_hour":{"used_percentage":12,"resets_at":1786848660},"seven_day":{"used_percentage":73.5,"resets_at":1787122800}}}`
		for i, account := range append(testjail.Soiled(`{"oauthAccount":{"accountUuid":"u","organizationUuid":"o","organizationRateLimitTier":"t","emailAddress":"x"}}`, testjail.Dirt), `{}`) {
			writeLines(t, filepath.Join(seat, ".claude.json"), []string{account})
			for _, soiled := range append(testjail.Soiled(payload, testjail.Dirt), payload) {
				c.run(strings.ReplaceAll(soiled, "12", fmt.Sprint(12+i)), "meter")
			}
		}
		line := `{"time":"2026-09-01T11:00:00Z","account":"a","meter":"seven_day","used_percentage":4,"resets_at":"2026-09-04T06:00:00Z","host":"box"}`
		for _, soiled := range append(testjail.Soiled(line, testjail.Dirt), testjail.Soiled(line, testjail.DirtyToken)...) {
			c.run(soiled, "import-readings")
		}
		// A store out of reach: the readings wait in the log folder.
		if err := os.Rename(c.state, c.state+".aside"); err != nil {
			t.Fatal(err)
		}
		writeLines(t, c.state, nil)
		for _, soiled := range append(testjail.Soiled(payload, testjail.Dirt), payload) {
			c.run(strings.ReplaceAll(soiled, "12", "90"), "meter")
		}
		if err := os.Remove(c.state); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(c.state+".aside", c.state); err != nil {
			t.Fatal(err)
		}
		c.holdsNothing()
		c.seed() // a hook takes them in
		c.holdsNothing()
		if n := c.count("SELECT count(*) FROM meter_readings WHERE used_percentage = 90 AND seat_dir LIKE '%demo@" + "example.test%'"); n == 0 {
			t.Error("a kept reading lost its seat")
		}
	})

	t.Run("lost runs and the archive", func(t *testing.T) {
		c := doorCLI(t, map[string]string{"CALLMETER_RETENTION_DAYS": "30"})
		c.seed()
		for _, dirt := range []string{testjail.Dirt, testjail.DirtyToken} {
			now := time.Now().Unix()
			writeLines(t, paths.Missed(c.logs()), []string{fmt.Sprintf("%d\tStop\t%s (pid 1)\t%s", now, dirt, dirt), fmt.Sprintf("+%d\t%s\tx (pid 1)\t%s\t%s\t%s", now, dirt, dirt, dirt, dirt), dirt})
			c.run("", "report", "files")
		}
		if err := os.RemoveAll(c.logs()); err != nil { // the lines above are the test's, not callmeter's
			t.Fatal(err)
		}
		// What an older version stored goes to the archive without it.
		c.exec("INSERT INTO sessions (session_id, model, last_ts, first_ts) VALUES (?1, ?1, 1, 1)", testjail.Dirt)
		c.exec("INSERT INTO stop_hook_runs (entry_id, seq, ts, name) VALUES ('e', 0, 1, 'I')")
		c.exec("INSERT INTO calls (tool_use_id, tool, ts, file_path) VALUES ('t', 'Read', 1, ?1)", "/x/"+testjail.Dirt)
		c.run("", "report", "files")
		c.holdsNothing()
		if n := c.count("SELECT count(*) FROM sessions WHERE last_ts = 1"); n != 0 {
			t.Error("the old rows were not archived: the case proves nothing")
		}
	})

	t.Run("logs", func(t *testing.T) {
		c := doorCLI(t, nil)
		dir := t.TempDir()
		for _, env := range []string{"", dir} { // the default folder and the shared one
			log := pluginlog.Open("1.2.3", func(name string) string {
				return map[string]string{"HOME": c.user, pluginlog.EnvDir: env}[name]
			}, os.Stderr).Bind(testjail.Dirt)
			for _, level := range []string{"info", "warning", "error", testjail.Dirt} {
				d := testjail.Dirt
				log.Failed(pluginlog.Row{Level: level, Event: d, Msg: d, Where: d, Plugin: d, Version: d, Detail: pluginlog.Fields{pluginlog.FieldPath: "\n" + d, "prompt": d, pluginlog.Field(d): 7}}, fmt.Errorf("a\n%s", d), []byte(d))
			}
		}
		c.holdsNothing()
		if left, err := pluginlog.Check(filepath.Join(dir, "callmeter")); err != nil || len(left) != 0 {
			t.Errorf("the shared folder: %v, %v", left, err)
		}
	})
}

// A name no field is known by is stored cut too: callmeter's own copy of the
// value a tool keyed by an address.
func TestAFieldNamedByAnAddressIsCut(t *testing.T) {
	got, err := callmeter.SanitizeInput("mcp__mail__send", json.RawMessage(`{"demo@`+`example.test":3}`))
	if err != nil || got != `{"[cut]":3}` {
		t.Errorf("input = %s, %v", got, err)
	}
}
