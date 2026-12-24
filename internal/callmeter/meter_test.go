package callmeter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestParseMetersReadsFlatAndModelScopedWindows(t *testing.T) {
	for _, test := range []struct {
		name, payload, session, err string
		want                        []string // meter|percentage|resets_at ms, sorted
	}{
		{
			name: "flat windows and a scoped limit",
			payload: `{"session_id":"s1","rate_limits":{"five_hour":{"used_percentage":4.5,"resets_at":1786848660},` +
				`"seven_day":{"used_percentage":84,"resets_at":1787122800},"seven_day_opus":null,` +
				`"limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable"}},"percent":92,` +
				`"resets_at":"2026-08-19T07:00:00Z","is_active":true}]}}`,
			session: "s1",
			want:    []string{"five_hour|4.5|1786848660000", "seven_day|84|1787122800000", "weekly_scoped:fable|92|1787122800000"},
		},
		{
			name:    "an API-key seat has no meters",
			payload: `{"session_id":"s2","model":{"id":"claude-opus-5-5"}}`,
			session: "s2",
		},
		{
			name: "a malformed window is skipped and named",
			payload: `{"rate_limits":{"five_hour":{"used_percentage":-1,"resets_at":1786848660},` +
				`"seven_day":{"resets_at":1787122800},"seven_day_fable":{"used_percentage":0,"resets_at":1787122800}}}`,
			want: []string{"seven_day_fable|0|1787122800000"},
			err:  "callmeter: status line meters skipped, malformed: five_hour, seven_day",
		},
		{
			name:    "an undecodable payload",
			payload: `{"rate_limits":`,
			err:     "callmeter: decode status line payload (15 bytes): unexpected end of JSON input",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			readings, session, err := ParseMeters([]byte(test.payload))
			var got []string
			for _, r := range readings {
				got = append(got, fmt.Sprintf("%s|%g|%d", r.Meter, r.UsedPercentage, r.ResetsAt))
			}
			sort.Strings(got)
			if strings.Join(got, " ") != strings.Join(test.want, " ") {
				t.Errorf("readings = %q, want %q", got, test.want)
			}
			if session != test.session {
				t.Errorf("session = %q, want %q", session, test.session)
			}
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
				// map order: the skipped names are listed as met; compare them as a set
				if head, names, ok := strings.Cut(gotErr, "malformed: "); ok {
					list := strings.Split(names, ", ")
					sort.Strings(list)
					gotErr = head + "malformed: " + strings.Join(list, ", ")
				}
			}
			if gotErr != test.err {
				t.Errorf("err = %q, want %q", gotErr, test.err)
			}
		})
	}
}

func TestInsertReadingKeepsTheFirstSightingPerAccountMeterAndPercentage(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	seat := "/seats/one"
	account := Account{UUID: "acct-1", OrganizationUUID: "org-1", RateLimitTier: "default_claude_max_20x"}
	reading := func(ts int64, pct float64, a Account) Reading {
		return Reading{TS: ts, Meter: "seven_day", UsedPercentage: pct, ResetsAt: 9000, Account: a, SeatDir: &seat, SessionID: Ptr("s1")}
	}
	for _, r := range []Reading{
		reading(100, 40, account),
		reading(200, 40, account), // a redraw: the first sighting stays
		reading(300, 41, account),
		reading(400, 41, Account{}), // no account: keyed by its seat
	} {
		if err := store.Batch(ctx, func(tx *Tx) error { _, err := tx.InsertReading(ctx, r); return err }); err != nil {
			t.Fatalf("InsertReading: %v", err)
		}
	}
	rows, err := store.DB().Query(`SELECT reading_id, ts, used_percentage, COALESCE(account_uuid, '-'), COALESCE(rate_limit_tier, '-')
		FROM meter_readings ORDER BY ts`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id, acct, tier string
		var ts int64
		var pct float64
		if err := rows.Scan(&id, &ts, &pct, &acct, &tier); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, fmt.Sprintf("%s@%d=%g/%s/%s", id, ts, pct, acct, tier))
	}
	want := []string{
		"acct-1|seven_day|9000|40@100=40/acct-1/default_claude_max_20x",
		"acct-1|seven_day|9000|41@300=41/acct-1/default_claude_max_20x",
		"seat:/seats/one|seven_day|9000|41@400=41/-/-",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestInsertReadingLeavesOutAnIdleChatsRedraw: a chat that shows again what it
// showed last, others having climbed on, adds nothing; one that moved does.
func TestInsertReadingLeavesOutAnIdleChatsRedraw(t *testing.T) {
	store, ctx := openTestStore(t), context.Background()
	for i, r := range []struct {
		session string
		pct     float64
		added   bool
	}{{"idle", 40, true}, {"busy", 45, true}, {"idle", 40, false}, {"idle", 41, true}} {
		err := store.Batch(ctx, func(tx *Tx) error {
			added, err := tx.InsertReading(ctx, Reading{TS: int64(i + 1), Meter: "seven_day", UsedPercentage: r.pct, ResetsAt: 99,
				Account: Account{UUID: "a"}, SessionID: &r.session})
			if added != r.added {
				t.Errorf("reading %d of %s at %v added = %v, want %v", i, r.session, r.pct, added, r.added)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestInsertReadingKeepsTheClimbAfterAClearedMeter: a meter cleared before its
// reset time climbs through percentages the window already holds; each is kept
// once per chat, a reading naming no chat once per hour, and storing the same
// readings again adds nothing.
func TestInsertReadingKeepsTheClimbAfterAClearedMeter(t *testing.T) {
	const hour = int64(3_600_000)
	for _, test := range []struct {
		name    string
		session *string
		added   int
		want    string // reading_id tail @ hour, by time
	}{
		{"one chat", Ptr("s1"), 6, "1@1 2@2 40@3 1|s1@5 2|s1@6 3|s1@7"},
		{"no chat named", nil, 7, "1|h1@1 2|h2@2 40|h3@3 40|h4@4 1|h5@5 2|h6@6 3|h7@7"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, ctx := openTestStore(t), context.Background()
			insert := func() (added int) {
				err := store.Batch(ctx, func(tx *Tx) error {
					for _, r := range []struct {
						at  int64
						pct float64
					}{{1, 1}, {2, 2}, {3, 40}, {4, 40}, {5, 1}, {6, 2}, {7, 3}} { // hours, percentages
						isNew, err := tx.InsertReading(ctx, Reading{TS: r.at * hour, Meter: "seven_day", UsedPercentage: r.pct,
							ResetsAt: 99 * hour, Account: Account{UUID: "a"}, SessionID: test.session})
						if err != nil {
							return err
						}
						if isNew {
							added++
						}
					}
					return nil
				})
				if err != nil {
					t.Fatalf("InsertReading: %v", err)
				}
				return added
			}
			if first, again := insert(), insert(); first != test.added || again != 0 {
				t.Errorf("added %d, then %d; want %d, then 0", first, again, test.added)
			}
			got := keys(t, store.DB(), "SELECT substr(reading_id, 23) || '@' || (ts/3600000) FROM meter_readings ORDER BY ts")
			if got = strings.ReplaceAll(got, ",", " "); got != test.want {
				t.Errorf("readings = %s, want %s", got, test.want)
			}
		})
	}
}

func TestReadAccountKeepsIdsAndTierOnly(t *testing.T) {
	dir := t.TempDir()
	for _, test := range []struct {
		name, content string
		want          Account
		err           bool
	}{
		{"absent file", "", Account{}, false},
		{"signed in", `{"oauthAccount":{"accountUuid":"a-1","organizationUuid":"o-1","emailAddress":"x@example.com",` +
			`"organizationRateLimitTier":"default_claude_max_20x","userRateLimitTier":"other"}}`,
			Account{UUID: "a-1", OrganizationUUID: "o-1", RateLimitTier: "default_claude_max_20x"}, false},
		{"user tier only", `{"oauthAccount":{"accountUuid":"a-2","userRateLimitTier":"tier_u"}}`,
			Account{UUID: "a-2", RateLimitTier: "tier_u"}, false},
		{"API key seat", `{"numStartups":3}`, Account{}, false},
		{"corrupt", `{"oauthAccount":`, Account{}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(test.name, " ", "-")+".json")
			if test.content != "" {
				if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ReadAccount(path)
			if got != test.want || (err != nil) != test.err {
				t.Errorf("ReadAccount = %+v, %v; want %+v, error %v (file %s)", got, err, test.want, test.err, path)
			}
		})
	}
}
