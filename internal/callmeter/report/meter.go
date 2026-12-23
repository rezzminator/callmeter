package report

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// Meter prices the subscription usage meters: one row per account, meter and
// reset window the status line reported (meter_readings, written by
// `callmeter meter`), newest window first. Each row holds the window's
// readings: how many, the first and last percentage, the dollars the
// account's Claude requests cost from the window's start to the last reading
// (USD, requests.account_uuid; a meter named for a model counts that model's
// requests alone), that spend per 1% of the meter (USD PER 1% = USD / LAST %),
// the meter's whole 100% at that rate (FULL USD), and the spend per 1% between
// the first and last reading alone (SLOPE USD PER 1%), which leaves out what
// was spent before the first reading. A meter cleared before its reset time
// starts a new row there, its USD counted from that row's first reading. A
// window whose length is unknown (a meter other than five_hour, seven_day* and
// weekly*), a reading keyed by its seat for want of an account, or a percentage
// too small to divide by is "-".
func Meter(ctx context.Context, store *callmeter.Store, f Filter, nameOf NameOf) (*Table, error) {
	n := newNames(nameOf)
	// a meter is the account's: only the window narrows it, its notes included
	window := Filter{Since: f.Since}
	t := &Table{
		Empty: "callmeter: no meter readings in window; `callmeter meter` records them from the status line",
		Title: f.title("meter", n),
		Header: []string{"ACCOUNT", "TIER", "METER", "RESETS", "READINGS", "FIRST %", "LAST %", "USD", "USD PER 1%",
			"FULL USD", "SLOPE USD PER 1%"},
	}
	var err error
	if !store.SchemaComplete() {
		t.Notes, err = gainedNotes(ctx, store, window, n, "meter_readings table")
		return t, err
	}
	where, args := window.scoped(scope{ts: "m.ts"})
	readings, err := loadReadings(ctx, store, where, args)
	if err != nil {
		return nil, err
	}
	windows := meterWindows(readings)
	if t.Notes, err = topicNotes(ctx, store, window, n, false); err != nil {
		return nil, err
	}
	var unpriced int64
	for _, w := range windows {
		if len(t.Rows) == f.limit() {
			break
		}
		line, priced, err := w.spendLine(ctx, store)
		if err != nil {
			return nil, err
		}
		passes := w.passes()
		if priced {
			last := passes[len(passes)-1].points
			_, unpricedHere := line.between(w.start(), last[len(last)-1].ts)
			unpriced += unpricedHere
		}
		for i := len(passes) - 1; i >= 0 && len(t.Rows) < f.limit(); i-- {
			t.Rows = append(t.Rows, w.row(passes[i], i > 0, line, priced))
		}
	}
	if len(windows) > 0 {
		t.Notes = append(t.Notes, "USD counts the Claude requests this store recorded under the account; "+
			"use on claude.ai, on another host's store, or in side calls fills a meter with no USD here, so USD PER 1% then reads low")
	}
	if unpriced > 0 {
		t.Notes = append(t.Notes, fmt.Sprintf("%d requests of a model the price list does not name are left out of USD", unpriced))
	}
	return t, nil
}

// meterLength is how long a meter's window runs before its reset: zero when
// the name says nothing callmeter knows.
func meterLength(meter string) time.Duration {
	switch {
	case meter == "five_hour":
		return 5 * time.Hour
	case strings.HasPrefix(meter, "seven_day"), strings.HasPrefix(meter, "weekly"):
		return 7 * 24 * time.Hour
	}
	return 0
}

// meterModel is the model a meter counts alone (seven_day_fable,
// weekly_scoped:fable), "" for a meter over every model.
func meterModel(meter string) string {
	if _, model, ok := strings.Cut(meter, ":"); ok {
		return model
	}
	return strings.TrimPrefix(strings.TrimPrefix(meter, "seven_day"), "_")
}

// lastRead is the time of the window's last reading, Unix ms.
func (w *meterWindow) lastRead() int64 { return w.points[len(w.points)-1].ts }

// start is when the window opened, Unix ms.
func (w *meterWindow) start() int64 { return w.resets - meterLength(w.meter).Milliseconds() }

// spendLine is the spend the window's meter counts; priced is false for a
// window of unknown length or account.
func (w *meterWindow) spendLine(ctx context.Context, store *callmeter.Store) (line spendLine, priced bool, err error) {
	if w.account == "" || meterLength(w.meter) == 0 {
		return line, false, nil
	}
	spends, err := loadSpends(ctx, store, spendQuery{From: w.start(), To: w.points[len(w.points)-1].ts, Account: w.account})
	if err != nil {
		return line, false, fmt.Errorf("callmeter report: price meter %s of account %s: %w", w.meter, w.account, err)
	}
	model := strings.ToLower(meterModel(w.meter))
	return newSpendLine(spends, func(s Spend) bool { return strings.Contains(strings.ToLower(s.Model), model) }), true, nil
}

// row is one pass's row. The spend of a pass after a cleared meter runs from
// its first reading, so its rate is the slope.
func (w *meterWindow) row(pass meterPass, cleared bool, line spendLine, priced bool) []string {
	owner := w.seat
	if w.account != "" {
		owner = shortAccount(w.account)
	}
	tier := w.tier
	if tier == "" {
		tier = "-"
	}
	first, last := pass.points[0], pass.points[len(pass.points)-1]
	spent, perPct, full, slope := "-", "-", "-", "-"
	if priced {
		from, climbed := w.start(), last.pct
		if cleared {
			from, climbed = first.ts, last.pct-first.pct
		}
		micros, _ := line.between(from, last.ts)
		spent = fmt.Sprintf("%.2f", float64(micros)/1e6)
		if climbed >= 1 {
			rate := float64(micros) / 1e6 / climbed
			perPct, full = fmt.Sprintf("%.2f", rate), fmt.Sprintf("%.0f", rate*100)
		}
		if rise := last.pct - first.pct; rise >= 5 {
			since, _ := line.between(first.ts, last.ts)
			slope = fmt.Sprintf("%.2f", float64(since)/1e6/rise)
		}
	}
	return []string{owner, tier, w.meter, stampCell(&w.resets), fmt.Sprint(len(pass.points)), percentCell(first.pct),
		percentCell(last.pct), spent, perPct, full, slope}
}

// shortAccount is an account id as the tables print it.
func shortAccount(account string) string { return account[:min(8, len(account))] }

// percentCell is a meter percentage, its decimals kept only when it has some.
func percentCell(p float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", p), "0"), ".")
}
