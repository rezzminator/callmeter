package report

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMeterPricesEachAccountWindowFromItsRequests(t *testing.T) {
	store := openStore(t)
	const account = "aaaa1111-2222-3333-4444-555566667777"
	week := testNow.Add(24 * time.Hour).UnixMilli() // the weekly meters reset in a day
	for _, r := range []struct {
		id, meter string
		account   any
		age       time.Duration
		pct       float64
		resets    int64
	}{
		{"r1", "seven_day", account, 48 * time.Hour, 20, week},
		{"r2", "seven_day", account, 24 * time.Hour, 40, week},
		{"r3", "seven_day", account, time.Hour, 50, week},
		{"r4", "seven_day_fable", account, 24 * time.Hour, 10, week},
		{"r5", "seven_day_fable", account, time.Hour, 30, week},
		{"r6", "five_hour", nil, time.Hour, 5, testNow.Add(2 * time.Hour).UnixMilli()},
	} {
		exec(t, store, `INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid,
			rate_limit_tier, seat_dir) VALUES (?, ?, ?, ?, ?, ?, 'default_claude_max_20x', '/seats/two')`,
			r.id, ms(r.age), r.meter, r.pct, r.resets, r.account)
	}
	for _, q := range []struct {
		id, model, account string
		age                time.Duration
		micros             any
		pending            int
	}{
		{"q1", "claude-opus-5-5", account, 5 * 24 * time.Hour, 10_000_000, 0},
		{"q2", "claude-opus-5-5", account, 36 * time.Hour, 20_000_000, 0},
		{"q3", "claude-fable-1", account, 12 * time.Hour, 25_000_000, 0},
		{"q4", "claude-opus-5-5", account, 6*24*time.Hour + time.Hour, 99_000_000, 0}, // before the window opened
		{"q5", "gpt-6-sol", account, 12 * time.Hour, 50_000_000, 0},                   // a ChatGPT seat's list-equivalent
		{"q6", "claude-opus-5-5", "bbbb", 12 * time.Hour, 7_000_000, 0},               // another account
		{"q7", "claude-opus-5-5", account, 12 * time.Hour, 3_000_000, 1},              // still pending
		{"q8", "claude-mystery", account, 12 * time.Hour, nil, 0},                     // unpriced
	} {
		exec(t, store, `INSERT INTO requests (request_id, session_id, ts, model, cost_usd_micros, account_uuid, pending)
			VALUES (?, 's1', ?, ?, ?, ?, ?)`, q.id, ms(q.age), q.model, q.micros, q.account, q.pending)
	}
	table, err := Meter(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Meter: %v", err)
	}
	wantHeader(t, table, "ACCOUNT", "TIER", "METER", "RESETS", "READINGS", "FIRST %", "LAST %", "USD", "USD PER 1%",
		"FULL USD", "SLOPE USD PER 1%")
	wantRows(t, table,
		"aaaa1111|default_claude_max_20x|seven_day|2026-09-24 12:00|3|20|50|55.00|1.10|110|1.50",
		"aaaa1111|default_claude_max_20x|seven_day_fable|2026-09-24 12:00|2|10|30|25.00|0.83|83|1.25",
		"/seats/two|default_claude_max_20x|five_hour|2026-09-23 14:00|1|5|5|-|-|-|-",
	)
	wantNotes := []string{
		"USD counts the requests of Claude Code and omp this store recorded under the account; use on claude.ai, on another host's store, " +
			"or in Claude Code's side calls fills a meter with no USD here, so USD PER 1% then reads low",
		"1 requests of a model the price list does not name are left out of USD",
	}
	if strings.Join(table.Notes, "\n") != strings.Join(wantNotes, "\n") {
		t.Errorf("notes = %q, want %q", table.Notes, wantNotes)
	}
	table, err = Meter(context.Background(), store, Filter{Since: testNow.Add(-2 * time.Hour)}, chatOf)
	if err != nil {
		t.Fatalf("Meter since: %v", err)
	}
	wantRows(t, table, // only the latest readings in the window: no slope to measure
		"aaaa1111|default_claude_max_20x|seven_day|2026-09-24 12:00|1|50|50|55.00|1.10|110|-",
		"aaaa1111|default_claude_max_20x|seven_day_fable|2026-09-24 12:00|1|30|30|25.00|0.83|83|-",
		"/seats/two|default_claude_max_20x|five_hour|2026-09-23 14:00|1|5|5|-|-|-|-",
	)
}

// TestMeterGivesAClearedWindowOneRowPerClimb: the climb after the clear counts
// its own spend; two seats and two roundings of the reset time are one window,
// and what an idle chat shows after the reset is no reading of it.
func TestMeterGivesAClearedWindowOneRowPerClimb(t *testing.T) {
	store := openStore(t)
	resets := testNow.Add(-time.Hour)
	for i, r := range []struct {
		seat   string
		age    time.Duration
		pct    float64
		jitter time.Duration
	}{{"one", 60, 50, 0}, {"two", 40, 0, time.Minute}, {"one", 30, 5, 0}, {"two", 20, 10, 0}, {"one", 0, 30, 0}} {
		exec(t, store, `INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid, seat_dir)
			VALUES (?, ?, 'seven_day', ?, ?, 'aaaa1111', ?)`, i, ms(r.age*time.Hour), r.pct, resets.Add(r.jitter).UnixMilli(), r.seat)
	}
	for i, age := range []time.Duration{70, 25} {
		exec(t, store, `INSERT INTO requests (request_id, ts, model, cost_usd_micros, account_uuid)
			VALUES (?, ?, 'claude-opus-5-5', 10000000, 'aaaa1111')`, i, ms(age*time.Hour))
	}
	table, err := Meter(context.Background(), store, Filter{}, chatOf)
	if err != nil {
		t.Fatalf("Meter: %v", err)
	}
	wantRows(t, table,
		"aaaa1111|-|seven_day|2026-09-23 11:00|3|0|10|10.00|1.00|100|1.00",
		"aaaa1111|-|seven_day|2026-09-23 11:00|1|50|50|10.00|0.20|20|-")
}
