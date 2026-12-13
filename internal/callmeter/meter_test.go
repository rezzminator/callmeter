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
		return Reading{TS: ts, Meter: "seven_day", UsedPercentage: pct, ResetsAt: 9000, Account: a, SeatDir: &seat}
	}
	for _, r := range []Reading{
		reading(100, 40, account),
		reading(200, 40, account), // a redraw: the first sighting stays
		reading(300, 41, account),
		reading(400, 41, Account{}), // no account: keyed by its seat
	} {
		if err := store.Batch(ctx, func(tx *Tx) error { return tx.InsertReading(ctx, r) }); err != nil {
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
