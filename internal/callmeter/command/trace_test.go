package command

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// TestTraceAndRecordingShowOneChatsPath: a chat with a sub-agent, one refused
// call and one lost event. trace prints the three in time order, then the log's
// row, and never a command's text; report recording counts the runs and lists
// the lost one with its ids.
func TestTraceAndRecordingShowOneChatsPath(t *testing.T) {
	const planted = "cat /secret/planted-command"
	fixture := newLab(t)
	// 1790000000000 is 2026-09-21 14:13:20 UTC.
	fixture.exec(t,
		`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('chat-1', 1790000000000, 1790000004000)`,
		`INSERT INTO agents (agent_id, session_id, agent_type, started) VALUES ('agent-1', 'chat-1', 'Explore', 1790000001000)`,
		`INSERT INTO calls (tool_use_id, session_id, agent_id, ts, tool, input, failed, error) VALUES
			('toolu_no', 'chat-1', 'agent-1', 1790000002000, 'Bash', '{"command":"`+planted+`"}', 1, '`+callmeter.OutcomeRefused+`')`,
		`INSERT INTO faults (ts, session_id, tool_use_id, stage, error, op, outcome, cause, agent_id) VALUES
			(1790000003000, 'chat-1', 'toolu_lost', 'store', '`+planted+`', 'hook.PostToolUse', 'failed', 'store-busy', 'agent-1')`,
		`INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts) VALUES
			(0, 'hook.PostToolUse', 'done', 'stored', 4, 0, 0, 0, 1000, 1790000003000),
			(0, 'hook.PostToolUse', 'failed', 'store-busy', 1, 0, 0, 0, 1000, 1790000003000)`,
	)
	pluginlog.Open("", fixture.getenv, io.Discard).Bind("chat-1").Record(pluginlog.Row{
		Level: "error", Event: "hook-lost", Msg: planted, Where: "x.go#X",
		Detail: pluginlog.Fields{pluginlog.FieldCall: "toolu_lost", pluginlog.FieldCause: "store-busy"},
	})

	trace := func(args ...string) (int, []string, string) {
		var out, errs strings.Builder
		code := Trace(append([]string{"trace"}, args...), &out, &errs, fixture.getenv)
		if strings.Contains(out.String()+errs.String(), "planted") {
			t.Errorf("trace %q printed a command's text:\n%s%s", args, out.String(), errs.String())
		}
		return code, strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"), errs.String()
	}
	for _, id := range []string{"chat-1", "chat"} {
		code, lines, stderr := trace(id)
		var got []string
		for _, line := range lines {
			if cells := strings.Fields(line); len(cells) > 3 && strings.Contains(cells[1], ":") {
				got = append(got, strings.Join(cells[2:], " "))
			}
		}
		want := []string{
			"row chat-first-seen - chat-1 chat",
			"row agent-start agent-1 agent-1 agent type=Explore",
			"row call agent-1 toolu_no tool=Bash failed (refused by Claude Code)",
			"fault fault agent-1 toolu_lost stage=store op=hook.PostToolUse outcome=failed cause=store-busy",
			"row chat-last-seen - chat-1 chat",
			"log hook-lost - toolu_lost error cause=store-busy",
		}
		if code != 0 || lines[0] != "callmeter trace · chat chat-1" || !slices.Equal(got, want) {
			t.Errorf("trace %s = %d %q\n%s\nwant\n%s\nstderr: %s", id, code, lines[0], strings.Join(got, "\n"), strings.Join(want, "\n"), stderr)
		}
	}
	for _, tc := range []struct {
		id, stderr string
	}{
		{"nothing", "callmeter trace: no chat, agent, call or request has the id nothing"},
		{"toolu_", "callmeter trace: toolu_ starts more than one id: call toolu_no, call toolu_lost"},
	} {
		code, lines, stderr := trace(tc.id)
		first, _, _ := strings.Cut(stderr, "\n")
		if code != 1 || !slices.Equal(lines, []string{""}) || first != tc.stderr {
			t.Errorf("trace %s = %d %q %q, want 1 and %q", tc.id, code, lines, first, tc.stderr)
		}
	}
	if code, _, _ := trace(); code != 2 {
		t.Errorf("trace with no id = %d, want 2", code)
	}
	code, lines, _ := trace("agent-1", "--json")
	var table struct{ Rows [][]string }
	if err := json.Unmarshal([]byte(strings.Join(lines, "\n")), &table); err != nil || code != 0 || len(table.Rows) != 3 {
		t.Errorf("trace agent-1 --json = %d, %v, %q; want its start, call and fault", code, err, table.Rows)
	}

	code, stdout, stderr := fixture.run("report", "recording", "--since", "2026-09-01", "--op", "hook.PostToolUse", "--json")
	if err := json.Unmarshal([]byte(stdout), &table); err != nil {
		t.Fatalf("report recording: %v\n%s%s", err, stdout, stderr)
	}
	want := [][]string{
		{"runs", "hook.PostToolUse", "done", "stored", "4", "2026-09-21 14:13:23", "", "", ""},
		{"runs", "hook.PostToolUse", "failed", "store-busy", "1", "2026-09-21 14:13:23", "", "", ""},
		{"run", "hook.PostToolUse", "failed", "store-busy", "1", "2026-09-21 14:13:23", "chat-1", "agent-1", "toolu_lost"},
	}
	if code != 0 || !slices.EqualFunc(table.Rows, want, slices.Equal) {
		t.Errorf("report recording = %d %q\nwant %q\nstderr: %s", code, table.Rows, want, stderr)
	}
}
