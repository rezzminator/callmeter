package ingest

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/omp"
)

// evalCode reads a file, runs a test and commits twice.
const evalCode = `open('/work/repo/in.txt').read()  # ` + secret + `
where = '/work/repo'
sh(f"cd {where} && nice -n 5 go test ./...")
await d.commit("` + secret + `")`

// busyChat is a chat with one of everything: a command, a ranged read, an edit
// of two files, an eval cell, two sub-agents of one call, one of them with its
// own, a background job, a failed and a stopped answer, a shake, side calls and
// an end.
func busyChat(h *home) *file {
	f := h.main(chatID, epoch, nil)
	f.add(1, "model_change", m{"model": "anthropic/claude-opus-5-6"})
	f.add(1, "thinking_level_change", m{"thinkingLevel": "medium"})
	f.custom(1, "session_activation", nil)
	f.user(1000, "please", m{"richText": []any{secret}})
	f.add(50, "model_usage", m{"purpose": "auto-thinking", "provider": "anthropic", "model": "claude-haiku-5-5", "stopReason": "stop", "duration": 80,
		"usage": m{"input": 100, "output": 2, "cacheRead": 0, "cacheWrite": 0, "cost": m{"total": 0.000011}}, "completion": m{"reply": secret}})
	f.reply(1000, "toolUse", "msg_1", nil,
		call{"toolu_bash", "bash", m{"command": "cd sub && git commit -m '" + secret + "'", "i": secret, "timeout": nil}},
		call{"toolu_read", "read", m{"path": "a.go:50-59", "i": secret}})
	f.add(1, "credential_pin", m{"provider": "anthropic", "hash": pin()})
	f.result(400, "toolu_bash", "bash", "[main abc1234] "+secret, m{"wallTimeMs": 380}, false)
	f.result(10, "toolu_read", "read", "50|x\n51|y", m{"fileSize": 900, "totalLines": 120, "resolvedPath": "/work/repo/a.go",
		"displayContent": m{"text": "x\ny", "startLine": 50, "lineNumbers": []int{50, 51}}}, false)
	f.reply(500, "toolUse", "msg_2", nil, call{"toolu_edit", "edit", m{"input": secret}}, call{"toolu_eval", "eval", m{"language": "py", "code": evalCode}})
	f.result(100, "toolu_edit", "edit", "ok", m{"diff": secret, "perFileResults": []m{
		{"path": "/work/repo/a.go", "diff": " 1|" + secret + "\n-2|b\n+2|c\n+3|d", "op": "update"},
		{"path": "/work/repo/b.go", "diff": "+1|x", "op": "update"},
		{"path": "/work/repo/c.go", "diff": "", "op": "update", "rejected": "no match"},
	}}, false)
	f.result(100, "toolu_eval", "eval", "7\n[main aaa1111] "+secret+"\n[main bbb2222] "+secret, m{"language": "python", "cells": []m{{"exitCode": 0}},
		"changes": []m{{"tool": "write", "args": m{}, "inner": m{"resolvedPath": "/work/repo/out.txt"}}}}, false)
	f.reply(500, "toolUse", "msg_3", nil, call{"toolu_task", "task", m{"context": secret, "tasks": []m{
		{"name": "Anna", "agent": "reviewer", "task": secret}, {"name": "Ben", "agent": "reviewer", "task": secret}}}})
	f.result(50, "toolu_task", "task", "spawned", m{"async": m{"state": "running", "jobId": "task_1", "type": "task"},
		"progress": []m{{"id": "Anna", "agent": "reviewer"}, {"id": "Ben", "agent": "reviewer"}}}, false)
	f.reply(500, "stop", "msg_4", nil)
	f.custom(5000, "job_result", m{"toolCallId": "toolu_task", "toolName": "task", "result": m{"content": []m{{"type": "text", "text": secret}},
		"details": m{"async": m{"state": "completed", "jobId": "task_1", "type": "task"}}}})
	f.add(5, "custom_message", m{"customType": "async-result", "content": secret, "attribution": "agent", "display": true,
		"details": m{"jobs": []m{{"jobId": "task_1", "agentId": "Anna", "status": "completed"}}}})
	f.reply(500, "stop", "msg_5", m{"providerRetries": []m{{"attempt": 1, "delayMs": 300, "reason": secret}}})
	f.custom(100, "shake-delta-v1", m{"at": 1, "ops": []m{{"kind": "images", "entryId": "x"}},
		"marker": m{"method": "shake", "trigger": "cold-resume", "tokensBefore": 90000, "tokensAfter": 40000}})
	f.user(1000, "again", nil)
	f.reply(500, "error", "", m{"usage": m{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "cost": m{"total": 0}}, "errorStatus": 429, "errorMessage": secret})
	f.user(1000, "once more", nil)
	f.reply(500, "toolUse", "msg_6", nil, call{"toolu_cut", "bash", m{"command": "sleep 100"}})
	f.custom(1000, "session_exit", m{"reason": "sighup", "kind": "signal", "recordedAt": stamp(f.at)})

	anna := h.agent(f, epoch+4100, "Anna", "01aaaaaa-0000-7000-8000-00000000000a", "toolu_task")
	anna.user(1, "task", m{"attribution": "agent"})
	anna.reply(300, "toolUse", "msg_a1", nil, call{"toolu_a1", "bash", m{"command": "false"}})
	anna.result(100, "toolu_a1", "bash", "boom", m{"exitCode": 3}, true)
	anna.reply(300, "stop", "msg_a2", nil)
	anna.custom(10, "session_exit", m{"reason": "dispose", "kind": "normal"})
	anna.add(2000, "custom_message", m{"customType": "irc:incoming", "content": secret, "attribution": "agent", "details": m{}})
	anna.reply(300, "stop", "msg_a3", nil)

	carl := h.agent(f, epoch+4500, "Anna/Anna.Carl", "01aaaaaa-0000-7000-8000-00000000000c", "toolu_a1")
	carl.reply(100, "stop", "msg_c1", nil)
	return f
}

// pin is the hash omp gives the fixture's account.
func pin() string {
	sum := sha256.Sum256([]byte("anthropic\x00" + account + "\x00a@example.com\x00org-1\x00"))
	return hex.EncodeToString(sum[:])
}

func TestAChatIsRecordedWithEverythingItsFilesHold(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})

	want(t, "calls", query(t, h.store, `SELECT tool_use_id, tool, COALESCE(agent_type, 'main'), request_id, failed, error, duration_ms, bytes_delivered, effort FROM calls ORDER BY ts, tool_use_id`),
		"toolu_bash|Bash|main|msg_1|0|-|406|26|high",
		"toolu_read|Read|main|msg_1|0|-|411|9|high",
		"toolu_edit|Edit|main|msg_2|0|-|105|2|high",
		"toolu_eval|Eval|main|msg_2|0|-|200|55|high",
		"toolu_task|Agent|main|msg_3|0|-|5550|7|high",
		"toolu_a1|Bash|reviewer|msg_a1|1|Exit code 3|100|4|high",
		"toolu_cut|Bash|main|msg_6|1|rejected or interrupted by the user|1000|-|high")
	want(t, "the commit, the read range, the edit", query(t, h.store, `SELECT commit_sha, commit_branch, file_path, read_start, read_lines, read_total_lines, file_bytes, lines_added, lines_removed
		FROM calls WHERE tool_use_id IN ('toolu_bash', 'toolu_read', 'toolu_edit') ORDER BY ts, tool_use_id`),
		"abc1234|main|-|-|-|-|-|-|-",
		"-|-|/work/repo/a.go|50|2|120|900|-|-",
		"-|-|/work/repo/a.go|-|-|-|-|2|1")
	want(t, "the other files of a call", query(t, h.store, "SELECT tool_use_id, seq, tool, file_path, lines_added, lines_removed FROM call_files ORDER BY 1"),
		"toolu_edit|1|Edit|/work/repo/b.go|1|0",
		"toolu_eval|1|Write|/work/repo/out.txt|-|-")
	want(t, "what an eval cell reads and runs", query(t, h.store, "SELECT lang, program, args, files FROM command_parts WHERE tool_use_id = 'toolu_eval' ORDER BY seq"),
		"python|python3|[]|[\"read-whole\\t\\t0\\t/work/repo/in.txt\"]", `sh|cd|["$_"]|[]`, `sh|go|["test","./..."]|[]`)
	want(t, "its commits and its test", query(t, h.store, `SELECT c.commit_sha, c.commit_branch, c.test_runner, m.commit_sha, m.commit_branch
		FROM calls c JOIN call_commits m USING (tool_use_id)`), "aaa1111|main|go|bbb2222|main")
	want(t, "requests", query(t, h.store, `SELECT request_id, source, COALESCE(agent_id, 'main'), stop_reason, context_tokens, output_tokens, cache_creation_1h_tokens, cost_usd_micros, cost_source, query_source, calls, account_uuid = ?
		FROM requests ORDER BY ts, request_id`, account),
		chatID+":00000005|ledger|main|end_turn|100|2|-|11|omp|auto-thinking|-|1",
		"msg_1|hook|main|tool_use|1110|20|100|1440|omp|repl_main_thread|2|1",
		"msg_2|hook|main|tool_use|1110|20|100|1440|omp|repl_main_thread|2|1",
		"msg_3|hook|main|tool_use|1110|20|100|1440|omp|repl_main_thread|1|1",
		"msg_4|hook|main|end_turn|1110|20|100|1440|omp|repl_main_thread|0|1",
		"msg_a1|hook|"+chatID+"/Anna|tool_use|1110|20|100|1440|omp|agent:reviewer|1|1",
		"msg_c1|hook|"+chatID+"/Anna/Anna.Carl|end_turn|1110|20|100|1440|omp|agent:reviewer|0|1",
		"msg_a2|hook|"+chatID+"/Anna|end_turn|1110|20|100|1440|omp|agent:reviewer|0|1",
		"msg_a3|hook|"+chatID+"/Anna|end_turn|1110|20|100|1440|omp|agent:reviewer|0|1",
		"msg_5|hook|main|end_turn|1110|20|100|1440|omp|repl_main_thread|0|1",
		chatID+":0000001a|hook|main|error|0|0|-|0|omp|repl_main_thread|0|1",
		"msg_6|hook|main|tool_use|1110|20|100|1440|omp|repl_main_thread|1|1")
	first := chatID + ":00000004"
	want(t, "agents", query(t, h.store, "SELECT agent_id, agent_type, prompt_id = ?, parent_tool_use_id, total_tokens, tool_uses, model, verdict FROM agents ORDER BY 1", first),
		chatID+"/Anna|reviewer|1|toolu_task|3390|1|claude-opus-5-6|DONE",
		chatID+"/Anna/Anna.Carl|reviewer|1|toolu_a1|1130|0|claude-opus-5-6|DONE")
	want(t, "agent turns", query(t, h.store, "SELECT agent_id, seq, stopped - started FROM agent_turns ORDER BY 1, 2"),
		chatID+"/Anna|1|706", chatID+"/Anna|2|300", chatID+"/Anna/Anna.Carl|1|100")
	want(t, "prompts and turn ends", query(t, h.store, `SELECT event, COALESCE(origin, error_type, reason, source, trigger), prompt_bytes FROM events
		WHERE agent_id IS NULL AND event != 'PreCompact' ORDER BY ts, event`),
		"SessionStart|startup|-", "UserPromptSubmit|person|18", "Stop|-|-", "UserPromptSubmit|task|11", "Stop|-|-", "PostCompact|cold_resume|-",
		"UserPromptSubmit|person|17", "StopFailure|rate_limit|-", "UserPromptSubmit|person|21", "SessionEnd|sighup|-")
	want(t, "turns", query(t, h.store, "SELECT prompt_id, origin, background_tasks FROM turns WHERE event = 'Stop' ORDER BY ts"),
		first+`|person|[{"id":"task_1","status":"running","type":"task"}]`, chatID+":00000016|task|[]")
	want(t, "turn lengths", query(t, h.store, "SELECT duration_ms, message_count, background_agents FROM turn_durations ORDER BY ts"), "3236|10|1", "500|1|0")
	want(t, "compactions", query(t, h.store, "SELECT trigger, pre_tokens, post_tokens, cumulative_dropped_tokens FROM compactions"), "cold_resume|90000|40000|50000")
	want(t, "refused attempts", query(t, h.store, "SELECT request_id, type, input_tokens FROM request_iterations"), "msg_5|provider_retry|-")
	want(t, "the session", query(t, h.store, "SELECT engine, model, start_source, end_reason, cwd, seat_dir = ?, attended, transcript_state FROM sessions", h.dir),
		"omp|claude-opus-5-6|startup|sighup|/work/repo|1|1|read")
	want(t, "the chat's cost", query(t, h.store, "SELECT round(cost_usd * 1e6), api_no_retry_ms - api_ms FROM session_costs"), "14411|-300")
	want(t, "faults", query(t, h.store, "SELECT stage, error FROM faults"))
	if meters := query(t, h.store, "SELECT meter, used_percentage, account_uuid FROM meter_readings"); len(meters) != 1 {
		t.Errorf("usage meters of omp's history: %v", meters)
	}
}

func TestNoTextOfAChatIsStored(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	openStore(t, h.store).DB().Exec("VACUUM INTO ?", filepath.Join(h.store, "whole.db"))
	for _, path := range []string{"whole.db", "callmeter.db", "callmeter.db-wal"} {
		if raw, err := os.ReadFile(filepath.Join(h.store, path)); err == nil && bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%s holds text of the chat", path)
		}
	}
	for _, private := range []string{"a@example.com", "ciphertext"} {
		if strings.Contains(dump(t, h.store), private) {
			t.Errorf("the store holds %q of omp's credentials", private)
		}
	}
}

// A chat read as it is written, a line at a time, is the chat read whole
// afterwards; and reading either again changes nothing.
func TestLiveAndLaterReadingStoreTheSame(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	whole := dump(t, h.store)
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	sameDump(t, "a second reading", dump(t, h.store), whole)

	live := filepath.Join(h.user, "live")
	taken := map[*file]int{}
	for range 200 {
		// The file whose next line is the earliest grows by it, half of the one
		// after it standing there too: a line omp is still writing.
		var next *file
		for _, f := range h.files {
			if taken[f] < len(f.lines) && (next == nil || lineTime(t, f, taken[f]) < lineTime(t, next, taken[next])) {
				next = f
			}
		}
		if next == nil {
			break
		}
		if taken[next]++; taken[next] == 1 {
			taken[next]++ // the title slot and the header are written together
		}
		for _, f := range h.files {
			if err := os.RemoveAll(f.path); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range h.files {
			if n := taken[f]; n > 0 {
				text := strings.Join(f.lines[:n], "\n") + "\n"
				if n < len(f.lines) {
					text += f.lines[n][:len(f.lines[n])/2]
				}
				write(t, f.path, text)
			}
		}
		h.ingest(live, Request{File: f.path, Home: h.dir})
	}
	sameDump(t, "reading line by line", dump(t, live), whole)
	if summary := h.ingest(live, Request{All: true}); summary.Unchanged != 1 || summary.Entries != 0 {
		t.Errorf("a reading of every chat with nothing new = %+v", summary)
	}
}

func lineTime(t *testing.T, f *file, n int) int64 {
	t.Helper()
	if n < 2 {
		return f.at - 1<<40 // the head: first of all
	}
	e, err := omp.ParseEntry([]byte(f.lines[n]))
	if err != nil || e == nil {
		t.Fatalf("line %d: %v", n, err)
	}
	return int64(e.Timestamp)
}

func TestTwoReadingsAtOnceStoreOnce(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	both := filepath.Join(h.user, "both")
	var wait sync.WaitGroup
	for range 3 {
		wait.Go(func() {
			if _, err := Run(context.Background(), Request{File: f.path, Home: h.dir, Getenv: h.getenv(both)}); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	sameDump(t, "three readings at once", dump(t, both), dump(t, h.store))
}

// omp writes a file anew to move the chat or to mark an answer it asked for
// again: what was read is found where it lies now, and a file cut short is read
// again from its start.
func TestARewrittenFileIsReadOnWithoutRepeats(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	whole := dump(t, h.store)

	parts := filepath.Join(h.user, "parts")
	cut := 14
	write(t, f.path, strings.Join(f.lines[:cut], "\n")+"\n")
	h.ingest(parts, Request{File: f.path, Home: h.dir})
	moved := strings.Replace(strings.Join(f.lines, "\n"), `"cwd":"/work/repo"`, `"previousSessionFiles":["/an/older/place.jsonl"],"cwd":"/work/repo"`, 1)
	write(t, f.path, moved+"\n")
	if summary := h.ingest(parts, Request{File: f.path, Home: h.dir}); summary.Entries >= len(f.lines) {
		t.Errorf("the rewritten file was read again whole: %d entries", summary.Entries)
	}
	sameDump(t, "a file rewritten between two readings", dump(t, parts), whole)

	write(t, f.path, strings.Join(f.lines[:cut], "\n")+"\n")
	h.ingest(parts, Request{File: f.path, Home: h.dir})
	write(t, f.path, strings.Join(f.lines, "\n")+"\n")
	h.ingest(parts, Request{File: f.path, Home: h.dir})
	sameDump(t, "a file cut short and grown again", dump(t, parts), whole)
}

// A fork opens with a copy of its parent's history, sub-agents included: that
// stays the parent's, and only what came after is the fork's.
func TestAForkOwnsOnlyWhatItAdded(t *testing.T) {
	h := newHome(t)
	parent := busyChat(h)
	h.write()
	const forkID = "01bbbbbb-0000-7000-8000-000000000002"
	fork := h.main(forkID, parent.at+1000, m{"parentSession": chatID, "forkTrigger": "fork"})
	fork.lines = append(fork.lines, parent.lines[2:]...)
	fork.n = 100
	fork.user(1000, "another way", nil)
	fork.reply(500, "stop", "msg_f1", nil)
	copied := filepath.Join(strings.TrimSuffix(fork.path, ".jsonl"), "Anna.jsonl")
	write(t, fork.path, strings.Join(fork.lines, "\n")+"\n")
	write(t, copied, strings.Join(h.files[1].lines, "\n")+"\n")
	h.ingest(h.store, Request{All: true})
	want(t, "requests by chat", query(t, h.store, "SELECT session_id, COUNT(*) FROM requests GROUP BY 1 ORDER BY 1"), chatID+"|12", forkID+"|1")
	want(t, "the fork", query(t, h.store, `SELECT start_source, (SELECT COUNT(*) FROM calls WHERE session_id = s.session_id), (SELECT COUNT(*) FROM agents WHERE session_id = s.session_id),
		(SELECT COUNT(*) FROM events WHERE session_id = s.session_id AND event = 'UserPromptSubmit') FROM sessions s WHERE session_id = ?`, forkID), "fork|0|0|1")
}

// A chat that moves to another account pays from it from the first answer the
// new pin follows.
func TestAnAnswerIsPaidByTheAccountPinnedBehindIt(t *testing.T) {
	h := newHome(t)
	const second = "99999999-2222-4333-8444-555555555555"
	twin := filepath.Join(h.user, ".omp", "profiles", "2", "agent")
	if err := os.MkdirAll(twin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(h.dir, "sessions"), filepath.Join(twin, "sessions")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(h.dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(twin, "agent.db"), string(bytes.ReplaceAll(raw, []byte(account), []byte(second))))
	sum := sha256.Sum256([]byte("anthropic\x00" + second + "\x00a@example.com\x00org-1\x00"))

	f := h.main(chatID, epoch, nil)
	f.user(1000, "one", nil)
	f.reply(500, "stop", "msg_1", nil)
	f.add(1, "credential_pin", m{"provider": "anthropic", "hash": pin()})
	f.user(1000, "two", nil)
	f.reply(500, "stop", "msg_2", nil)
	f.user(1000, "three", nil)
	f.reply(500, "stop", "msg_3", nil)
	f.add(1, "credential_pin", m{"provider": "anthropic", "hash": hex.EncodeToString(sum[:])})
	f.user(1000, "four", nil)
	f.reply(500, "stop", "msg_4", nil)
	f.reply(500, "stop", "msg_5", m{"provider": "amazon-bedrock", "credentialId": nil})
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	paid := []string{"msg_1|" + account, "msg_2|" + account, "msg_3|" + second, "msg_4|" + second, "msg_5|-"}
	want(t, "accounts", query(t, h.store, "SELECT request_id, account_uuid FROM requests ORDER BY 1"), paid...)

	t.Setenv("HOME", h.user)
	requests, err := omp.Requests(h.dir, f.path)
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, r := range requests {
		if r.Account == "" {
			r.Account = "-"
		}
		read = append(read, r.ID+"|"+r.Account)
	}
	want(t, "accounts read without a store", read, paid...)
}

// The extension's events add what the file lacks, and tell a start or an end
// the file tells too only once.
func TestTheExtensionsEventsJoinTheFile(t *testing.T) {
	h := newHome(t)
	f := h.main(chatID, epoch, nil)
	f.add(1, "model_change", m{"model": "anthropic/claude-opus-5-6"})
	f.user(1000, "go", nil)
	f.reply(500, "stop", "msg_1", nil)
	f.custom(100, "session_exit", m{"reason": "dispose", "kind": "normal"})
	at := func(ms int64) string { return `"session":"` + chatID + `","at":` + strconv.FormatInt(epoch+ms, 10) }
	before := `{"type":"start",` + at(-40) + `,"agent":null,"reason":"startup","attended":true,"mode":"tui","cwd":"/work/repo","version":"19.9.0"}
{"type":"mode",` + at(-30) + `,"agent":null,"approval_mode":"write"}
{"type":"limits",` + at(1400) + `,"agent":null,"provider":"anthropic","credential":1,"headers":{"anthropic-ratelimit-unified-5h-utilization":"0.25","anthropic-ratelimit-unified-5h-reset":"1790010000"}}
{"type":"approval",` + at(1450) + `,"agent":null,"state":"denied","tool":"bash","call":"toolu_x","by":"local"}
{"type":"nonsense",` + at(1451) + `}
{"type":"waiting",` + at(1700) + `,"agent":null}
`
	after := `{"type":"end",` + at(1700) + `,"agent":null,"reason":"shutdown"}
{"type":"stop",` + at(1600) + `,"agent":null,"effort":"high","background":{"bash":1}}
`
	// The start is told before omp made the file, once more with it, and the end
	// after it.
	h.ingest(h.store, Request{File: f.path, Home: h.dir, Events: strings.NewReader(before)})
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir, Events: strings.NewReader(before + after)})
	h.ingest(h.store, Request{File: f.path, Home: h.dir, Events: strings.NewReader(before + after)})
	want(t, "events", query(t, h.store, "SELECT event, COALESCE(source, reason, tool_name, origin, json_extract(detail, '$.notification_type'), '-') FROM events ORDER BY ts, event"),
		"SessionStart|startup", "UserPromptSubmit|person", "PermissionDenied|Bash", "Stop|-", "SessionEnd|exit", "Notification|idle_prompt")
	want(t, "the chat", query(t, h.store, "SELECT attended, end_reason, engine FROM sessions"), "1|exit|omp")
	want(t, "the meter", query(t, h.store, "SELECT meter, used_percentage, resets_at, account_uuid FROM meter_readings WHERE session_id IS NOT NULL"),
		"five_hour|25|1790010000000|"+account)
}

// The journal omp keeps of every changed file gives an edit its sizes, and says
// which write made the file.
func TestTheJournalGivesAWriteItsSizes(t *testing.T) {
	h := newHome(t)
	f := h.main(chatID, epoch, nil)
	f.user(1000, "go", nil)
	f.reply(500, "toolUse", "msg_1", nil, call{"toolu_w", "write", m{"path": "new.txt", "content": "one\ntwo\n"}})
	f.result(100, "toolu_w", "write", "Successfully wrote 8 bytes", m{"resolvedPath": "/work/repo/new.txt"}, false)
	wrote := f.at - 10
	f.reply(500, "toolUse", "msg_2", nil, call{"toolu_e", "edit", m{"input": secret}})
	f.result(100, "toolu_e", "edit", "ok", m{"path": "/work/repo/old.txt", "op": "update", "diff": "-2|b\n+2|longer"}, false)
	edited := f.at - 10
	h.write()
	folder := strings.TrimSuffix(f.path, ".jsonl")
	line := func(at int64, path, rest string) string {
		return `{"type":"change","at":` + strconv.FormatInt(at, 10) + `,"agent":"Main","path":"/work/repo/` + path + `",` + rest + "}\n"
	}
	write(t, filepath.Join(folder, "changes.jsonl"),
		line(wrote, "new.txt", `"tool":"write","base":null,"edit":[[0,0,["one","two",""]]]`)+
			line(edited-400, "old.txt", `"tool":"bash","base":"6-x","edit":[[2,0,["d"]]]`)+
			line(edited, "old.txt", `"tool":"edit","gap":[[0,1,["A"]]],"edit":[[1,1,["longer"]]]`))
	var blob bytes.Buffer
	zipped := gzip.NewWriter(&blob)
	_, _ = zipped.Write([]byte("a\nb\nc\n"))
	_ = zipped.Close()
	write(t, filepath.Join(folder, "blobs", "6-x"), blob.String())
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	want(t, "sizes", query(t, h.store, "SELECT tool_use_id, file_path, file_bytes_before, file_bytes, lines_added, lines_removed FROM calls ORDER BY ts"),
		"toolu_w|/work/repo/new.txt|0|8|2|0", "toolu_e|/work/repo/old.txt|8|13|1|1")
}

// The readers of a Claude Code transcript read an omp file as one.
func TestTranscriptReadersReadAnOmpFile(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	found, err := callmeter.FindRequests(f.path, []string{"toolu_bash", "toolu_edit", "toolu_none"})
	if err != nil || len(found) != 2 || found["toolu_edit"].MessageID != "msg_2" || *found["toolu_edit"].CostMicros != 1440 || *found["toolu_edit"].CacheCreation1h != 100 {
		t.Errorf("FindRequests = %+v, %v", found, err)
	}
	results, err := callmeter.FindResults(callmeter.SubagentTranscriptPath(f.path, chatID+"/Anna"), []string{"toolu_a1"})
	if got := results["toolu_a1"]; err != nil || !got.Failed || got.Outcome != "Exit code 3" || got.Bytes != 4 {
		t.Errorf("FindResults = %+v, %v", results, err)
	}
	if agents := callmeter.SubagentTranscripts(f.path); strings.Join(agents, " ") != chatID+"/Anna "+chatID+"/Anna/Anna.Carl" {
		t.Errorf("SubagentTranscripts = %v", agents)
	}
	kind, parent, err := callmeter.SubagentMeta(f.path, chatID+"/Anna/Anna.Carl")
	if kind != "reviewer" || parent != "toolu_a1" || err != nil {
		t.Errorf("SubagentMeta = %q, %q, %v", kind, parent, err)
	}
	totals, err := callmeter.ReadAgentTotals(callmeter.SubagentTranscriptPath(f.path, chatID+"/Anna"), "")
	if err != nil || totals.TotalTokens != 3390 || totals.ToolUses != 1 || !totals.Final {
		t.Errorf("ReadAgentTotals = %+v, %v", totals, err)
	}
	read, err := callmeter.ReadTranscript(f.path, "")
	if err != nil || len(read.Requests) != 7 || len(read.Marks.Compactions) != 1 || read.Requests[4].PromptID != chatID+":00000016" {
		t.Errorf("ReadTranscript = %d requests, %+v, %v", len(read.Requests), read.Marks, err)
	}
	notices, err := callmeter.ReadTaskNotices(f.path)
	if err != nil || len(notices[chatID+"/Anna"]) != 1 {
		t.Errorf("ReadTaskNotices = %v, %v", notices, err)
	}
}

// A report settles the chats that went quiet from their transcripts: one this
// package read has nothing left to settle.
func TestRecoveryFindsNothingToDo(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	whole := dump(t, h.store)
	if _, err := openStore(t, h.store).RecoverQuiet(context.Background(), time.Now().Add(48*time.Hour), callmeter.QuietAfter); err != nil {
		t.Fatal(err)
	}
	facts, faults, _ := strings.Cut(dump(t, h.store), "\nfaults: ")
	fault, rest, _ := strings.Cut(faults, "\n")
	sameDump(t, "after a recovery", facts+"\n"+rest, whole)
	if !strings.Contains(fault, callmeter.UnfilledTurnEnd) { // the chat died in the middle of its last turn
		t.Errorf("the fault of a recovery = %s", fault)
	}
}

// `omp --no-session` keeps no file: the extension passes on all the entries so
// far each time, and they are recorded as those of a file, once each.
func TestAChatWithNoFileIsRecordedFromItsEntries(t *testing.T) {
	h := newHome(t)
	f := busyChat(h)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	passed := func(until int64) *strings.Reader {
		var b strings.Builder
		for i, f := range h.files {
			name := "null"
			if i > 0 {
				name = `"` + strings.TrimSuffix(filepath.Base(f.path), ".jsonl") + `"`
			}
			for n, line := range f.lines {
				if n > 0 && lineTime(t, f, n) <= until && lineTime(t, f, 2) <= until { // the title slot is the file's
					b.WriteString(`{"type":"entry","file":` + name + `,"entry":` + line + "}\n")
				}
			}
		}
		return strings.NewReader(b.String())
	}
	held := filepath.Join(h.user, "held")
	for _, after := range []int64{100, 2100, 4350, 8000, 60_000, 60_000} {
		h.ingest(held, Request{Home: h.dir, Events: passed(epoch + after)})
	}
	for _, same := range []string{
		"SELECT tool_use_id, agent_id, request_id, prompt_id, tool, input, duration_ms, failed, error, bytes_real, bytes_delivered, commit_sha, lines_added FROM calls ORDER BY 1",
		"SELECT request_id, agent_id, prompt_id, ts, model, context_tokens, output_tokens, cost_usd_micros, account_uuid, calls, pending, source FROM requests ORDER BY 1",
		"SELECT event, ts, agent_id, prompt_id, reason, source, prompt_bytes, origin FROM events ORDER BY ts, event",
		"SELECT agent_id, agent_type, parent_tool_use_id, started, stopped, total_tokens, tool_uses, verdict FROM agents ORDER BY 1",
		"SELECT cost_usd, api_ms, tool_ms FROM session_costs",
	} {
		want(t, same, query(t, held, same), query(t, h.store, same)...)
	}
	want(t, "the chat", query(t, held, "SELECT engine, transcript_path, end_reason, (SELECT COUNT(*) FROM faults) FROM sessions"), "omp|-|sighup|0")
}

// A cell's commit counts once whether the cell printed git's summary, gave it
// as its last expression (Python's repr) or left it unsaid.
func TestACellsCommitIsFoundHoweverItWasShown(t *testing.T) {
	h := newHome(t)
	f := h.main(chatID, epoch, nil)
	f.user(1000, "go", nil)
	ran := func(output string) m {
		return m{"language": "python", "cells": []m{{"statusEvents": []m{{"op": "run", "cmd": "git add -A && git commit -m change", "code": 0, "output": output}}}}}
	}
	cell := `sh("git add -A && git commit -m change")`
	for _, c := range []struct {
		id, code, text string
		details        m
	}{
		{"toolu_1repr", cell, `'[main aaa1111] change\n 2 files changed'`, ran("[main aaa1111] change\n 2 files changed")},
		{"toolu_2silent", "sh(command)", "done", ran("[main bbb2222] change")},
		{"toolu_3helper", `await d.commit("change")`, `"[main ccc3333] it's\n 1 file changed"`, m{}},
		{"toolu_4none", cell, "'nothing to commit'", ran("nothing to commit")},
	} {
		f.reply(500, "toolUse", "msg_"+c.id, nil, call{c.id, "eval", m{"language": "py", "code": c.code}})
		f.result(100, c.id, "eval", c.text, c.details, false)
	}
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	want(t, "commits", query(t, h.store, "SELECT tool_use_id, commit_branch, commit_sha FROM calls ORDER BY 1"),
		"toolu_1repr|main|aaa1111", "toolu_2silent|main|bbb2222", "toolu_3helper|main|ccc3333", "toolu_4none|-|-")
	want(t, "further commits", query(t, h.store, "SELECT * FROM call_commits"))
}
