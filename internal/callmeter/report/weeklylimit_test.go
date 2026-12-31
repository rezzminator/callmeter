package report

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	acctA = "aaaa1111-0000-0000-0000-000000000000"
	acctB = "bbbb2222-0000-0000-0000-000000000000"
)

// reset is the running week's reset: a day after testNow.
var reset = testNow.Add(24 * time.Hour)

// weekOf opens the week that resets n weeks before the running one.
func weekOf(n int) time.Time { return reset.Add(-time.Duration(n+1) * 7 * 24 * time.Hour) }

// usageOf builds one machine's usage in a test.
type usageOf struct{ Usage }

func machine(host string) *usageOf { return &usageOf{Usage{Host: host, OMP: true}} }

// climb spends usd in 200 equal steps from hour `from` to `to` of the week, the meter
// going from pct `low` to `high` with it, read at every point unless every
// says otherwise. A read at `from` is left out: it is the climb's own start.
func (u *usageOf) climb(account string, week, from, to int, low, high, every, usd float64) *usageOf {
	start := weekOf(week)
	at := func(share float64) int64 {
		return start.Add(time.Duration((float64(from) + share*float64(to-from)) * float64(time.Hour))).UnixMilli()
	}
	const slices = 200
	for i := 1; i <= slices; i++ {
		u.spend(Spend{TS: at(float64(i)/slices) - 1, Account: account, Micros: int64(usd * 1e6 / slices)})
	}
	for pct := low + every; pct <= high; pct += every {
		u.read(account, week, at((pct-low)/(high-low)), pct)
	}
	return u
}

func (u *usageOf) spend(s Spend) *usageOf {
	if s.ID == "" {
		s.ID = fmt.Sprintf("%s-%d", u.Host, len(u.Spends))
	}
	if u.Since == 0 || s.TS < u.Since {
		u.Since = s.TS
	}
	u.Spends = append(u.Spends, s)
	return u
}

func (u *usageOf) read(account string, week int, at int64, pct float64) *usageOf {
	u.Readings = append(u.Readings, MeterReading{TS: at, Meter: weeklyMeter, Used: pct, ResetsAt: weekOf(week - 1).UnixMilli(),
		Account: account, Seat: "seat-" + account[:1], Host: u.Host})
	return u
}

// cleanWeeks gives account n past weeks, each spending usd to 80 %.
func (u *usageOf) cleanWeeks(account string, usds ...float64) *usageOf {
	for i, usd := range usds {
		u.climb(account, len(usds)-i, 0, 150, 0, 80, 1, usd)
	}
	return u
}

// strayReading gives account one reading of a week that resets a day after the
// one four weeks back does.
func strayReading(u *usageOf, account string) *usageOf {
	u.Readings = append(u.Readings, MeterReading{TS: weekOf(4).Add(50 * time.Hour).UnixMilli(), Meter: weeklyMeter, Used: 25,
		ResetsAt: weekOf(3).Add(24 * time.Hour).UnixMilli(), Account: account, Seat: "seat-" + account[:1], Host: u.Host})
	return u
}

func weekly(t *testing.T, usages ...*usageOf) *Table {
	t.Helper()
	in := &WeeklyLimitInput{Now: testNow}
	for _, u := range usages {
		in.Usages = append(in.Usages, &u.Usage)
	}
	table, err := WeeklyLimit(context.Background(), nil, Filter{WeeklyLimit: in}, chatOf)
	if err != nil {
		t.Fatalf("WeeklyLimit: %v", err)
	}
	return table
}

func TestWeeklyLimitAnswersEachTrap(t *testing.T) {
	const counted = "counted: Claude Code and omp on mac; use on any other machine or on claude.ai fills the meter unseen, so name each machine you use"
	const both = "counted: Claude Code and omp on mac, box; use on any other machine or on claude.ai fills the meter unseen, so name each machine you use"
	usual := "|usual limit|$2,000 a week, range $1,800 to $2,200, from 3 weeks"
	past := func() *usageOf { return machine("mac").cleanWeeks(acctA, 1440, 1600, 1760) }
	for _, test := range []struct {
		name   string
		usages []*usageOf
		rows   []string // without the account's name, each opening with it on the first row
		notes  []string
	}{
		{
			name:   "an undisturbed week",
			usages: []*usageOf{past().climb(acctA, 0, 0, 100, 0, 40, 1, 800)},
			rows: []string{usual,
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|$800 so far",
				"|limit now|$2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $800 (since the week began)",
				"|against usual|1.00x the usual limit",
				"|left|about $1,200 at the present rate"},
			notes: []string{counted},
		},
		{
			name: "two machines, one of them sent twice",
			usages: func() []*usageOf {
				box := machine("box").climb(acctA, 0, 0, 100, 0, 40, 40, 600)
				return []*usageOf{past().climb(acctA, 0, 0, 100, 0, 40, 1, 200), box, box}
			}(),
			rows: []string{"|usual limit|not known: no undisturbed past week among 3",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|$800 so far",
				"|limit now|$2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $800 (since the week began)",
				"|left|about $1,200 at the present rate",
				"|week left out|to 2026-09-17 12:00: callmeter on box recorded nothing before 2026-09-17 12:29",
				"|week left out|to 2026-09-10 12:00: callmeter on box recorded nothing before 2026-09-17 12:29",
				"|week left out|to 2026-09-03 12:00: callmeter on box recorded nothing before 2026-09-17 12:29"},
			notes: []string{both},
		},
		{
			name: "a machine whose readings came without its spend",
			usages: func() []*usageOf {
				u := past().climb(acctA, 0, 0, 100, 0, 40, 1, 200)
				u.Readings[len(u.Readings)-1].Host = "box"
				return []*usageOf{u}
			}(),
			rows: []string{"|usual limit|at least $2,000 a week, range $1,800 to $2,200, from 3 weeks",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|at least $200 so far",
				"|limit now|at least $500 a week, range $488 to $513, from 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $200 (since the week began)",
				"|against usual|0.25x the usual limit, uncounted use aside",
				"|left|at least about $300 at the present rate"},
			notes: []string{"host box sent meter readings but its spend is not counted: name it as `weekly-limit {ssh name}`", counted},
		},
		{
			name: "a meter that climbs on use nothing here counted",
			usages: func() []*usageOf {
				u := machine("mac").climb(acctA, 2, 0, 100, 0, 40, 1, 800).climb(acctA, 1, 0, 100, 0, 40, 1, 80)
				return []*usageOf{u.climb(acctA, 0, 0, 100, 0, 40, 1, 80)}
			}(),
			rows: []string{"|usual limit|not known: no undisturbed past week among 2",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|at least $80 so far",
				"|limit now|at least $200 a week, range $195 to $205, from 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $80 (since the week began)",
				"|left|at least about $120 at the present rate",
				"|week left out|to 2026-09-17 12:00: part of the account's use is not counted",
				"|week left out|to 2026-09-10 12:00: part of the account's use is not counted"},
			notes: []string{"account aaaa1111: its meter and its counted spend do not rise together: part of its use is not counted (another machine, claude.ai), and a meter cleared mid-week cannot be told", counted},
		},
		{
			name: "a meter seen falling is cut at the reset",
			usages: []*usageOf{past().climb(acctA, 0, 0, 50, 0, 60, 1, 1200).
				climb(acctA, 0, 50, 100, 0, 30, 1, 600)},
			rows: []string{usual,
				"|this week|30% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|$1,800 so far",
				"|earlier|$2,000 a week, range $1,967 to $2,034, from 0% to 60%, 2026-09-17 12:00 to 2026-09-19 14:00, $1,200 (since the week began)",
				"|limit now|$2,007 a week, range $1,940 to $2,079, from 1% to 30%, 2026-09-19 15:40 to 2026-09-21 16:00, $582 (since the meter was reset)",
				"|against usual|1.00x the usual limit",
				"|left|about $1,405 at the present rate"},
			notes: []string{counted},
		},
		{
			name: "a reset no reading shows is a stall",
			usages: func() []*usageOf {
				u := past().climb(acctA, 0, 0, 40, 0, 40, 1, 800)
				u.climb(acctA, 0, 40, 81, 0, 41, 41, 820).climb(acctA, 0, 81, 100, 41, 60, 1, 380)
				return []*usageOf{u}
			}(),
			rows: []string{usual,
				"|this week|60% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|$2,000 so far",
				"|earlier|$2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-19 04:00, $800 (since the week began)",
				"|limit now|$2,000 a week, range $1,900 to $2,111, from 41% to 60%, 2026-09-20 21:00 to 2026-09-21 16:00, $380 (since a likely reset the readings missed)",
				"|against usual|1.00x the usual limit",
				"|left|about $800 at the present rate"},
			notes: []string{counted},
		},
		{
			name: "usage that starts to count half",
			usages: []*usageOf{past().climb(acctA, 0, 0, 50, 0, 50, 1, 1000).
				climb(acctA, 0, 50, 100, 50, 75, 1, 1000)},
			rows: []string{usual,
				"|this week|75% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|$2,000 so far",
				"|earlier|$2,000 a week, range $1,961 to $2,041, from 0% to 50%, 2026-09-17 12:00 to 2026-09-19 14:00, $1,000 (since the week began)",
				"|limit now|$4,000 a week, range $3,846 to $4,167, from 50% to 75%, 2026-09-19 14:00 to 2026-09-21 16:00, $1,000 (since the dollars per point changed)",
				"|against usual|2.00x the usual limit",
				"|left|about $1,000 at the present rate"},
			notes: []string{counted},
		},
		{
			name:   "too few points give no figure",
			usages: []*usageOf{past().climb(acctA, 0, 0, 20, 0, 9, 1, 180)},
			rows: []string{usual,
				"|this week|9% used at 2026-09-18 08:00, resets 2026-09-24 12:00",
				"|spent|$180 so far",
				"|limit now|too few points to tell: 9 of the 10 needed, 0% to 9%, 2026-09-17 12:00 to 2026-09-18 08:00, $180 (since the week began)",
				"|left|about $1,820 at the usual rate"},
			notes: []string{counted},
		},
		{
			name: "a disturbed past week is left out, never averaged in",
			usages: []*usageOf{strayReading(machine("mac"), acctA).
				climb(acctA, 4, 0, 150, 0, 80, 1, 1600).
				climb(acctA, 3, 0, 70, 0, 80, 1, 1600).climb(acctA, 3, 70, 150, 0, 50, 1, 1000).
				climb(acctA, 2, 0, 80, 0, 40, 1, 800).climb(acctA, 2, 80, 150, 40, 80, 1, 1600).
				climb(acctA, 1, 0, 150, 0, 19, 1, 380)},
			rows: []string{"|usual limit|$2,000 a week, range $1,975 to $2,025, from 1 week",
				"|this week|no reading of the running week",
				"|week left out|to 2026-09-17 12:00: too few points: the last reading was 19%, 20% is needed",
				"|week left out|to 2026-09-10 12:00: the dollars per point changed at 2026-09-06 20:00",
				"|week left out|to 2026-09-03 12:00: the meter was reset by 2026-08-30 11:35",
				"|week left out|to 2026-08-28 12:00: its readings overlap the week to 2026-09-03 12:00, which has more of them"},
			notes: []string{counted},
		},
		{
			name:   "a store that began mid-week",
			usages: []*usageOf{machine("mac").climb(acctA, 0, 50, 100, 20, 40, 1, 400)},
			rows: []string{"|usual limit|not known: no undisturbed past week among 0",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|at least $400 so far",
				"|earlier|at least $95 a week, range $91 to $100, from 0% to 21%, 2026-09-17 12:00 to 2026-09-19 16:30, $20 (since the week began)",
				"|limit now|at least $2,000 a week, range $1,900 to $2,111, from 21% to 40%, 2026-09-19 16:30 to 2026-09-21 16:00, $380 (since the dollars per point changed)",
				"|left|at least about $1,200 at the present rate"},
			notes: []string{"account aaaa1111: callmeter on mac recorded nothing before 2026-09-19 14:14: this week's use before it is not counted",
				"account aaaa1111 has too few readings to tell a meter cleared mid-week from heavy use", counted},
		},
		{
			name:   "a week whose use nothing counted",
			usages: []*usageOf{past().read(acctA, 0, weekOf(0).Add(100*time.Hour).UnixMilli(), 40)},
			rows: []string{"|usual limit|at least $2,000 a week, range $1,800 to $2,200, from 3 weeks",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|at least $0.00 so far",
				"|limit now|no spend is counted for it: 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $0.00 (since the week began)",
				"|left|at least about $1,200 at the usual rate"},
			notes: []string{"account aaaa1111: its meter rose this week with no spend counted for it: that use was on another machine, or outside Claude Code and omp", counted},
		},
		{
			name: "a stray reset time, a late idle reading, and spend after the last reading",
			usages: func() []*usageOf {
				u := past().climb(acctA, 0, 0, 40, 0, 40, 1, 800)
				u.spend(Spend{TS: testNow.Add(-time.Hour).UnixMilli(), Account: acctA, Micros: 200_000_000})
				u.Readings = append(u.Readings, MeterReading{TS: weekOf(0).Add(10 * time.Hour).UnixMilli(), Meter: weeklyMeter, Used: 7,
					ResetsAt: reset.Add(24 * time.Hour).UnixMilli(), Account: acctA, Host: "mac"})
				return []*usageOf{u.read(acctA, 1, weekOf(0).Add(time.Hour).UnixMilli(), 9)} // of the week that reset an hour before
			}(),
			rows: []string{usual,
				"|this week|40% used at 2026-09-19 04:00, resets 2026-09-24 12:00",
				"|spent|$1,000 so far",
				"|limit now|$2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-19 04:00, $800 (since the week began)",
				"|against usual|1.00x the usual limit",
				"|left|about $1,000 at the present rate",
				"|week left out|to 2026-09-25 12:00: a later reading names another reset time"},
			notes: []string{counted},
		},
		{
			name:   "a last fall is said to be unsure",
			usages: []*usageOf{past().climb(acctA, 0, 0, 40, 0, 40, 1, 800).read(acctA, 0, weekOf(0).Add(50*time.Hour).UnixMilli(), 2)},
			rows: []string{usual,
				"|this week|2% used at 2026-09-19 14:00, resets 2026-09-24 12:00 (after a fall from 40% that may be a reset)",
				"|spent|$800 so far",
				"|earlier|$2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-19 04:00, $800 (since the week began)",
				"|limit now|too few points to tell: 0 of the 10 needed, 2% to 2%, 2026-09-19 14:00 to 2026-09-19 14:00, $0.00 (since a fall that may be a reset)",
				"|left|about $1,960 at the usual rate"},
			notes: []string{counted},
		},
		{
			name: "spend with no price, no account or no cost yet makes a floor",
			usages: func() []*usageOf {
				u := past().climb(acctA, 0, 0, 100, 0, 40, 1, 800)
				at := testNow.Add(-time.Hour).UnixMilli()
				for i := range 20 {
					u.spend(Spend{ID: fmt.Sprint("p", i), TS: at, Account: acctA, Model: "claude-mystery-9", Unpriced: true})
				}
				u.spend(Spend{TS: at, Account: acctA, Pending: true}).spend(Spend{TS: at, Micros: 90_000_000})
				return []*usageOf{u.spend(Spend{TS: at, Account: acctB, Micros: 1, Inferred: true})}
			}(),
			rows: []string{"|usual limit|at least $2,000 a week, range $1,800 to $2,200, from 3 weeks",
				"|this week|40% used at 2026-09-21 16:00, resets 2026-09-24 12:00",
				"|spent|at least $800 so far",
				"|limit now|at least $2,000 a week, range $1,951 to $2,051, from 0% to 40%, 2026-09-17 12:00 to 2026-09-21 16:00, $800 (since the week began)",
				"|against usual|1.00x the usual limit, uncounted use aside",
				"|left|at least about $1,200 at the present rate"},
			notes: []string{
				"1 requests are still pending and carry no cost: the figures are a floor",
				"1 requests worth $0.00 hold no account and were given the usual one of their chat or seat",
				"1 requests worth $90 belong to no known account: the figures are a floor",
				"20 requests have no price (claude-mystery-9): the figures are a floor",
				"account bbbb2222 has spend but no weekly meter reading: no limit can be told", counted},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := weekly(t, test.usages...)
			want := append([]string{"aaaa1111 (seat-a)" + test.rows[0]}, test.rows[1:]...)
			wantRows(t, table, want...)
			if got := strings.Join(table.Notes, "\n"); got != strings.Join(test.notes, "\n") {
				t.Errorf("notes =\n%s\nwant\n%s", got, strings.Join(test.notes, "\n"))
			}
		})
	}
}

// TestWeeklyLimitSaysTheTimeReadIsTooShort: readings of weeks that began before
// --since are never reported as no readings at all.
func TestWeeklyLimitSaysTheTimeReadIsTooShort(t *testing.T) {
	in := &WeeklyLimitInput{Now: testNow, Usages: []*Usage{&machine("mac").climb(acctA, 0, 0, 100, 0, 40, 1, 800).Usage}}
	table, err := WeeklyLimit(context.Background(), nil, Filter{WeeklyLimit: in, Since: weekOf(0).Add(time.Hour)}, chatOf)
	if err != nil {
		t.Fatal(err)
	}
	want := "account aaaa1111: every week it has readings of began before 2026-09-17 13:00, where the time read starts: give two weeks or more with --since, or keep more days in retention_days"
	if len(table.Rows) != 0 || !strings.HasPrefix(table.Empty, "callmeter: no week that can be told") || table.Notes[0] != want {
		t.Errorf("rows %q, empty %q, notes %q; want none, the time read too short, %q", table.Rows, table.Empty, table.Notes, want)
	}
}

// TestOverlappingWeeksOfEqualReadingsCountOnce: the newer stands for both.
func TestOverlappingWeeksOfEqualReadingsCountOnce(t *testing.T) {
	older := &meterWindow{meter: weeklyMeter, resets: weekOf(1).UnixMilli(), points: []meterPoint{{weekOf(2).UnixMilli() + 1, 50}}}
	newer := &meterWindow{meter: weeklyMeter, resets: weekOf(1).Add(24 * time.Hour).UnixMilli(), points: []meterPoint{{weekOf(2).UnixMilli() + 2, 50}}}
	a := accountWeeks{now: testNow, windows: []*meterWindow{newer, older}}
	segments := []LimitSegment{{Start: "week", ToPct: 50, USD: 1}}
	if got, want := a.leftOut(older, segments), "its readings overlap the week to 2026-09-11 12:00, which is the newer"; got != want {
		t.Errorf("the older week = %q, want %q", got, want)
	}
	if got := a.leftOut(newer, segments); got != "" {
		t.Errorf("the newer week = %q, want it counted", got)
	}
}

// TestMergeSpendsJoinsTheCopiesOfARequest: whichever copy knows more says it.
func TestMergeSpendsJoinsTheCopiesOfARequest(t *testing.T) {
	recorded := Spend{ID: "r", Account: acctB, Pending: true}
	inferred := Spend{ID: "r", Account: acctA, Inferred: true, Micros: 5, Unhooked: true}
	want := []Spend{{ID: "r", Account: acctB, Micros: 5}}
	for _, copies := range [][]Spend{{recorded, inferred}, {inferred, recorded}, {recorded, inferred, inferred}} {
		var usages []*Usage
		for _, s := range copies {
			usages = append(usages, &Usage{Spends: []Spend{s}})
		}
		if got := mergeSpends(usages); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("mergeSpends(%v) = %v, want %v", copies, got, want)
		}
	}
}

// TestMeterPassesTellAClearedMeterFromAnIdleChat: a fall is a cleared meter
// only when the readings climb on from it.
func TestMeterPassesTellAClearedMeterFromAnIdleChat(t *testing.T) {
	for _, test := range []struct {
		name string
		pcts []float64
		want string
	}{
		{"one climb", []float64{1, 20, 40}, "1 20 40"},
		{"cleared, then climbing", []float64{60, 78, 0, 1, 2}, "60 78 / 0 1 2"},
		{"cleared, then past the old level", []float64{8, 10, 1, 4, 8, 12}, "8 10 / 1 4 8 12"},
		{"an idle chat redraws a low value", []float64{40, 45, 30, 46, 47}, "40 45 46 47"},
		{"two idle chats redraw low values", []float64{40, 45, 30, 38, 46, 47}, "40 45 46 47"},
		{"an idle chat redraws a high value", []float64{90, 92, 0, 1, 91, 2, 3}, "90 92 / 0 1 2 3"},
		{"a last fall is unsure", []float64{40, 45, 2}, "40 45 / 2?"},
		{"a fall under five points is disorder", []float64{40, 45, 41, 46}, "40 45 46"},
		{"idle chats redraw high values in a row", []float64{50, 0, 1, 40, 45, 48, 2, 3}, "50 / 0 1 2 3"},
		{"a last fall far above zero is an idle chat", []float64{40, 45, 90, 10}, "40 45 90"},
		{"a last fall just under it is unsure", []float64{40, 45, 90, 9}, "40 45 90 / 9?"},
		{"a fall of five is judged", []float64{4, 5, 0, 1, 2}, "4 5 / 0 1 2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := &meterWindow{}
			for i, pct := range test.pcts {
				w.points = append(w.points, meterPoint{int64(i), pct})
			}
			var got []string
			for _, pass := range w.passes() {
				var values []string
				for _, p := range pass.points {
					values = append(values, percentCell(p.pct))
				}
				text := strings.Join(values, " ")
				if pass.unsure {
					text += "?"
				}
				got = append(got, text)
			}
			if joined := strings.Join(got, " / "); joined != test.want {
				t.Errorf("passes of %v = %s, want %s", test.pcts, joined, test.want)
			}
		})
	}
}

// TestLoadUsageAttributesPricesAndExports: the store's rows as the topic takes
// them, through an export and back: a row with no account takes its session's or
// its seat's usual one, an unhooked home's request counts once and never beside
// its hooked row, a gateway model and a model's own meter stay out.
func TestLoadUsageAttributesPricesAndExports(t *testing.T) {
	store := openStore(t)
	for _, r := range []struct {
		id, model, session string
		seat, account      any
		micros             any
		pending            int
	}{
		{"own", "claude-opus-5-5", "s1", "/u/seat-one", acctA, 10, 0},
		{"by session", "claude-opus-5-5", "s1", nil, nil, 20, 0},
		{"by seat", "claude-opus-5-5", "s0", "/u/seat-one", nil, 30, 0},
		{"by the chat's seat", "claude-opus-5-5", "s0", nil, nil, 35, 0},
		{"two accounts", "claude-opus-5-5", "s3", "/u/seat-two", acctA, 40, 0},
		{"two accounts too", "claude-opus-5-5", "s4", "/u/seat-two", acctB, 50, 0},
		{"unknown", "claude-opus-5-5", "s5", "/u/seat-two", nil, 60, 0},
		{"gateway", "gpt-6-sol", "s1", "/u/seat-one", acctA, 70, 0},
		{"mystery", "claude-mystery-9", "s1", "/u/seat-one", acctA, nil, 0},
		{"waiting", "claude-opus-5-5", "s1", "/u/seat-one", acctA, nil, 1},
		{"a seat its readings name", "claude-opus-5-5", "s6", "/u/seat-three", nil, 80, 0},
		{"a seat two accounts' readings name", "claude-opus-5-5", "s7", "/u/seat-four", nil, 90, 0},
	} {
		exec(t, store, `INSERT INTO requests (request_id, session_id, ts, model, cost_usd_micros, account_uuid, pending, seat_dir)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, r.id, r.session, ms(time.Hour), r.model, r.micros, r.account, r.pending, r.seat)
	}
	for _, id := range []string{"own", "sandboxed"} {
		exec(t, store, `INSERT INTO unhooked_requests (request_id, ts, model, input_tokens, output_tokens, account_uuid, home_dir)
			VALUES (?, ?, 'claude-opus-5-5', 1000, 100, ?, '/sandbox')`, id, ms(time.Hour), acctB)
	}
	exec(t, store, `INSERT INTO requests (request_id, ts, model, cost_usd_micros, source, api_request_id)
		VALUES ('req_1', ?, 'claude-opus-5-5', 6000, 'ledger', 'req_1')`, ms(time.Hour))
	exec(t, store, "UPDATE unhooked_requests SET api_request_id = 'req_1' WHERE request_id = 'sandboxed'")
	for i, r := range [][2]string{{"/u/seat-three", acctB}, {"/u/seat-four", acctA}, {"/u/seat-four", acctB}} {
		exec(t, store, "INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid, seat_dir) VALUES (?, 1, 'five_hour', 1, 2, ?, ?)", i, r[1], r[0])
	}
	for _, meter := range []string{"seven_day", "seven_day_fable", "weekly_scoped:fable"} {
		exec(t, store, `INSERT INTO meter_readings (reading_id, ts, meter, used_percentage, resets_at, account_uuid, seat_dir, host)
			VALUES (?, ?, ?, 12, ?, ?, '/u/seat-one', 'Mac.local')`, meter, ms(time.Hour), meter, reset.UnixMilli(), acctA)
	}
	loaded, err := LoadUsage(context.Background(), store, "Mac.home", testNow.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("LoadUsage: %v", err)
	}
	loaded.Gaps = []Gap{{"something unread", true}}
	var wire bytes.Buffer
	if err := loaded.Export(&wire); err != nil {
		t.Fatalf("Export: %v", err)
	}
	for _, private := range []string{"/u/", "/sandbox", "s1", "opus"} {
		if strings.Contains(wire.String(), private) {
			t.Errorf("the export holds %q:\n%s", private, wire.String())
		}
	}
	cut := wire.String()[:strings.LastIndex(strings.TrimSpace(wire.String()), "\n")]
	if _, err := ReadExport(strings.NewReader(cut)); err == nil || err.Error() != "the usage export breaks off after 14 rows: EOF" {
		t.Errorf("a cut-off export = %v, want it refused after 14 rows", err)
	}
	usage, err := ReadExport(&wire)
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	got := map[string]string{}
	for _, s := range usage.Spends {
		got[s.ID] = fmt.Sprintf("%s %d", s.Account[:min(4, len(s.Account))], s.Micros)
		for flag, set := range map[string]bool{"unpriced " + s.Model: s.Unpriced, "pending": s.Pending, "unhooked": s.Unhooked, "inferred": s.Inferred} {
			if set {
				got[s.ID] += " " + flag
			}
		}
	}
	want := map[string]string{
		"own": "aaaa 10", "by session": "aaaa 20 inferred", "by seat": "aaaa 30 inferred", "by the chat's seat": "aaaa 35 inferred", "two accounts": "aaaa 40",
		"two accounts too": "bbbb 50", "unknown": " 60", "mystery": "aaaa 0 unpriced claude-mystery-9", "waiting": "aaaa 0 pending",
		"sandboxed": "bbbb 6000 unhooked", "a seat its readings name": "bbbb 80 inferred", "a seat two accounts' readings name": " 90",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("spends =\n%v\nwant\n%v", got, want)
	}
	wantReadings := fmt.Sprint([]MeterReading{{TS: ms(time.Hour), Meter: "seven_day", Used: 12, ResetsAt: reset.UnixMilli(),
		Account: acctA, Seat: "seat-one", Host: "mac"}})
	if fmt.Sprint(usage.Readings) != wantReadings {
		t.Errorf("readings = %v, want %v", usage.Readings, wantReadings)
	}
	if usage.From != testNow.Add(-48*time.Hour).UnixMilli() || usage.Written != loaded.Written || usage.Written == 0 {
		t.Errorf("read from %d, written %d; want the --since given and the time of reading", usage.From, usage.Written)
	}
	if usage.Host != "mac" || usage.Since != ms(time.Hour) || fmt.Sprint(usage.Gaps) != "[{something unread true}]" {
		t.Errorf("host %q, since %d, gaps %v; want mac, %d and the one gap", usage.Host, usage.Since, usage.Gaps, ms(time.Hour))
	}
}

// TestUsualOfNeedsNineInTen: one name stands for the rest at nine tenths.
func TestUsualOfNeedsNineInTen(t *testing.T) {
	for _, test := range []struct {
		counts map[string]int
		want   string
	}{
		{nil, ""}, {map[string]int{"a": 1}, "a"}, {map[string]int{"a": 9, "b": 1}, "a"}, {map[string]int{"a": 89, "b": 11}, ""},
	} {
		if got := usualOf(test.counts); got != test.want {
			t.Errorf("usualOf(%v) = %q, want %q", test.counts, got, test.want)
		}
	}
}

// TestLimitOfRefusesUnderTenPoints pins the bound and the range a whole
// percentage allows.
func TestLimitOfRefusesUnderTenPoints(t *testing.T) {
	if got := limitOf(180, 9); got != nil {
		t.Errorf("limitOf over 9 points = %+v, want none", *got)
	}
	got := limitOf(220, 10)
	if got == nil || got.USD != 2200 || got.Low != 2000 || math.Round(got.High) != 2444 {
		t.Errorf("limitOf(220, 10) = %+v, want 2200 between 2000 and 2444", got)
	}
}

// An account's spend drops a ledger side call an unhooked home's transcript
// also holds, as the spend of every account does.
func TestAccountSpendCountsASideCallOnce(t *testing.T) {
	store := openStore(t)
	for _, r := range []struct {
		id, source, account string
		age                 time.Duration
	}{
		{"req_side", "ledger", "a", time.Hour},    // also in unhooked_requests
		{"req_only", "ledger", "a", time.Hour},    // a side call nothing else holds
		{"req_hooked", "hook", "a", time.Hour},    // not the ledger's: kept
		{"req_other", "hook", "b", time.Hour},     // another account
		{"req_late", "hook", "a", time.Second},    // past To
		{"req_early", "hook", "a", 3 * time.Hour}, // before From
	} {
		exec(t, store, `INSERT INTO requests (request_id, ts, model, cost_usd_micros, source, account_uuid)
			VALUES (?, ?, 'claude-opus-5-5', 10, ?, ?)`, r.id, ms(r.age), r.source, r.account)
	}
	for _, id := range []string{"req_side", "req_hooked"} {
		exec(t, store, `INSERT INTO unhooked_requests (request_id, ts, model, input_tokens, output_tokens, account_uuid, home_dir, api_request_id)
			VALUES (?, ?, 'claude-opus-5-5', 1, 1, 'a', '/sandbox', ?)`, "msg_"+id, ms(time.Hour), id)
	}
	spends, _, err := loadSpends(context.Background(), store, spendQuery{From: ms(2 * time.Hour), To: ms(time.Minute), Account: "a"})
	if err != nil {
		t.Fatalf("loadSpends: %v", err)
	}
	var got []string
	for _, s := range spends {
		got = append(got, s.ID)
	}
	slices.Sort(got)
	if want := []string{"req_hooked", "req_only"}; !slices.Equal(got, want) {
		t.Errorf("account spends = %q, want %q", got, want)
	}
}
