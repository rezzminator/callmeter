package callmeter

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

func spellReadings(readings []Reading) string {
	var out []string
	for _, r := range readings {
		out = append(out, fmt.Sprintf("%s|%s|%v|%d|%s", r.Account.UUID, r.Meter, r.UsedPercentage, r.ResetsAt, r.Account.RateLimitTier))
	}
	return strings.Join(out, "\n")
}

func TestHeaderReadingsNamesTheMetersOfTheStatusLine(t *testing.T) {
	at := Reading{TS: 5, Account: Account{UUID: "acct"}}
	for _, test := range []struct {
		name, provider, want, err string
		headers                   map[string]string
	}{
		{name: "Claude: 5 hours, the week, a model's week", provider: "anthropic",
			headers: map[string]string{
				"anthropic-ratelimit-unified-5h-utilization": "0.57", "anthropic-ratelimit-unified-5h-reset": "1786848660",
				"Anthropic-RateLimit-Unified-7d-Utilization": "0.77", "Anthropic-RateLimit-Unified-7d-Reset": "1787122800",
				"anthropic-ratelimit-unified-7d_oi-utilization": "0.01", "anthropic-ratelimit-unified-7d_oi-reset": "1787122800",
				"anthropic-ratelimit-unified-7d_sonnet-utilization": "0", "anthropic-ratelimit-unified-7d_sonnet-reset": "1787122800",
				"anthropic-ratelimit-unified-status": "allowed", "anthropic-ratelimit-unified-reset": "1786848660",
			},
			want: "acct|five_hour|57|1786848660000|\nacct|seven_day|77|1787122800000|\n" +
				"acct|seven_day_sonnet|0|1787122800000|\nacct|weekly_scoped:fable|1|1787122800000|"},
		{name: "an API key has no meters", provider: "anthropic",
			headers: map[string]string{"anthropic-ratelimit-requests-remaining": "49", "retry-after": "3"}},
		{name: "a malformed window is named, the rest kept", provider: "anthropic",
			headers: map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.5",
				"anthropic-ratelimit-unified-7d-utilization": "0.5", "anthropic-ratelimit-unified-7d-reset": "1787122800"},
			want: "acct|seven_day|50|1787122800000|", err: "callmeter: anthropic limit headers skipped, malformed: 5h"},
		{name: "ChatGPT: a window is named by its length, not its place", provider: "openai-codex",
			headers: map[string]string{"x-codex-plan-type": "Pro",
				"x-codex-primary-used-percent": "93", "x-codex-primary-window-minutes": "10080", "x-codex-primary-reset-at": "1799199561",
				"x-codex-secondary-used-percent": "0", "x-codex-secondary-window-minutes": "0", "x-codex-secondary-reset-at": "",
				"x-codex-bengalfox-primary-used-percent": "4", "x-codex-bengalfox-primary-window-minutes": "300",
				"x-codex-bengalfox-primary-reset-at": "1799190000", "x-codex-bengalfox-secondary-used-percent": "2",
				"x-codex-bengalfox-secondary-window-minutes": "10080", "x-codex-bengalfox-secondary-reset-at": "1799199561"},
			want: "acct|five_hour:spark|4|1799190000000|chatgpt_pro\nacct|seven_day|93|1799199561000|chatgpt_pro\n" +
				"acct|weekly_scoped:spark|2|1799199561000|chatgpt_pro"},
		{name: "ChatGPT: a reset in milliseconds, to the second", provider: "openai-codex",
			headers: map[string]string{"x-codex-primary-used-percent": "93", "x-codex-primary-window-minutes": "10080", "x-codex-primary-reset-at": "1799199561432"},
			want:    "acct|seven_day|93|1799199561000|chatgpt"},
		{name: "another provider has none", provider: "google", headers: map[string]string{"x-codex-primary-used-percent": "9"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			readings, err := HeaderReadings(at, test.provider, test.headers)
			if got := spellReadings(readings); got != test.want {
				t.Errorf("readings:\n%s\nwant:\n%s", got, test.want)
			}
			if got := fmt.Sprint(err); (test.err == "" && err != nil) || (test.err != "" && got != test.err) {
				t.Errorf("err = %q, want %q", got, test.err)
			}
		})
	}
}

// ompHistory writes an omp home's agent.db with usage_history rows
// (recorded_at, provider, account_id, limit_id, label, window_label,
// used_fraction, resets_at) and returns the home.
func ompHistory(t *testing.T, rows ...[]any) string {
	t.Helper()
	home := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(home, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE usage_history (id INTEGER PRIMARY KEY AUTOINCREMENT, recorded_at INTEGER NOT NULL,
		provider TEXT NOT NULL, account_key TEXT NOT NULL DEFAULT '', email TEXT, account_id TEXT, limit_id TEXT NOT NULL,
		label TEXT NOT NULL, window_label TEXT, used_fraction REAL, status TEXT, resets_at INTEGER);
		CREATE TABLE auth_credentials (id INTEGER PRIMARY KEY, provider TEXT, credential_type TEXT NOT NULL DEFAULT 'oauth', identity_key TEXT UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO usage_history (recorded_at, provider, account_id, limit_id, label, window_label, used_fraction, resets_at, account_key)
			VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, 'oauth|account:' || ?3)`, row...); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT OR IGNORE INTO auth_credentials (provider, identity_key) VALUES (?, 'account:' || ?)", row[1], row[2]); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func TestImportUsageHistoryJoinsTheStatusLinesWindows(t *testing.T) {
	const hour, week = int64(3_600_000), int64(1787122800000)
	ctx := context.Background()
	store := openTestStore(t)
	seat, session := "/seats/one", "s1"
	if err := store.Batch(ctx, func(tx *Tx) error {
		_, err := tx.InsertReading(ctx, Reading{TS: 1, Meter: "seven_day", UsedPercentage: 57, ResetsAt: week,
			Account: Account{UUID: "claude-acct"}, SeatDir: &seat, SessionID: &session})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	home := ompHistory(t,
		[]any{10 * hour, "anthropic", "claude-acct", "anthropic:7d", "Claude 7 Day", "7 Day", 0.57, week - 57},
		[]any{10 * hour, "anthropic", "claude-acct", "anthropic:5h", "Claude 5 Hour", "5 Hour", 0.2, nil},
		[]any{10 * hour, "anthropic", "claude-acct", "anthropic:7d:big-model", "Claude 7 Day (Big Model)", "7 Day", 0.0, week},
		[]any{10 * hour, "anthropic", "claude-acct", "anthropic:extra", "Claude Extra Usage", "extra", 0.4, week},
		[]any{11 * hour, "openai-codex", "gpt-acct", "openai-codex:primary", "7 days", "7 days", 0.93, week + 1000},
		[]any{11 * hour, "openai-codex", "gpt-acct", "openai-codex:secondary", "5 hours", "5 hours", 0.1, week},
		[]any{11 * hour, "openai-codex", "gpt-acct", "openai-codex:spark:primary", "7 days (Spark)", "7 days", 0.3, week},
		[]any{11 * hour, "cursor", "other", "cursor:x", "x", "7 days", 0.3, week},
	)
	for i, want := range []int{5, 0} {
		if added, err := store.ImportUsageHistory(ctx, home, nil); err != nil || added != want {
			t.Fatalf("import %d added %d (%v), want %d", i+1, added, err, want)
		}
	}
	rows, err := store.DB().Query(`SELECT account_uuid, meter, used_percentage, resets_at, COALESCE(rate_limit_tier, '')
		FROM meter_readings WHERE seat_dir = ? ORDER BY account_uuid, meter`, home)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []Reading
	for rows.Next() {
		var r Reading
		if err := rows.Scan(&r.Account.UUID, &r.Meter, &r.UsedPercentage, &r.ResetsAt, &r.Account.RateLimitTier); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := fmt.Sprintf("claude-acct|seven_day|57|%[1]d|\nclaude-acct|weekly_scoped:big model|0|%[1]d|\n"+
		"gpt-acct|five_hour|10|%[1]d|chatgpt\ngpt-acct|seven_day|93|%[2]d|chatgpt\ngpt-acct|weekly_scoped:spark|30|%[1]d|chatgpt", week, week+1000)
	if spelled := spellReadings(got); spelled != want {
		t.Errorf("stored:\n%s\nwant:\n%s", spelled, want)
	}
}

// TestImportUsageHistoryWritesShortAndGoesOnWhereItWasCut: a long history is
// written a batch at a time with the store free between two, one cut there
// goes on with the readings of the same time it had not stored, and a row omp
// writes over is read again.
func TestImportUsageHistoryWritesShortAndGoesOnWhereItWasCut(t *testing.T) {
	const at, week = int64(36_000_000), int64(1787122800000)
	store := openTestStore(t)
	var rows [][]any
	for i := range 2*reportBatch + 1 {
		rows = append(rows, []any{at, "anthropic", fmt.Sprint("acct-", i), "anthropic:7d", "Claude 7 Day", "7 Day", 0.5, week})
	}
	home := ompHistory(t, rows...)
	ctx, cut := context.WithCancel(context.Background())
	saved, pauses := pauseClock, 0
	t.Cleanup(func() { pauseClock = saved })
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) {
		if pauses++; pauses == 1 {
			cut()
		}
	}}
	if added, err := store.ImportUsageHistory(ctx, home, nil); err == nil || added != reportBatch {
		t.Fatalf("a cut import added %d, err %v; want the %d of its first batch and an error", added, err, reportBatch)
	}
	if added, err := store.ImportUsageHistory(context.Background(), home, nil); err != nil || added != reportBatch+1 {
		t.Fatalf("the next import added %d (%v), want the other %d", added, err, reportBatch+1)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(home, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE usage_history SET recorded_at = recorded_at + 1, used_fraction = 0.6 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 0} {
		if added, err := store.ImportUsageHistory(context.Background(), home, nil); err != nil || added != want {
			t.Errorf("import %d after a row was written over added %d (%v), want %d", i+1, added, err, want)
		}
	}
}

func TestImportUsageHistoryWithoutOne(t *testing.T) {
	store := openTestStore(t)
	home := t.TempDir()
	if added, err := store.ImportUsageHistory(context.Background(), home, nil); added != 0 || err != nil {
		t.Errorf("no agent.db: added %d, err %v", added, err)
	}
	if _, err := os.Stat(filepath.Join(home, "agent.db")); !os.IsNotExist(err) {
		t.Errorf("the import made an agent.db: %v", err)
	}
}
