package report

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

func TestCostListsSessionsByCostWithRetryAndModels(t *testing.T) {
	store := openStore(t)
	exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd, api_ms, api_no_retry_ms, tool_ms, wall_ms, model_costs)
		VALUES ('s1', ?, 1.234, 100000, 90000, 5500, 200000, '{"haiku":0.234,"opus":1.0}')`, ms(time.Hour))
	exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd, api_ms, wall_ms) VALUES ('s2', ?, 4.5, 1000, 3000)`,
		ms(2*time.Hour))
	exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd) VALUES ('s3', ?, 9)`, ms(10*24*time.Hour))
	exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd, model_costs) VALUES ('s4', ?, 0.5, 'not json')`, ms(3*time.Hour))
	table, err := Cost(context.Background(), store, Filter{Since: testNow.Add(-24 * time.Hour)}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	wantHeader(t, table, "CHAT", "REQUESTS USD", "CLAUDE CODE USD", "DIFF USD", "PRE-LEDGER USD", "SIDE USD", "API S", "RETRY S", "TOOL S", "WALL S", "MODELS")
	// No request row of either chat: its request sum, difference and pre-ledger spend are unknown, never zero.
	wantRows(t, table,
		"chat-s2|-|4.50|-|-|-|1.0|-|-|3.0|-",
		"chat-s1|-|1.23|-|-|-|100.0|10.0|5.5|200.0|opus=1.00 haiku=0.23",
		"chat-s4|-|0.50|-|-|-|-|-|-|-|?",
	)
	hasNote(t, table, "1 chats show MODELS ?: their stored per-model costs do not decode")
	hasNote(t, table, "6.23 USD in total over 3 sessions (Claude Code's own accounting)")
}

func hasNote(t *testing.T, table *Table, want string) {
	t.Helper()
	for _, note := range table.Notes {
		if note == want {
			return
		}
	}
	t.Errorf("notes = %q, want one equal to %q", table.Notes, want)
}

// seedPricedRequest writes a requests row with its price columns, which only
// the price pass and the ledger ingest set.
func seedPricedRequest(t *testing.T, store *callmeter.Store, id, session, agent string, at time.Duration, source string, micros any, costSource any, query any) {
	t.Helper()
	var agentID any
	if agent != "" {
		agentID = agent
	}
	exec(t, store, `INSERT INTO requests (request_id, session_id, agent_id, ts, model, input_tokens, output_tokens, cache_read_tokens,
		cache_creation_tokens, pending, source, cost_usd_micros, cost_source, query_source) VALUES (?, ?, ?, ?, 'claude-opus-5-5', 10, 20, 30, 40, 0, ?, ?, ?, ?)`,
		id, session, agentID, ms(at), source, micros, costSource, query)
}

// seedCostSession is chat s1: a main call and a sub-agent call priced by the
// ledger, a main call priced from the table, a side call, a side call whose
// ledger cost has not arrived, a side call of an unknown agent, and a call of
// a model the table does not list; Claude Code's own total is 1.00.
func seedCostSession(t *testing.T, store *callmeter.Store) {
	t.Helper()
	exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd) VALUES ('s1', ?, 1.0)`, ms(time.Hour))
	seedAgent(t, store, callmeter.Agent{AgentID: "a1", SessionID: callmeter.Ptr("s1"), AgentType: callmeter.Ptr("Explore")})
	seedPricedRequest(t, store, "m1", "s1", "", 5*time.Hour, "hook", 400000, "ledger", "repl_main_thread")
	seedPricedRequest(t, store, "x1", "s1", "a1", 4*time.Hour, "hook", 100000, "ledger", "agent:builtin:Explore")
	seedPricedRequest(t, store, "m2", "s1", "", 3*time.Hour, "hook", 200000, "table", nil)
	seedPricedRequest(t, store, "req_side1", "s1", "a1", 2*time.Hour, "ledger", 150000, "ledger", "web_search_tool")
	seedPricedRequest(t, store, "req_side2", "s1", "", time.Hour, "ledger", 3000, "table", "agent_summary")
	seedPricedRequest(t, store, "req_side3", "s1", "?", 50*time.Minute, "ledger", 7000, "ledger", "prompt_suggestion")
	seedPricedRequest(t, store, "m3", "s1", "", 40*time.Minute, "hook", nil, nil, nil)
}

func TestCostChatComparesTheRequestSumWithClaudeCodesTotal(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	ledger := &callmeter.LedgerSummary{Dir: "/ledger", Present: true, Files: 1, Rows: 6, Held: 2, Side: 3}
	table, err := Cost(context.Background(), store, Filter{Ledger: ledger}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	// Priced requests: 0.40 + 0.10 + 0.20 + 0.15 + 0.003 + 0.007 = 0.86; side: 0.15 + 0.003 + 0.007.
	wantRows(t, table, "chat-s1|0.86|1.00|+0.14|-|0.16|-|-|-|-|-")
	for _, want := range []string{
		"REQUESTS USD sums each request's cost: 'ledger' is Claude Code's own price from the cost ledger, 'omp' is omp's own, 'table' is callmeter's embedded price list at the row's tokens",
		"DIFF USD is Claude Code's total minus REQUESTS USD: spend Claude Code accounts for that no priced request row does; an omp chat's total is omp's own prices up to its last turn's end",
		"PRE-LEDGER USD is Claude Code's total minus the cost ledger's calls up to the exit that total was written at: spend the ledger never saw (before it began, in a launch without it, or calls it never received), that no agent owns; '-' when the chat has no ledger-priced call or no known exit",
		"SIDE USD is the part of REQUESTS USD from calls beside the conversation: the cost ledger's side calls, which no transcript records, and omp's titles, captions, predictions and the like",
		"1 request has no price (a model the table does not list): not in REQUESTS USD",
		"1 side call has no ledger price yet: priced from the table, its cache writes taken as 5-minute ones",
		"1 side call has an unknown agent (the ledger's log half arrived without its span)",
		"cost ledger /ledger: 6 calls in the window, 2 held by a transcript, 3 side calls",
	} {
		hasNote(t, table, want)
	}
}

func TestCostWithoutALedgerSaysSideCallsAreNotCounted(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	for _, tc := range []struct {
		name   string
		ledger *callmeter.LedgerSummary
		want   string
	}{
		{"not looked for", nil, "Claude Code's side calls are not counted: no cost ledger was read"},
		{"not set", &callmeter.LedgerSummary{}, "Claude Code's side calls are not counted: no cost ledger is set; CALLMETER_COST_LEDGER_DIR names its directory"},
		{"directory absent", &callmeter.LedgerSummary{Dir: "/ledger"}, "Claude Code's side calls are not counted: no cost ledger at /ledger"},
	} {
		table, err := Cost(context.Background(), store, Filter{Ledger: tc.ledger}, chatOf)
		if err != nil {
			t.Fatalf("%s: Cost: %v", tc.name, err)
		}
		hasNote(t, table, tc.want)
	}
}

func TestCostNamesEveryLedgerGap(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	table, err := Cost(context.Background(), store, Filter{Ledger: &callmeter.LedgerSummary{
		Dir: "/ledger", Present: true, Files: 2, Rows: 9, Faults: 3, Partial: 2, FilesSkipped: 1, Held: 4, HeldUnrecorded: 2, Side: 5, Unreadable: 1,
	}}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	for _, want := range []string{
		"3 ledger lines were skipped: not a JSON object, or missing a field the ledger contract requires",
		"2 ledger lines were kept with a field unknown: absent, of another JSON type, past its bound, or a ts that does not parse",
		"1 ledger file could not be read whole: its unread calls are not counted",
		"2 ledger calls are held by a transcript the store has not recorded yet: not counted until a hook or recovery writes them",
		"1 session's transcripts could not be read: its ledger calls the store did not know are counted as side calls",
	} {
		hasNote(t, table, want)
	}
	table, err = Cost(context.Background(), store, Filter{Ledger: &callmeter.LedgerSummary{Dir: "/ledger", Present: true, SchemaIncomplete: true}}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	hasNote(t, table, "Claude Code's side calls are not counted: this store has not gained the cost columns yet; the next hook or report adds them")
}

func TestCostAgentViewSumsEachAgentWithItsSideCalls(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	table, err := Cost(context.Background(), store, Filter{CostView: "agent"}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	wantHeader(t, table, "CHAT", "AGENT", "TYPE", "REQUESTS", "USD", "LEDGER USD", "OMP USD", "TABLE USD", "SIDE USD")
	wantRows(t, table,
		"chat-s1|main|-|4|0.60|0.40|0.00|0.20|0.00",
		"chat-s1|a1|Explore|2|0.25|0.25|0.00|0.00|0.15",
		"chat-s1|? (unknown)|-|1|0.01|0.01|0.00|0.00|0.01",
	)
}

func TestCostCallViewListsTheDearestCallsFirst(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	table, err := Cost(context.Background(), store, Filter{CostView: "call", Limit: 3}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	wantHeader(t, table, "CHAT", "TIME", "AGENT", "QUERY SOURCE", "MODEL", "IN", "CACHE READ", "CACHE WRITE", "OUT", "USD", "PRICE FROM", "SIDE CALL")
	wantRows(t, table,
		"chat-s1|2026-09-23 07:00|main|repl_main_thread|claude-opus-5-5|10|30|40|20|0.4000|ledger|-",
		"chat-s1|2026-09-23 09:00|main|-|claude-opus-5-5|10|30|40|20|0.2000|table|-",
		"chat-s1|2026-09-23 10:00|a1|web_search_tool|claude-opus-5-5|10|30|40|20|0.1500|ledger|yes",
	)
}

// A chat's pre-ledger spend is what Claude Code's own total holds beyond the
// cost ledger's calls up to the exit that total was written at (started +
// wall_ms of its cost-state, or the session's latest SessionEnd when that is
// later): a resume restores Claude Code's total, so the calls the ledger never
// saw stay in it. The clock's exit here is two hours before now; a call's age
// is how long before now it ran.
func TestCostChatNamesWhatCameBeforeTheLedger(t *testing.T) {
	const exit = 2 * time.Hour
	type call struct {
		age        time.Duration
		micros     int64
		source     string
		costSource string
	}
	ledgered := func(age time.Duration, micros int64) call { return call{age, micros, "hook", "ledger"} }
	cases := []struct {
		name  string
		cc    float64
		clock bool          // the cost-state carries startTime and totalDuration
		ended time.Duration // the age of the session's latest SessionEnd, none when 0
		calls []call
		want  string
	}{
		{"a session first seen by the ledger after its exit", 75.20, true, 0, []call{ledgered(time.Hour, 1_440_000)}, "75.20"},
		{"a healthy resume: the launch before was fully ledgered", 10.00, true, 0,
			[]call{ledgered(5*time.Hour, 4_000_000), ledgered(3*time.Hour, 6_000_000), ledgered(time.Hour, 2_000_000)}, "0.00"},
		{"a launch with a sink, then one without", 15.00, true, 0, []call{ledgered(3*time.Hour, 10_000_000), ledgered(time.Hour, 3_000_000)}, "5.00"},
		{"the last call's row trails the exit inside the grace", 2.00, true, 0, []call{ledgered(exit-1900*time.Millisecond, 2_000_000)}, "0.00"},
		{"a call at the grace's last millisecond is the exit's", 2.00, true, 0, []call{ledgered(exit-2*time.Second, 2_000_000)}, "0.00"},
		{"a call one millisecond past the grace is the next launch's", 2.00, true, 0, []call{ledgered(exit-2*time.Second-time.Millisecond, 2_000_000)}, "2.00"},
		{"a call beyond the grace belongs to the launch after the exit", 2.00, true, 0, []call{ledgered(exit-3*time.Second, 2_000_000)}, "2.00"},
		{"a ledger above Claude Code's total floors at zero", 5.00, true, 0, []call{ledgered(3*time.Hour, 9_000_000)}, "0.00"},
		{"a side call before the exit is ledger spend", 10.00, true, 0,
			[]call{ledgered(3*time.Hour, 4_000_000), {4 * time.Hour, 3_000_000, "ledger", "ledger"}}, "3.00"},
		{"a call priced from the table is no ledger spend", 10.00, true, 0,
			[]call{ledgered(3*time.Hour, 4_000_000), {4 * time.Hour, 6_000_000, "hook", "table"}}, "6.00"},
		{"no ledger-priced call: unknown, never zero", 5.00, true, 0, []call{{3 * time.Hour, 5_000_000, "hook", "table"}}, "-"},
		{"a resumed chat's clock lags its exit by the time between launches: the SessionEnd places it", 10.00, true, 30 * time.Minute,
			[]call{ledgered(3*time.Hour, 4_000_000), ledgered(time.Hour, 6_000_000)}, "0.00"},
		{"no clock fields, a SessionEnd: the exit is known", 5.00, false, 2 * time.Hour, []call{ledgered(3*time.Hour, 5_000_000)}, "0.00"},
		{"no clock fields: the exit is unknown", 5.00, false, 0, []call{ledgered(3*time.Hour, 5_000_000)}, "-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t)
			if tc.clock {
				exec(t, store, `INSERT INTO session_costs (session_id, ts, started, cost_usd, wall_ms) VALUES ('s1', ?, ?, ?, ?)`,
					ms(time.Hour), ms(10*time.Hour), tc.cc, (8 * time.Hour).Milliseconds())
			} else {
				exec(t, store, `INSERT INTO session_costs (session_id, ts, cost_usd) VALUES ('s1', ?, ?)`, ms(time.Hour), tc.cc)
			}
			if tc.ended != 0 {
				exec(t, store, `INSERT INTO events (event_id, event, ts, session_id, reason) VALUES ('end', 'SessionEnd', ?, 's1', 'other')`, ms(tc.ended))
			}
			for i, c := range tc.calls {
				seedPricedRequest(t, store, "r"+strings.Repeat("x", i), "s1", "", c.age, c.source, c.micros, c.costSource, "repl_main_thread")
			}
			table, err := Cost(context.Background(), store, Filter{Ledger: &callmeter.LedgerSummary{Dir: "/ledger", Present: true}}, chatOf)
			if err != nil {
				t.Fatalf("Cost: %v", err)
			}
			wantHeader(t, table, "CHAT", "REQUESTS USD", "CLAUDE CODE USD", "DIFF USD", "PRE-LEDGER USD", "SIDE USD", "API S", "RETRY S", "TOOL S", "WALL S", "MODELS")
			rows := rowsOf(table)
			if len(rows) != 1 {
				t.Fatalf("rows = %q, want one", rows)
			}
			if got := strings.Split(rows[0], "|")[4]; got != tc.want {
				t.Errorf("PRE-LEDGER USD = %q, want %q (row %q)", got, tc.want, rows[0])
			}
		})
	}
}

func TestCostAgentViewSaysWhereTheSpendBeforeTheLedgerIs(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	table, err := Cost(context.Background(), store, Filter{CostView: "agent"}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	hasNote(t, table, "the spend before the ledger belongs to no agent: the chat view's PRE-LEDGER USD names it")
}

// GPT requests are priced from the embedded list, which is a list-equivalent:
// the GPT route runs on a ChatGPT subscription, so there is no per-token bill.
// Every cost view says so beside the sum, with the GPT part of it.
func TestCostLabelsTheGPTSubtotalListEquivalent(t *testing.T) {
	store := openStore(t)
	seedCostSession(t, store)
	for i, tc := range []struct {
		id     string
		micros int64
	}{{"g1", 2_500_000}, {"g2", 500_000}} {
		exec(t, store, `INSERT INTO requests (request_id, session_id, ts, model, input_tokens, output_tokens, cache_read_tokens,
			cache_creation_tokens, pending, source, cost_usd_micros, cost_source) VALUES (?, 's1', ?, 'gpt-6-sol', 10, 20, 30, 0, 0, 'hook', ?, 'table')`,
			tc.id, ms(time.Duration(6+i)*time.Hour), tc.micros)
	}
	// A GPT request stored before the list named GPT keeps its NULL (forward
	// only): it is in no total, so it is no part of the list-equivalent one.
	exec(t, store, `INSERT INTO requests (request_id, session_id, ts, model, input_tokens, output_tokens, pending, source)
		VALUES ('g0', 's1', ?, 'gpt-6-sol', 10, 20, 0, 'hook')`, ms(5*time.Hour))
	const want = "2 GPT requests, 3.00 USD of the total, are list-equivalent: the GPT route runs on a ChatGPT subscription, so there is no per-token bill for them"
	for _, view := range CostViews {
		table, err := Cost(context.Background(), store, Filter{CostView: view}, chatOf)
		if err != nil {
			t.Fatalf("%s: Cost: %v", view, err)
		}
		hasNote(t, table, want)
	}
	// No GPT request in the window: no such note.
	clean := openStore(t)
	seedCostSession(t, clean)
	table, err := Cost(context.Background(), clean, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	for _, note := range table.Notes {
		if strings.Contains(note, "list-equivalent") {
			t.Errorf("note %q appears with no GPT request", note)
		}
	}
}

// seedCostChat stores one chat's Claude Code total and its sessions row.
func seedCostChat(t *testing.T, store *callmeter.Store, session, startSource string, started, first, written time.Duration, usd float64) {
	t.Helper()
	exec(t, store, `INSERT INTO sessions (session_id, first_ts, last_ts, start_source) VALUES (?, ?, ?, ?)`,
		session, ms(first), ms(written), startSource)
	exec(t, store, `INSERT INTO session_costs (session_id, ts, started, cost_usd) VALUES (?, ?, ?, ?)`,
		session, ms(written), ms(started), usd)
}

func TestCostTakesAForkedChatsParentOutOfItsTotal(t *testing.T) {
	store := openStore(t)
	// p stopped spending before f forked from it; q went on after g forked.
	seedCostChat(t, store, "p", "startup", 10*time.Hour, 10*time.Hour, 6*time.Hour, 5)
	seedPricedRequest(t, store, "rp", "p", "", 7*time.Hour, "hook", 1000000, "table", nil)
	seedCostChat(t, store, "f", "fork", 10*time.Hour, 5*time.Hour, time.Hour, 8)
	seedCostChat(t, store, "q", "startup", 20*time.Hour, 20*time.Hour, 2*time.Hour, 783)
	seedPricedRequest(t, store, "rq", "q", "", 3*time.Hour, "hook", 1000000, "table", nil)
	seedCostChat(t, store, "g", "fork", 20*time.Hour, 5*time.Hour, 4*time.Hour, 787)
	// The harness's per-model costs of a fork hold its parent's spend too.
	for chat, models := range map[string]string{"p": `{"m":5}`, "f": `{"m":7,"n":1}`, "g": `{"m":787}`} {
		exec(t, store, `UPDATE session_costs SET model_costs = ? WHERE session_id = ?`, models, chat)
	}
	table, err := Cost(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Cost: %v", err)
	}
	got := map[string]string{}
	for _, row := range table.Rows {
		got[row[0]] = row[2]
	}
	for chat, want := range map[string]string{"chat-p": "5.00", "chat-f": "3.00", "chat-q": "783.00", "chat-g": "unknown (fork)"} {
		if got[chat] != want {
			t.Errorf("%s CLAUDE CODE USD = %q, want %q", chat, got[chat], want)
		}
	}
	models := map[string]string{}
	for _, row := range table.Rows {
		models[row[0]] = row[10]
	}
	for chat, want := range map[string]string{"chat-p": "m=5.00", "chat-f": "m=2.00 n=1.00", "chat-g": "-"} {
		if models[chat] != want {
			t.Errorf("%s MODELS = %q, want %q", chat, models[chat], want)
		}
	}
	hasNote(t, table, "791.00 USD in total over 3 sessions (Claude Code's own accounting)")
	hasNote(t, table, "forked chats: 1 shows CLAUDE CODE USD less its parent's total at the fork, 1 shows unknown (fork): the parent's total then is not known, so it is not in the total; MODELS is less the parent's too, or - where unknown")
	hasNote(t, table, "USD per chat (Claude Code's total): 0 attended -, 0 unattended -, 3 unknown (in neither average)")
}
