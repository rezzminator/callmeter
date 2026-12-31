package report

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

const acctGPT = "cccc3333-0000-0000-0000-000000000000"

// ompSession stores an omp chat's row.
func ompSession(t *testing.T, store *callmeter.Store, session, home string) {
	t.Helper()
	exec(t, store, "INSERT INTO sessions (session_id, engine, seat_dir, first_ts, last_ts) VALUES (?, 'omp', ?, ?2 IS NOT NULL, ?)",
		session, home, ms(time.Hour))
}

// TestWeeklyLimitCountsOneAccountOverBothPrograms: an account used in Claude
// Code and in omp is one, its spend the sum, also through an export; a ChatGPT
// account is a block of its own; a gateway's GPT request, and a Claude one sent
// through another provider, are nobody's, whatever account their chat uses, and
// a note says so.
func TestWeeklyLimitCountsOneAccountOverBothPrograms(t *testing.T) {
	store := openStore(t)
	ompSession(t, store, "o1", "/u/.omp/agent")
	ompSession(t, store, "o2", "/u/.omp/profiles/2/agent")
	for _, r := range []struct {
		id, session, seat, model string
		account                  any
		usd                      int
	}{
		{"claude code", "s1", "/u/seat-one", "claude-opus-5-5", acctA, 100},
		{"gateway", "s1", "/u/seat-one", "gpt-6-sol", acctA, 1000},
		{"omp", "o1", "/u/.omp/agent", "claude-opus-5-5", acctA, 200},
		{"omp, the other profile", "o2", "/u/.omp/profiles/2/agent", "claude-opus-5-5", acctA, 50},
		{"omp, another provider", "o1", "/u/.omp/agent", "claude-opus-5-5", nil, 700},
		{"omp on Bedrock", "o1", "/u/.omp/agent", "us.anthropic.claude-opus-5-5", nil, 800},
		{"msg_bdrk_1", "s1", "/u/seat-one", "claude-opus-5-5", acctA, 900},
		{"omp on ChatGPT", "o1", "/u/.omp/agent", "gpt-6.1-sol", acctGPT, 30},
		{"omp on an OpenAI API key", "o1", "/u/.omp/agent", "gpt-6.1-sol", nil, 10},
		{"omp elsewhere", "o1", "/u/.omp/agent", "gemini-9", nil, 5000},
	} {
		exec(t, store, `INSERT INTO requests (request_id, session_id, seat_dir, ts, model, cost_usd_micros, account_uuid)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, r.id, r.session, r.seat, ms(2*time.Hour), r.model, r.usd*1_000_000, r.account)
	}
	exec(t, store, "INSERT INTO requests (request_id, ts, model, cost_usd_micros, account_uuid) VALUES ('long ago', ?, 'claude-opus-5-5', 0, ?)",
		weekOf(1).UnixMilli(), acctA)
	for i, r := range []struct {
		seat, account string
		tier          any
		pct           float64
	}{{"/u/seat-one", acctA, "default_claude_max_20x", 20}, {"/u/.omp/agent", acctA, nil, 21}, {"/u/.omp/agent", acctGPT, "chatgpt", 20}} {
		exec(t, store, `INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid, seat_dir, rate_limit_tier)
			VALUES (?, ?, 'seven_day', ?, ?, ?, ?, ?)`, i, ms(time.Hour)+int64(i), r.pct, reset.UnixMilli(), r.account, r.seat, r.tier)
	}
	for i, account := range []any{nil, acctA} { // omp chats no ingest read
		exec(t, store, `INSERT INTO unhooked_requests (request_id, session_id, ts, model, account_uuid, engine, cost_usd_micros)
			VALUES (?, 'o3', ?, 'claude-opus-5-5', ?, 'omp', 25000000)`, fmt.Sprint("unread", i), ms(2*time.Hour), account)
	}
	usage, err := LoadUsage(context.Background(), store, "mac", weekOf(3))
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	if err := usage.Export(&wire); err != nil {
		t.Fatal(err)
	}
	exported, err := ReadExport(&wire)
	if err != nil {
		t.Fatal(err)
	}
	for name, u := range map[string]*Usage{"here": usage, "exported": exported} {
		table := weekly(t, &usageOf{*u})
		account, spent := "", []string{}
		for _, row := range table.Rows {
			if row[0] != "" {
				account = row[0]
			}
			if row[1] == "spent" || row[1] == "dollars" {
				spent = append(spent, account+": "+row[2])
			}
		}
		want := []string{"aaaa1111 (omp, seat-one): $375 so far, $25 of it in chats the hooks did not record",
			"ChatGPT cccc3333 (omp): OpenAI's API list prices: what the same use would cost there, never a bill of the subscription",
			"ChatGPT cccc3333 (omp): $30 so far"}
		if !slices.Equal(spent, want) {
			t.Errorf("%s: spent = %q, want %q", name, spent, want)
		}
		if !slices.ContainsFunc(table.Notes, func(note string) bool {
			return strings.Contains(note, "6 requests worth $7,435 went through another provider")
		}) {
			t.Errorf("%s: no note names what is left out: %q", name, table.Notes)
		}
	}
}

func TestMeterReadsAWindowsLengthAndModelFromItsName(t *testing.T) {
	for meter, want := range map[string]string{
		"five_hour": "5h0m0s ", "five_hour:spark": "5h0m0s spark", "seven_day": "168h0m0s ", "seven_day_fable": "168h0m0s fable",
		"weekly_scoped:fable": "168h0m0s fable", "30_day": "720h0m0s ", "1_hour": "1h0m0s ", "spend_cap": "0s ", "overage": "0s ",
	} {
		if got := fmt.Sprint(meterLength(meter), " ", meterModel(meter)); got != want {
			t.Errorf("%s = %q, want %q", meter, got, want)
		}
	}
}

// TestOmpCallsCountEveryFileAndPrice: each file of a call that changed several
// is a write of its own; omp's prices and side calls have their columns.
func TestOmpCallsCountEveryFileAndPrice(t *testing.T) {
	store := openStore(t)
	ompSession(t, store, "o1", "/u/.omp/agent")
	exec(t, store, `INSERT INTO calls (tool_use_id, session_id, ts, tool, file_path, file_bytes, file_bytes_before, lines_added, lines_removed)
		VALUES ('c1', 'o1', ?, 'Edit', '/w/a.go', 110, 100, 3, 1)`, ms(time.Hour))
	exec(t, store, `INSERT INTO call_files (tool_use_id, seq, ts, tool, file_path, file_bytes, file_bytes_before, lines_added, lines_removed)
		VALUES ('c1', 1, ?, 'Edit', '/w/b.go', 250, 200, 7, 2)`, ms(time.Hour))
	// A command's write that omp measured and the parser saw too is one write.
	exec(t, store, `INSERT INTO calls (tool_use_id, session_id, ts, tool, input, cwd) VALUES ('c2', 'o1', ?, 'Bash', '{"command":"echo x > c.go"}', '/w')`, ms(time.Hour))
	exec(t, store, `INSERT INTO command_parts (tool_use_id, seq, lang, program, files, parse_status) VALUES ('c2', 0, 'sh', 'echo', ?, 'ok')`,
		`["write\t\t1\t/w/c.go"]`)
	exec(t, store, `INSERT INTO call_files (tool_use_id, seq, ts, tool, file_path, file_bytes, file_bytes_before)
		VALUES ('c2', 0, ?, 'Write', '/w/c.go', 5, 0)`, ms(time.Hour))
	for _, r := range [][3]any{{"r1", "hook", 2_000_000}, {"r2", "ledger", 500_000}} {
		exec(t, store, `INSERT INTO requests (request_id, session_id, ts, model, source, cost_usd_micros, cost_source)
			VALUES (?, 'o1', ?, 'claude-opus-5-5', ?, ?, 'omp')`, r[0], ms(time.Hour), r[1], r[2])
	}
	ctx := context.Background()
	writes, err := Writes(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, writes, "/w/b.go|1|1|0|50|0", "/w/a.go|1|1|0|10|0", "/w/c.go|1|0|1|5|0")
	exec(t, store, `INSERT INTO calls (tool_use_id, session_id, ts, tool, commit_sha, commit_branch) VALUES ('c3', 'o1', ?, 'Eval', 'aaa1111', 'main')`, ms(time.Hour))
	exec(t, store, `INSERT INTO call_commits (tool_use_id, seq, ts, commit_sha, commit_branch) VALUES ('c3', 1, ?, 'bbb2222', 'main')`, ms(time.Hour))
	outcomes, err := Outcomes(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, outcomes, "commit|chat-o1|aaa1111|main|-|-|-|-|2026-09-23 11:00", "commit|chat-o1|bbb2222|main|-|-|-|-|2026-09-23 11:00",
		"edit|chat-o1|/w/a.go|-|3|1|-|-|2026-09-23 11:00", "edit|chat-o1|/w/b.go|-|7|2|-|-|2026-09-23 11:00")
	cost, err := Cost(ctx, store, Filter{CostView: "agent"}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, cost, "chat-o1|main|-|2|2.50|0.00|2.50|0.00|0.50")
}

// TestCostKeepsAnOmpForksOwnTotal: omp leaves a fork's inherited entries out of
// its total, so nothing is taken off it.
func TestCostKeepsAnOmpForksOwnTotal(t *testing.T) {
	store := openStore(t)
	seedCostChat(t, store, "f", "fork", 5*time.Hour, 5*time.Hour, time.Hour, 8)
	exec(t, store, "UPDATE sessions SET engine = 'omp'")
	exec(t, store, `UPDATE session_costs SET model_costs = '{"m":8}'`)
	table, err := Cost(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 1 || table.Rows[0][2] != "8.00" || table.Rows[0][10] != "m=8.00" {
		t.Errorf("rows = %q, want the fork's own 8.00 and m=8.00", table.Rows)
	}
}

// TestFableMeterCountsMythos: Anthropic meters both in one weekly window,
// whichever program spent it and whichever of the two the meter is named by.
func TestFableMeterCountsMythos(t *testing.T) {
	store := openStore(t)
	ompSession(t, store, "o1", "/u/.omp/agent")
	for i, r := range []struct {
		session, model string
		usd            int
	}{{"s1", "claude-mythos-5", 10}, {"o1", "claude-mythos-5-1", 20}, {"o1", "claude-fable-5", 30}, {"s1", "claude-opus-5-5", 400}, {"o1", "claude-sonnet-5", 500}} {
		exec(t, store, "INSERT INTO requests (request_id, session_id, ts, model, cost_usd_micros, account_uuid) VALUES (?, ?, ?, ?, ?, ?)",
			i, r.session, ms(2*time.Hour), r.model, r.usd*1_000_000, acctA)
	}
	for i, meter := range []string{"weekly_scoped:fable", "seven_day_fable", "weekly_scoped:mythos", "seven_day_opus"} {
		exec(t, store, `INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid) VALUES (?, ?, ?, 10, ?, ?)`,
			i, ms(time.Hour), meter, reset.UnixMilli(), acctA)
	}
	table, err := Meter(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, row := range table.Rows {
		got[row[2]] = row[7]
	}
	if want := map[string]string{"weekly_scoped:fable": "60.00", "seven_day_fable": "60.00", "weekly_scoped:mythos": "60.00", "seven_day_opus": "400.00"}; !maps.Equal(got, want) {
		t.Errorf("USD = %v, want %v", got, want)
	}
}

// TestEvalCommandsCountAsBash: the commands an Eval cell ran shape it as they
// would a Bash call, its own code never does, and a cell that ran several
// credits its bytes to no file.
func TestEvalCommandsCountAsBash(t *testing.T) {
	store := openStore(t)
	ompSession(t, store, "o1", "/u/.omp/agent")
	const cell = "python|python3|null|" // the code of a Python cell
	for i, c := range []struct {
		id, agent, tool string
		parts           []string // lang|program|args|files
	}{
		{"b1", "A", "Bash", []string{`sh|go|["test"]|[]`}},
		{"e1", "A", "Eval", []string{cell + "[]", `sh|cd|["/w"]|[]`, `sh|go|["test"]|[]`}},
		{"e2", "A", "Eval", []string{cell + "[]", `sh|cat|["/w/a"]|["read-whole\t\t1\t/w/a"]`}},
		{"e3", "A", "Eval", []string{cell + `["read-whole\t\t1\t/w/b"]`, `sh|cat|["/w/c"]|["read-whole\t\t1\t/w/c"]`, `sh|git|["log"]|[]`}},
		{"e4", "A", "Eval", []string{cell + `["read-whole\t\t1\t/w/d"]`}},
		{"e5", "A", "Eval", nil},
		{"e6", "A", "Eval", []string{`python|python3|["-c", "x"]|[]`}}, // a JavaScript cell that ran python3
		{"f1", "B", "Eval", []string{cell + "[]", `sh|go|["test"]|[]`}},
		{"f2", "B", "Eval", []string{cell + "[]", `sh|cat|["/w/a"]|["read-whole\t\t1\t/w/a"]`}},
	} {
		exec(t, store, `INSERT INTO calls (tool_use_id, session_id, agent_id, ts, tool, bytes_delivered, bytes_real) VALUES (?, 'o1', ?, ?, ?, 100, 100)`,
			c.id, c.agent, ms(time.Hour)+int64(i), c.tool)
		for seq, part := range c.parts {
			p := strings.SplitN(part, "|", 4)
			exec(t, store, `INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status) VALUES (?, ?, ?, ?, ?, ?, 'ok')`,
				c.id, seq, p[0], p[1], p[2], p[3])
		}
	}
	ctx := context.Background()
	commands, err := Commands(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, commands, "go test|3|300|100|100|0|0|0", "cat|2|200|100|100|0|0|0", "cat ; git log|1|100|100|100|0|0|0", "python3|1|100|100|100|0|0|0")
	sequences, err := Sequences(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, sequences, "Eval go → Eval cat new|2|2|400|200")
	files, err := Files(ctx, store, Filter{}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	bytes := map[string]string{}
	for _, row := range files.Rows {
		bytes[row[0]] = row[2]
	}
	if want := map[string]string{"/w/a": "200", "/w/b": UnknownSize, "/w/c": UnknownSize, "/w/d": "100"}; !maps.Equal(bytes, want) {
		t.Errorf("BASH BYTES = %v, want %v", bytes, want)
	}
	if got := growthCallLabel(evalTool, "", []storedPart{{}, {program: "git", args: []string{"log"}}}) + ", " + growthCallLabel(evalTool, "", []storedPart{{}}); got != "Eval git log, Eval" {
		t.Errorf("labels = %q", got)
	}
}

// TestCoverageListsOmpChatsNoIngestRead: an omp chat is known by the id its
// file name ends in, two homes of one sessions folder are one, a chat with no
// message ran no turn, and none is ever too old to be read.
func TestCoverageListsOmpChatsNoIngestRead(t *testing.T) {
	store := openStore(t)
	home := filepath.Join(t.TempDir(), ".omp", "agent")
	ompSession(t, store, "known", home)
	write := func(session string, lines ...string) {
		transcriptLines(t, home, "../sessions/-w", "2026-09-01T10-00-00-000Z_"+session+".jsonl", time.Hour,
			append([]string{`{"type":"title","v":1,"title":"t","updatedAt":"2026-09-23T10:00:00.000Z"}`,
				`{"type":"session","version":3,"id":"` + session + `","timestamp":"2026-09-01T10:00:00.000Z","cwd":"/w"}`}, lines...)...)
	}
	const turn = `{"type":"message","id":"1","timestamp":"2026-09-23T10:00:00.000Z","message":{"role":"user","content":"x"}}`
	write("known", turn)
	write("missed", turn)
	write("empty")
	table, folders, err := CoverageFolders(context.Background(), store, Filter{Since: testNow.Add(-24 * time.Hour), OmpHomes: []string{home}}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range table.Rows {
		got = append(got, strings.Join([]string{row[0], row[1], row[2], row[3], row[6]}, "|"))
	}
	slices.Sort(got)
	if want := []string{home + "|-w|empty|2026-09-01 10:00|no-turn", home + "|-w|missed|2026-09-01 10:00|not-read"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if !slices.Equal(folders, []string{"/w", "/w"}) {
		t.Errorf("folders = %q", folders)
	}
}
