package callmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// The usage meters of an omp (Oh My Pi) chat. omp has no status line command:
// a response's own rate-limit headers carry the meters live, and omp keeps an
// hourly history of them in its home's agent.db. Both are stored as Claude
// Code's status line would have reported them: the same meter names, percent
// scale and reset times, under the same account id, so one account used in
// both programs has one set of meters.

// The providers whose limits are read, as omp names them.
const (
	providerClaude  = "anthropic"
	providerChatGPT = "openai-codex"
)

// chatGPTTier is the rate_limit_tier of a ChatGPT account's readings, followed
// by `_{plan}` where the response names one. No Claude tier begins with it.
const chatGPTTier = "chatgpt"

// IsChatGPTTier reports whether a stored rate_limit_tier is a ChatGPT account's.
func IsChatGPTTier(tier string) bool { return strings.HasPrefix(tier, chatGPTTier) }

// HeaderReadings reads the usage meters in one response's rate-limit headers,
// their names in any case. Each reading is at with its Meter, UsedPercentage
// and ResetsAt filled, and for ChatGPT its Account.RateLimitTier: the caller
// sets the rest (TS, Account.UUID, SeatDir, Host, SessionID). A response with
// no meter (an API key, another provider) gives none and no error; a meter
// whose values are malformed is skipped and named in the error, the rest
// returned.
func HeaderReadings(at Reading, provider string, headers map[string]string) (readings []Reading, err error) {
	lower := make(map[string]string, len(headers))
	for name, value := range headers {
		lower[strings.ToLower(name)] = strings.TrimSpace(value)
	}
	var skipped []string
	switch provider {
	case providerClaude:
		readings, skipped = claudeHeaders(at, lower)
	case providerChatGPT:
		readings, skipped = chatGPTHeaders(at, lower)
	}
	slices.SortFunc(readings, func(a, b Reading) int { return strings.Compare(a.Meter, b.Meter) })
	if len(skipped) > 0 {
		slices.Sort(skipped)
		err = fmt.Errorf("callmeter: %s limit headers skipped, malformed: %s", provider, strings.Join(skipped, ", "))
	}
	return readings, err
}

var claudeUtilization = regexp.MustCompile(`^anthropic-ratelimit-unified-(.+)-utilization$`)

// claudeWindows are the windows Claude Code's status line gives another name.
var claudeWindows = map[string]string{"5h": "five_hour", "7d": weekMeter, "7d_oi": scopedWeek + "fable"}

func claudeHeaders(at Reading, headers map[string]string) (readings []Reading, skipped []string) {
	for name, value := range headers {
		match := claudeUtilization.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		meter, known := claudeWindows[match[1]]
		if !known {
			meter = match[1]
			if model, weekly := strings.CutPrefix(meter, "7d_"); weekly {
				meter = weekMeter + "_" + model
			}
		}
		used, usedErr := strconv.ParseFloat(value, 64)
		resets, resetErr := strconv.ParseInt(headers["anthropic-ratelimit-unified-"+match[1]+"-reset"], 10, 64)
		if usedErr != nil || resetErr != nil || resets <= 0 || !storablePercent(used) {
			skipped = append(skipped, match[1])
			continue
		}
		at.Meter, at.UsedPercentage, at.ResetsAt = meter, percentOf(used), resets*1000
		readings = append(readings, at)
	}
	return readings, skipped
}

var chatGPTUsed = regexp.MustCompile(`^x-codex-(?:(.+)-)?(primary|secondary)-used-percent$`)

func chatGPTHeaders(at Reading, headers map[string]string) (readings []Reading, skipped []string) {
	at.Account.RateLimitTier = chatGPTTier
	if plan := headers["x-codex-plan-type"]; plan != "" {
		at.Account.RateLimitTier += "_" + strings.ToLower(plan)
	}
	for name, value := range headers {
		match := chatGPTUsed.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		feature, key := match[1], match[2]
		window := strings.TrimSuffix(name, "-used-percent")
		used, usedErr := strconv.ParseFloat(value, 64)
		resets, resetErr := strconv.ParseInt(headers[window+"-reset-at"], 10, 64)
		if usedErr == nil && used == 0 && resets <= 0 {
			continue // a window the plan does not have
		}
		if usedErr != nil || resetErr != nil || resets <= 0 || !storablePercent(used) {
			skipped = append(skipped, strings.TrimPrefix(window, "x-codex-"))
			continue
		}
		length := time.Duration(0)
		if minutes, err := strconv.ParseInt(headers[window+"-window-minutes"], 10, 64); err == nil {
			length = time.Duration(minutes) * time.Minute
		}
		model := ""
		if feature != "" {
			model = chatGPTFeature(headers["x-codex-"+feature+"-limit-name"], feature)
		}
		if resets < msFrom {
			resets *= 1000
		}
		at.Meter, at.UsedPercentage, at.ResetsAt = windowMeter(length, key, model), used, resets/1000*1000
		readings = append(readings, at)
	}
	return readings, skipped
}

// msFrom is where a Unix time is milliseconds: ChatGPT gives a reset in either
// unit, and omp tells them apart here.
const msFrom = 1_000_000_000_000

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// chatGPTFeature names a limit of one ChatGPT model as omp's limit ids do, so
// the headers and the history name one meter.
func chatGPTFeature(limitName, feature string) string {
	probe := strings.ToLower(limitName + " " + feature)
	if strings.Contains(probe, "spark") || strings.Contains(probe, "bengalfox") {
		return "spark"
	}
	return strings.Trim(notSlug.ReplaceAllString(strings.TrimPrefix(strings.ToLower(feature), "codex-"), "-"), "-")
}

const (
	weekMeter  = "seven_day"
	scopedWeek = "weekly_scoped:"
)

// windowMeter is the meter name of a window by its length, never by its place:
// a ChatGPT plan's primary window is 5 hours on one plan and 7 days on
// another. A length Claude has no name for is `{n}_hour` or `{n}_day`; an
// unknown one leaves the window's own key. model is the model it counts alone.
func windowMeter(length time.Duration, key, model string) string {
	const day = 24 * time.Hour
	name := key
	switch days := int(math.Round(length.Hours() / 24)); {
	case days == 7:
		if model != "" {
			return scopedWeek + model
		}
		return weekMeter
	case length >= day:
		name = fmt.Sprintf("%d_day", days)
	case length > 0:
		hours := max(1, int(math.Round(length.Hours())))
		if name = fmt.Sprintf("%d_hour", hours); hours == 5 {
			name = "five_hour"
		}
	}
	if model != "" {
		name += ":" + model
	}
	return name
}

// percentOf is a used fraction as a percentage, without the noise of the
// multiplication (0.57 is 57, not 56.99999999999999): the percentage is part
// of a reading's key.
func percentOf(fraction float64) float64 { return math.Round(fraction*1e6) / 1e4 }

func storablePercent(p float64) bool { return validPercent(&p) && !math.IsInf(p, 0) }

// historyMeter is the meter of one usage_history row, "" for a limit that is no
// window (money spent past the plan) or of a provider not read.
func historyMeter(provider, limitID, label, window string) string {
	parts := strings.Split(limitID, ":")
	switch {
	case parts[0] != provider || len(parts) < 2:
		return ""
	case provider == providerClaude && len(parts) == 2:
		return claudeWindows[parts[1]]
	case provider == providerClaude && parts[1] == "7d":
		// The label carries the model's display name, which the status line
		// names the meter by; the id only its slug.
		if _, name, ok := strings.Cut(label, "("); ok {
			return scopedWeek + strings.ToLower(strings.TrimSuffix(name, ")"))
		}
		return scopedWeek + parts[2]
	case provider == providerChatGPT:
		key, model := parts[len(parts)-1], ""
		if len(parts) == 3 {
			model = parts[1]
		}
		var n int
		var unit string
		length := time.Duration(0)
		if _, err := fmt.Sscanf(window, "%d %s", &n, &unit); err == nil {
			length = time.Duration(n) * time.Hour
			if strings.HasPrefix(unit, "day") {
				length *= 24
			}
		}
		return windowMeter(length, strings.ReplaceAll(key, "-", "_"), model)
	}
	return ""
}

// ImportUsageHistory stores the limits omp keeps in the agent.db of home, one
// reading an hour per account and limit, and returns how many were new. host
// names this machine. It writes in short batches with the store free between
// two, and keeps with each how far it came (historyPlace), so a cut import goes
// on there and nothing is added twice. A home with no agent.db, or one from
// before omp kept a history, has none. The database is another program's: only
// usage_history is read, never its credentials, and an account's email is not
// selected.
func (s *Store) ImportUsageHistory(ctx context.Context, home string, host *string) (added int, err error) {
	path := filepath.Join(home, "agent.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("callmeter: read omp's usage history: %w", err)
	}
	place := historyPlace{file: OmpFile{ID: "usage_history:" + home, Path: path}}
	if err := s.eachOmpFile(ctx, "WHERE file_id = ?", []any{place.file.ID}, func(f OmpFile) { place.file = f }); err != nil {
		return 0, err
	}
	readings, err := readUsageHistory(ctx, path, place)
	if err != nil {
		return 0, err
	}
	err = inBatches(ctx, s, readings, func(tx *Tx, batch []historyReading) error {
		stored, next := 0, place
		for _, reading := range batch {
			reading.SeatDir, reading.Host = &home, host
			isNew, err := tx.InsertReading(ctx, reading.Reading)
			if err != nil {
				return err
			}
			if isNew {
				stored++
			}
			next = next.after(reading)
		}
		tx.OnCommit(func() { added, place = added+stored, next })
		return tx.PutOmpFile(ctx, next.file)
	})
	return added, err
}

// historyReading is one usage_history row.
type historyReading struct {
	Reading
	id int64
}

// historyPlace is how far a usage history was imported, kept as an omp_files
// row: ReadTo is the time of the last row taken, LastEntry the ids of the rows
// taken that have that time. omp writes one row an hour over while the hour
// lasts, with a new time, so a row's id alone tells nothing.
type historyPlace struct{ file OmpFile }

func (p historyPlace) taken(r historyReading) bool {
	return r.TS == p.file.ReadTo && slices.Contains(strings.Split(p.file.LastEntry, ","), strconv.FormatInt(r.id, 10))
}

func (p historyPlace) after(r historyReading) historyPlace {
	id := strconv.FormatInt(r.id, 10)
	if r.TS == p.file.ReadTo && p.file.LastEntry != "" {
		id = p.file.LastEntry + "," + id
	}
	p.file.ReadTo, p.file.LastEntry = r.TS, id
	return p
}

func readUsageHistory(ctx context.Context, path string, place historyPlace) (readings []historyReading, err error) {
	fail := func(err error) ([]historyReading, error) {
		return nil, fmt.Errorf("callmeter: read omp's usage history %s: %w", path, err)
	}
	db, err := sqlitedb.OpenReadWrite(path, clock.Bound(BusyTimeout))
	if err != nil {
		return fail(err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if _, err := db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return fail(err)
	}
	var kept int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'usage_history'").Scan(&kept); err != nil {
		return fail(err)
	}
	if kept == 0 {
		return nil, nil
	}
	// account_key is `{type}|account:{id}|email:{address}|org:{id}`.
	rows, err := db.QueryContext(ctx, `SELECT id, recorded_at, provider, COALESCE(account_id, ''),
			CASE WHEN instr(account_key, '|org:') > 0 THEN substr(account_key, instr(account_key, '|org:') + 5) ELSE '' END,
			limit_id, label, COALESCE(window_label, ''), used_fraction, resets_at FROM usage_history
		WHERE recorded_at >= ? AND provider IN (?, ?) AND used_fraction IS NOT NULL AND resets_at IS NOT NULL
		ORDER BY recorded_at, id`, place.file.ReadTo, providerClaude, providerChatGPT)
	if err != nil {
		return fail(err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r historyReading
		var provider, limit, label, window string
		var used float64
		var resets sql.NullFloat64
		if err := rows.Scan(&r.id, &r.TS, &provider, &r.Account.UUID, &r.Account.OrganizationUUID, &limit, &label, &window, &used, &resets); err != nil {
			return fail(err)
		}
		if r.Meter = historyMeter(provider, limit, label, window); r.Meter == "" || !storablePercent(used) || place.taken(r) {
			continue
		}
		// omp keeps the reset as its source gave it, some with a fraction of a
		// second; the status line and the headers name whole seconds.
		r.UsedPercentage, r.ResetsAt = percentOf(used), int64(math.Round(resets.Float64/1000))*1000
		if provider == providerChatGPT {
			r.Account.RateLimitTier = chatGPTTier
		}
		readings = append(readings, r)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	return readings, nil
}
