package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/omp"
)

// omp takes over a Claude Code chat with its request and call ids: what Claude
// Code's hooks stored stays theirs, whether the file marks the import or not.
func TestAnImportedClaudeChatLeavesClaudesRowsAlone(t *testing.T) {
	for _, marked := range []bool{true, false} {
		h := newHome(t)
		store := openStore(t, h.store)
		ctx := context.Background()
		p := func(s string) *string { return callmeter.Ptr(s) }
		n := func(v int64) *int64 { return &v }
		for _, err := range []error{
			store.UpsertCall(ctx, callmeter.Call{ToolUseID: "toolu_c", SessionID: p("claude"), RequestID: p("msg_c"), TS: n(epoch - 5000), Tool: p("Bash"),
				Input: callmeter.Ptr(callmeter.Sanitized(`{"command":"make"}`)), Cwd: p("/claude"), DurationMS: n(7), BytesReal: n(3), BytesDelivered: n(3), Failed: callmeter.Ptr(false)}, callmeter.Overwrite),
			store.UpsertRequest(ctx, callmeter.Request{RequestID: "msg_c", SessionID: p("claude"), TS: n(epoch - 5500), Model: p("claude-opus-5-6"), InputTokens: n(1),
				OutputTokens: n(5), Calls: n(1), Pending: callmeter.Ptr(false), AccountUUID: p("claudes-own")}, callmeter.Overwrite),
			store.ReplaceCommandParts(ctx, "toolu_c", []callmeter.CommandPart{{Lang: "sh", Program: "make", ParseStatus: "ok", Parser: 9}}),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		rows := func() string {
			return strings.Join(append(append(query(t, h.store, "SELECT * FROM calls WHERE tool_use_id = 'toolu_c'"),
				query(t, h.store, "SELECT * FROM requests WHERE request_id = 'msg_c'")...), query(t, h.store, "SELECT * FROM command_parts WHERE tool_use_id = 'toolu_c'")...), "\n")
		}
		before := rows()

		f := h.main(chatID, epoch, nil)
		f.at = epoch - 10_000
		f.user(1000, "from claude", nil)
		f.reply(3500, "toolUse", "msg_c", nil, call{"toolu_c", "bash", m{"command": "git commit -m x; go test ./..."}})
		f.add(1, "credential_pin", m{"provider": "anthropic", "hash": pin()})
		f.result(900, "toolu_c", "bash", "[main abc1234] x", m{"changes": []m{{"tool": "write", "inner": m{"resolvedPath": "/x"}}}}, false)
		f.reply(500, "stop", "msg_c2", nil)
		if marked {
			f.at = epoch
			f.custom(0, "foreign_session_import", m{"source": "claude", "sourceId": "claude"})
		}
		f.at = epoch
		f.user(1000, "on in omp", nil)
		f.reply(500, "stop", "msg_o", nil)
		h.write()
		h.ingest(h.store, Request{File: f.path, Home: h.dir})
		if after := rows(); after != before {
			t.Errorf("marked %v: Claude Code's rows changed\n was %s\n is  %s", marked, before, after)
		}
		if marked {
			want(t, "what the omp chat owns", query(t, h.store, "SELECT request_id FROM requests WHERE session_id = ?", chatID), "msg_o")
			want(t, "its prompts", query(t, h.store, "SELECT COUNT(*) FROM events WHERE event = 'UserPromptSubmit'"), "1")
			requests, err := omp.Requests(h.dir, f.path)
			if err != nil || len(requests) != 1 || requests[0].ID != "msg_o" {
				t.Errorf("read without a store: %+v, %v", requests, err)
			}
			if found, err := callmeter.FindRequests(f.path, []string{"toolu_c"}); err != nil || len(found) != 0 {
				t.Errorf("the transcript reader finds the imported call: %+v, %v", found, err)
			}
		}
	}
}

// An ingest cut off after a checkpoint is gone on with by the next --all,
// though the file never changes again.
func TestAnUnfinishedReadingIsTakenUpAgain(t *testing.T) {
	h := newHome(t)
	f := h.main(chatID, epoch, nil)
	for i := range keepEvery {
		f.user(10, "again", nil)
		f.reply(10, "stop", fmt.Sprintf("msg_%d", i), nil)
	}
	h.write()
	ctx, cut := context.WithCancel(context.Background())
	defer cut()
	kept = cut
	defer func() { kept = nil }()
	_, err := Run(ctx, Request{File: f.path, Home: h.dir, Getenv: h.getenv(h.store)})
	kept = nil
	if err == nil {
		t.Fatal("the reading was not cut off")
	}
	h.ingest(h.store, Request{All: true})
	want(t, "requests", query(t, h.store, "SELECT COUNT(*) FROM requests"), fmt.Sprint(keepEvery))
	if summary := h.ingest(h.store, Request{All: true}); summary.Unchanged != 1 {
		t.Errorf("a finished chat is read again: %+v", summary)
	}
}

// An API key beside a login: its answers, their side calls and its limits are
// the subscription's in no reading.
func TestAnAPIKeysRequestsAreNoSubscriptions(t *testing.T) {
	h := newHome(t)
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO auth_credentials VALUES (2, 'anthropic', 'api_key', 'ciphertext', NULL)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	f := h.main(chatID, epoch, nil)
	side := func(purpose string) {
		f.add(10, "model_usage", m{"purpose": purpose, "provider": "anthropic", "model": "claude-haiku-5-5", "stopReason": "stop",
			"usage": m{"input": 1, "output": 1, "cost": m{"total": 0.1}}})
	}
	f.user(1000, "one", nil)
	f.reply(500, "stop", "msg_1key", m{"credentialId": 2})
	side("recap")
	f.reply(500, "stop", "msg_2login", nil)
	f.add(1, "credential_pin", m{"provider": "anthropic", "hash": pin()})
	f.reply(500, "stop", "msg_3key", m{"credentialId": 2})
	f.reply(500, "stop", "msg_4env", m{"credentialId": nil})
	f.reply(500, "stop", "msg_5login", nil)
	side("title")
	h.write()
	limits := `{"type":"limits","session":"` + chatID + `","at":` + fmt.Sprint(epoch+100) + `,"provider":"anthropic","credential":2,"headers":{"anthropic-ratelimit-unified-5h-utilization":"0.25","anthropic-ratelimit-unified-5h-reset":"1790010000"}}` + "\n"
	h.ingest(h.store, Request{File: f.path, Home: h.dir, Events: strings.NewReader(limits)})
	paid := []string{"msg_1key|-", chatID + ":00000003|-", "msg_2login|" + account, "msg_3key|-", "msg_4env|-", "msg_5login|" + account, chatID + ":00000009|" + account}
	want(t, "accounts", query(t, h.store, "SELECT request_id, account_uuid FROM requests ORDER BY ts"), paid...)
	want(t, "readings of the key", query(t, h.store, "SELECT COUNT(*) FROM meter_readings WHERE session_id IS NOT NULL"), "0")

	// callmeter backfill gives a Claude Code request the one account of its
	// folder, and leaves these as they are.
	if _, err := (&callmeter.Backfiller{Store: openStore(t, h.store)}).Accounts(context.Background()); err != nil {
		t.Fatal(err)
	}
	want(t, "accounts after a backfill", query(t, h.store, "SELECT request_id, account_uuid FROM requests ORDER BY ts"), paid...)
}

// omp takes a failed answer out of the chat and writes its usage again as a
// side call: read before or after, it is charged once.
func TestADiscardedAnswerIsChargedOnce(t *testing.T) {
	for _, last := range []bool{true, false} { // the answer was the last entry read, or not
		h := newHome(t)
		f := h.main(chatID, epoch, nil)
		f.user(1000, "one", nil)
		usage := m{"input": 10, "output": 7, "cacheRead": 0, "cacheWrite": 0, "cost": m{"total": 0.5}}
		f.reply(500, "error", "msg_gone", m{"usage": usage})
		gone, at := len(f.lines)-1, f.at
		if !last {
			f.add(5, "model_change", m{"model": "anthropic/claude-opus-5-6"})
		}
		h.write()
		h.ingest(h.store, Request{File: f.path, Home: h.dir})
		want(t, "before", query(t, h.store, "SELECT request_id FROM requests"), "msg_gone")

		f.lines = append(f.lines[:gone:gone], f.lines[gone+1:]...)
		now := f.at
		f.at = at
		f.add(0, "model_usage", m{"purpose": "discarded-turn", "provider": "anthropic", "model": "claude-opus-5-6", "stopReason": "error", "usage": usage})
		f.at = now
		f.add(10, "branch_summary", m{"summary": "", "details": m{"discardedEntryId": "00000002"}})
		f.reply(500, "stop", "msg_2", nil)
		h.write()
		h.ingest(h.store, Request{File: f.path, Home: h.dir})
		fresh := filepath.Join(h.user, "fresh")
		h.ingest(fresh, Request{File: f.path, Home: h.dir})
		const all = "SELECT request_id, source, cost_usd_micros FROM requests ORDER BY ts, 1"
		want(t, "requests", query(t, h.store, all), query(t, fresh, all)...)
		if got := query(t, h.store, "SELECT SUM(cost_usd_micros) FROM requests"); got[0] != "501440" {
			t.Errorf("charged %v", got)
		}
	}
}

// A fork that omp marks: what stands up to the mark is the parent's, though it
// shares the header's millisecond, and the account pinned in it pays on.
func TestAForksMarkAndItsInheritedPinHold(t *testing.T) {
	h := newHome(t)
	const other = "99999999-2222-4333-8444-555555555555"
	db, err := sql.Open("sqlite", filepath.Join(h.dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO usage_history VALUES (2, 1789990000000, 'anthropic', 'oauth|account:` + other + `|email:b@example.com|org:org-2', 'b@example.com', '` + other + `', 'anthropic:7d', 'x', 'x', 0.5, 'ok', 1790500000000)`,
		`INSERT INTO auth_credentials VALUES (2, 'anthropic', 'oauth', 'ciphertext', 'email:b@example.com|org:org-2')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	f := h.main(chatID, epoch, m{"parentSession": "parent", "forkTrigger": "fork", "inheritedThroughEntryId": "00000003"})
	f.at = epoch - 1000
	f.add(1, "credential_pin", m{"provider": "anthropic", "hash": pin()})
	f.at = epoch
	f.add(0, "model_usage", m{"purpose": "recap", "provider": "anthropic", "model": "claude-haiku-5-5", "stopReason": "stop", "usage": m{"input": 1, "output": 1, "cost": m{"total": 0.1}}})
	f.reply(0, "stop", "msg_parent", nil)
	f.user(1000, "on", nil)
	f.reply(500, "stop", "msg_own", m{"credentialId": 2}) // the same row number in another home
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	want(t, "requests", query(t, h.store, "SELECT request_id, account_uuid FROM requests"), "msg_own|"+account)
	requests, err := omp.Requests(h.dir, f.path)
	if err != nil || len(requests) != 1 || requests[0].ID != "msg_own" || requests[0].Account != account {
		t.Errorf("read without a store: %+v, %v", requests, err)
	}
}

// A job's time counts once: what its call took until it went to the background
// is part of it, whether the two are read at once or apart.
func TestABackgroundJobsTimeCountsOnce(t *testing.T) {
	h := newHome(t)
	f := h.main(chatID, epoch, nil)
	f.user(1000, "one", nil)
	f.reply(500, "toolUse", "msg_1", nil, call{"toolu_job", "bash", m{"command": "make"}})
	f.result(2000, "toolu_job", "bash", "running", m{"async": m{"state": "running", "jobId": "j1", "type": "bash"}}, false)
	f.reply(500, "stop", "msg_2", nil)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	f.custom(5000, "job_result", m{"toolCallId": "toolu_job", "toolName": "bash", "result": m{"content": []m{{"type": "text", "text": "ok"}},
		"details": m{"async": m{"state": "completed", "jobId": "j1", "type": "bash"}}}})
	f.reply(500, "stop", "msg_3", nil)
	h.write()
	h.ingest(h.store, Request{File: f.path, Home: h.dir})
	want(t, "tool time", query(t, h.store, "SELECT c.tool_ms, (SELECT duration_ms FROM calls) FROM session_costs c"), "7500|7500")
}

// A long chat is read in windows: what is held of a file does not grow with it.
func TestAFileIsReadInWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.jsonl")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	line := func(i, size int) {
		fmt.Fprintf(file, `{"type":"message","id":"%08x","timestamp":"2026-10-01T10:00:00.000Z","message":{"role":"user","content":"%s"}}`+"\n", i, strings.Repeat("x", size))
	}
	const lines = 3000
	for i := range lines {
		line(i, 10_000)
	}
	line(lines, 5<<20) // held whole, and let go
	const after = 600
	for i := range after {
		line(lines+1+i, 10_000)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	s := &source{id: "a", path: path}
	defer s.close()
	if err := s.open(callmeter.OmpFile{}, 0); err != nil {
		t.Fatal(err)
	}
	read, most := 0, 0
	for {
		if err := s.advance(); err != nil {
			t.Fatal(err)
		}
		if s.next == nil {
			break
		}
		if read++; read <= lines || read == lines+1+after {
			most = max(most, cap(s.window))
		}
	}
	if read != lines+1+after || most > 4*windowBytes {
		t.Errorf("%d entries read, up to %d bytes held", read, most)
	}
	raw, err := s.lineAt(0)
	if err != nil || !strings.Contains(string(raw), `"00000000"`) {
		t.Errorf("the first line again: %.80s, %v", raw, err)
	}
	if end, err := s.find(s.content, fmt.Sprintf("%08x", lines)); err != nil || end <= 5<<20 {
		t.Errorf("find = %d, %v", end, err)
	}
}
