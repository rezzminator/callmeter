package report

import (
	"context"
	"database/sql"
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
// was spent before the first reading. A window whose length is unknown (a
// meter other than five_hour, seven_day* and weekly*), a reading keyed by its
// seat for want of an account, or a percentage too small to divide by is "-".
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
	var windows []*meterWindow
	err = query(ctx, store, "meter readings",
		`SELECT m.account_uuid, m.seat_dir, m.rate_limit_tier, m.meter, m.resets_at, m.ts, m.used_percentage
		FROM meter_readings m WHERE `+where+`
		ORDER BY m.resets_at DESC, COALESCE(m.account_uuid, m.seat_dir), m.meter, m.ts, m.used_percentage`,
		args,
		func(r rowSource) error {
			var account, seat, tier sql.NullString
			var meter string
			var resets, ts int64
			var pct float64
			if err := r.Scan(&account, &seat, &tier, &meter, &resets, &ts, &pct); err != nil {
				return err
			}
			last := len(windows) - 1
			if last < 0 || windows[last].account != account || windows[last].seat != seat ||
				windows[last].meter != meter || windows[last].resets != resets {
				windows = append(windows, &meterWindow{account: account, seat: seat, meter: meter, resets: resets,
					firstTS: ts, firstPct: pct})
				last++
			}
			w := windows[last]
			w.readings++
			w.lastTS, w.lastPct = ts, pct
			if tier.Valid {
				w.tier = tier.String
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	if t.Notes, err = topicNotes(ctx, store, window, n, false); err != nil {
		return nil, err
	}
	var unpriced int64
	for i, w := range windows {
		if i == f.limit() {
			break
		}
		if err := w.spend(ctx, store); err != nil {
			return nil, err
		}
		unpriced += w.unpriced
		t.Rows = append(t.Rows, w.row())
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

type meterWindow struct {
	account, seat     sql.NullString
	tier, meter       string
	resets            int64 // Unix ms
	readings          int64
	firstTS, lastTS   int64
	firstPct, lastPct float64
	// spend: USD micros up to the first and the last reading, and the
	// requests in the window with no price; valid once spend ran on a window of
	// known length and account.
	toFirst, toLast int64
	unpriced        int64
	priced          bool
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

func (w *meterWindow) spend(ctx context.Context, store *callmeter.Store) error {
	length := meterLength(w.meter)
	if !w.account.Valid || length == 0 {
		return nil
	}
	statement := `SELECT COALESCE(SUM(CASE WHEN ts <= ? THEN cost_usd_micros END), 0), COALESCE(SUM(cost_usd_micros), 0),
			COALESCE(SUM(cost_usd_micros IS NULL), 0)
		FROM requests WHERE account_uuid = ? AND ts > ? AND ts <= ? AND COALESCE(pending, 0) = 0
			AND lower(COALESCE(model, '')) NOT LIKE 'gpt-%'`
	args := []any{w.firstTS, w.account.String, w.resets - length.Milliseconds(), w.lastTS}
	if model := meterModel(w.meter); model != "" {
		statement += ` AND lower(model) LIKE ?`
		args = append(args, "%"+strings.ToLower(model)+"%")
	}
	if err := store.DB().QueryRowContext(ctx, statement, args...).Scan(&w.toFirst, &w.toLast, &w.unpriced); err != nil {
		return fmt.Errorf("callmeter report: price meter %s of account %s: %w", w.meter, w.account.String, err)
	}
	w.priced = true
	return nil
}

func (w *meterWindow) row() []string {
	owner := w.seat.String
	if w.account.Valid {
		owner = w.account.String
		if len(owner) > 8 {
			owner = owner[:8]
		}
	}
	tier := w.tier
	if tier == "" {
		tier = "-"
	}
	spent, perPct, full, slope := "-", "-", "-", "-"
	if w.priced {
		spent = fmt.Sprintf("%.2f", float64(w.toLast)/1e6)
		if w.lastPct >= 1 {
			rate := float64(w.toLast) / 1e6 / w.lastPct
			perPct, full = fmt.Sprintf("%.2f", rate), fmt.Sprintf("%.0f", rate*100)
		}
		if rise := w.lastPct - w.firstPct; rise >= 5 {
			slope = fmt.Sprintf("%.2f", float64(w.toLast-w.toFirst)/1e6/rise)
		}
	}
	return []string{owner, tier, w.meter, stampCell(&w.resets), fmt.Sprint(w.readings), percentCell(w.firstPct),
		percentCell(w.lastPct), spent, perPct, full, slope}
}

// percentCell is a meter percentage, its decimals kept only when it has some.
func percentCell(p float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", p), "0"), ".")
}
