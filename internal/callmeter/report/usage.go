package report

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/clock"
)

// This file is the one place that says what an account spent and what its
// meters read: loadSpends and spendLine for the dollars, meterWindows and
// meterWindow.passes for the readings. The meter and weekly-limit topics both
// stand on it.

// Spend is one request's cost to a subscription account, whichever program
// made it. Its JSON is one line of a usage export: no session, path, model
// text of a priced request or content is in it.
type Spend struct {
	ID       string `json:"id"`
	TS       int64  `json:"ts"`
	Account  string `json:"account,omitempty"` // "" when no account can be told
	Micros   int64  `json:"micros,omitempty"`
	Model    string `json:"model,omitempty"` // exported for an unpriced request alone
	Unpriced bool   `json:"unpriced,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
	Unhooked bool   `json:"unhooked,omitempty"` // from a config home the hooks do not cover
	Inferred bool   `json:"inferred,omitempty"` // the account is its session's or seat's, the row holding none
	ChatGPT  bool   `json:"chatgpt,omitempty"`  // spent on a ChatGPT account, not a Claude one
}

// The kinds of account whose weekly limit is told.
const (
	claudeFamily  = "claude"
	chatGPTFamily = "chatgpt"
)

// familyOf is the kind of account the request s spends, "" for one that spends
// no weekly limit: another provider's. Bedrock and Vertex sign the message id
// or prefix the model. omp's row names the account that answered whenever there
// is one, so without it the request is another provider's or an API key's; in
// Claude Code a row may lack it for its age, and a gpt-* model is reached
// through a gateway, which spends no account.
func (s Spend) familyOf(omp bool) string {
	model := strings.ToLower(s.Model)
	gpt := strings.HasPrefix(model, "gpt-")
	switch {
	case strings.HasPrefix(s.ID, "msg_bdrk_"), strings.HasPrefix(s.ID, "msg_vrtx_"), strings.Contains(model, "anthropic."),
		omp && s.Account == "", !omp && gpt:
		return ""
	case !omp || model == "" || strings.HasPrefix(model, "claude-"):
		return claudeFamily
	case gpt || strings.HasPrefix(model, "codex-"):
		return chatGPTFamily
	}
	return ""
}

// outside sums the requests that spend no weekly limit.
type outside struct {
	requests int
	micros   int64
}

func (o *outside) add(micros int64) { o.requests, o.micros = o.requests+1, o.micros+micros }

func (s Spend) family() string {
	if s.ChatGPT {
		return chatGPTFamily
	}
	return claudeFamily
}

// spendQuery bounds loadSpends: the time after From up to To (0 for no
// bound). With an Account, only the requests recorded under it; without one,
// every request, each given the account that can be told for it, and the
// unhooked homes' requests too.
type spendQuery struct {
	From, To int64
	Account  string
}

// usualShare is the share of a chat's or seat's named requests one account needs
// to be given those that name none.
const usualShare = 0.9

// loadSpends reads the requests of the store that spend a Claude or a ChatGPT
// account (familyOf), Claude Code's and omp's alike; other sums the rest.
func loadSpends(ctx context.Context, store *callmeter.Store, q spendQuery) (spends []Spend, other outside, err error) {
	where, args := " ts > ?", []any{q.From}
	if q.To > 0 {
		where, args = where+" AND ts <= ?", append(args, q.To)
	}
	// A side call of the cost ledger, keyed by its API request id, gives way to
	// the unhooked home's transcript that holds the same call.
	hooked, hookedArgs := where+` AND (lower(COALESCE(model, '')) NOT LIKE 'gpt-%' OR session_id IN (`+ompSessions+`))
		AND NOT (source IS 'ledger' AND EXISTS (SELECT 1 FROM unhooked_requests u
		WHERE u.api_request_id = requests.request_id))`, args
	if q.Account != "" {
		hooked, hookedArgs = hooked+" AND account_uuid = ?", append(slices.Clip(args), q.Account)
	}
	type origin struct{ session, seat string }
	var origins []origin
	sessions, seats := map[string]map[string]int{}, map[string]map[string]int{} // requests by account
	sessionSeats := map[string]map[string]int{}                                 // requests by seat
	count := func(by map[string]map[string]int, key, account string) {
		if key == "" || account == "" {
			return
		}
		if by[key] == nil {
			by[key] = map[string]int{}
		}
		by[key][account]++
	}
	err = query(ctx, store, "request costs",
		`SELECT request_id, ts, COALESCE(model, ''), cost_usd_micros, COALESCE(pending, 0), COALESCE(account_uuid, ''),
			COALESCE(session_id, ''), COALESCE(seat_dir, ''), COALESCE(session_id IN (`+ompSessions+`), 0) FROM requests WHERE`+hooked, hookedArgs,
		func(r rowSource) error {
			var s Spend
			var from origin
			var micros sql.NullInt64
			var omp bool
			if err := r.Scan(&s.ID, &s.TS, &s.Model, &micros, &s.Pending, &s.Account, &from.session, &from.seat, &omp); err != nil {
				return err
			}
			family := s.familyOf(omp)
			if family == "" {
				other.add(micros.Int64)
				return nil
			}
			s.ChatGPT = family == chatGPTFamily
			s.Micros, s.Unpriced = micros.Int64, !micros.Valid && !s.Pending
			spends, origins = append(spends, s), append(origins, from)
			count(sessions, from.session, s.Account)
			count(seats, from.seat, s.Account)
			count(sessionSeats, from.session, from.seat)
			return nil
		})
	if err != nil || q.Account != "" {
		return spends, other, err
	}
	bySeat := map[string]map[string]int{} // accounts the readings name, for a seat no request names one for
	err = query(ctx, store, "seat accounts",
		`SELECT DISTINCT seat_dir, account_uuid FROM meter_readings WHERE seat_dir IS NOT NULL AND account_uuid IS NOT NULL`, nil,
		func(r rowSource) error {
			var seat, account string
			if err := r.Scan(&seat, &account); err != nil {
				return err
			}
			if seats[seat] == nil { // no request says more
				count(bySeat, seat, account)
			}
			return nil
		})
	if err != nil {
		return nil, other, err
	}
	for seat, accounts := range bySeat {
		seats[seat] = accounts
	}
	// A row with no account, always Claude Code's (stored before the column, or
	// a side call), takes its session's, else its seat's, when nearly all that
	// one's named requests are one account's: a seat is signed in elsewhere for
	// a day now and then.
	for i := range spends {
		if spends[i].Account != "" {
			continue
		}
		account, seat := usualOf(sessions[origins[i].session]), origins[i].seat
		if seat == "" { // a side call names its chat alone
			seat = usualOf(sessionSeats[origins[i].session])
		}
		if account == "" {
			account = usualOf(seats[seat])
		}
		spends[i].Account, spends[i].Inferred = account, account != ""
	}
	err = query(ctx, store, "unhooked request costs",
		`SELECT request_id, ts, COALESCE(model, ''), input_tokens, output_tokens, COALESCE(cache_read_tokens, 0),
			COALESCE(cache_creation_tokens, 0), cache_creation_5m_tokens, cache_creation_1h_tokens, COALESCE(account_uuid, ''),
			COALESCE(engine = 'omp', 0), cost_usd_micros
		FROM unhooked_requests u WHERE NOT EXISTS (SELECT 1 FROM requests r WHERE r.request_id = u.request_id) AND`+where, args,
		func(r rowSource) error {
			s := Spend{Unhooked: true}
			var input, output, cost *int64
			var read, create int64
			var write5m, write1h *int64
			var omp bool
			if err := r.Scan(&s.ID, &s.TS, &s.Model, &input, &output, &read, &create, &write5m, &write1h, &s.Account, &omp, &cost); err != nil {
				return err
			}
			priced := cost != nil
			switch {
			case priced:
				s.Micros = *cost
			case input != nil && output != nil:
				s.Micros, priced = callmeter.PriceMicros(s.Model, *input, *output, read, create, write5m, write1h)
			}
			family := s.familyOf(omp)
			if family == "" {
				other.add(s.Micros)
				return nil
			}
			s.ChatGPT, s.Unpriced = family == chatGPTFamily, !priced
			spends = append(spends, s)
			return nil
		})
	return spends, other, err
}

// ompSessions is the SQL of the chats omp ran.
const ompSessions = "SELECT session_id FROM sessions WHERE engine = 'omp'"

// usualOf is the name that holds usualShare of the counts, "" with none.
func usualOf(counts map[string]int) string {
	all, most, usual := 0, 0, ""
	for name, n := range counts {
		all += n
		if n > most {
			most, usual = n, name
		}
	}
	if float64(most) < usualShare*float64(all) {
		return ""
	}
	return usual
}

// spendLine sums spends over time.
type spendLine struct {
	at               []int64
	micros, unpriced []int64 // running totals, one longer than at
}

// newSpendLine is the line of the settled spends keep holds.
func newSpendLine(spends []Spend, keep func(Spend) bool) spendLine {
	kept := make([]Spend, 0, len(spends))
	for _, s := range spends {
		if !s.Pending && keep(s) {
			kept = append(kept, s)
		}
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].TS < kept[j].TS })
	line := spendLine{micros: make([]int64, 1, len(kept)+1), unpriced: make([]int64, 1, len(kept)+1)}
	for i, s := range kept {
		line.at = append(line.at, s.TS)
		line.micros = append(line.micros, line.micros[i]+s.Micros)
		line.unpriced = append(line.unpriced, line.unpriced[i])
		if s.Unpriced {
			line.unpriced[i+1]++
		}
	}
	return line
}

// between is what was spent after from, up to and at to, and how many of its
// requests have no price.
func (l spendLine) between(from, to int64) (micros, unpriced int64) {
	after := func(ts int64) int { return sort.Search(len(l.at), func(i int) bool { return l.at[i] > ts }) }
	i, j := after(from), after(to)
	if j <= i {
		return 0, 0
	}
	return l.micros[j] - l.micros[i], l.unpriced[j] - l.unpriced[i]
}

// MeterReading is one stored meter reading; its JSON is one line of a usage
// export, the seat as its directory's name alone.
type MeterReading struct {
	TS       int64   `json:"ts"`
	Meter    string  `json:"meter"`
	Used     float64 `json:"used"`
	ResetsAt int64   `json:"resets_at"`
	Account  string  `json:"account,omitempty"`
	Seat     string  `json:"seat,omitempty"`
	Tier     string  `json:"tier,omitempty"`
	Host     string  `json:"host,omitempty"`
}

func loadReadings(ctx context.Context, store *callmeter.Store, where string, args []any) (readings []MeterReading, err error) {
	err = query(ctx, store, "meter readings",
		`SELECT m.ts, m.meter, m.used_percentage, m.resets_at, COALESCE(m.account_uuid, ''), COALESCE(m.seat_dir, ''),
			COALESCE(m.rate_limit_tier, ''), COALESCE(m.host, '') FROM meter_readings m WHERE `+where, args,
		func(r rowSource) error {
			var m MeterReading
			if err := r.Scan(&m.TS, &m.Meter, &m.Used, &m.ResetsAt, &m.Account, &m.Seat, &m.Tier, &m.Host); err != nil {
				return err
			}
			readings = append(readings, m)
			return nil
		})
	return readings, err
}

// meterPoint is a meter's percentage at a time.
type meterPoint struct {
	ts  int64
	pct float64
}

// meterWindow is one owner's meter in one reset window: the account's, else
// the seat's for a reading that names no account.
type meterWindow struct {
	account, seat string
	tier, meter   string
	resets        int64 // Unix ms
	points        []meterPoint
}

// resetJitter is how far apart two reported reset times of one window may lie:
// some sources round them.
const resetJitter = 10 * time.Minute

// meterWindows groups readings by owner, meter and reset window, the newest
// window first, each window's points by time. A reading taken after its
// own window's reset is an idle chat's old value, and left out.
func meterWindows(readings []MeterReading) []*meterWindow {
	owner := func(m MeterReading) string {
		if m.Account != "" {
			return m.Account
		}
		return m.Seat
	}
	sorted := slices.DeleteFunc(slices.Clone(readings), func(m MeterReading) bool {
		return m.TS > m.ResetsAt+resetJitter.Milliseconds()
	})
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if x, y := owner(a), owner(b); x != y {
			return x < y
		}
		if a.Meter != b.Meter {
			return a.Meter < b.Meter
		}
		return a.ResetsAt < b.ResetsAt
	})
	var windows []*meterWindow
	for i, m := range sorted {
		last := len(windows) - 1
		if i == 0 || owner(sorted[i-1]) != owner(m) || sorted[i-1].Meter != m.Meter ||
			m.ResetsAt-windows[last].resets > resetJitter.Milliseconds() {
			windows = append(windows, &meterWindow{account: m.Account, meter: m.Meter, resets: m.ResetsAt})
			last++
		}
		w := windows[last]
		if w.account == "" {
			w.seat = m.Seat
		}
		if m.Tier != "" {
			w.tier = m.Tier
		}
		w.points = append(w.points, meterPoint{m.TS, m.Used})
	}
	for _, w := range windows {
		sort.SliceStable(w.points, func(i, j int) bool {
			a, b := w.points[i], w.points[j]
			return a.ts < b.ts || (a.ts == b.ts && a.pct < b.pct)
		})
	}
	sort.SliceStable(windows, func(i, j int) bool { return windows[i].resets > windows[j].resets })
	return windows
}

// meterPass is one climb of a meter: a window's only one, or the part after
// the meter was cleared before its reset time.
type meterPass struct {
	points []meterPoint // rising
	// unsure: the fall before it rests on too few readings to tell a cleared
	// meter from a chat still showing an old value.
	unsure bool
}

const (
	// clearDrop is the fall, in percentage points, that may be a cleared meter;
	// a smaller one is readings arriving out of order.
	clearDrop = 5
	// clearClimb is how many rising readings after a fall prove it.
	clearClimb = 3
	// clearStart bounds the percentage a cleared meter is first read at while
	// clearClimb has not proved the clear: an idle chat's old value lies above.
	clearStart = 10
	// strayRun is how many readings in a row idle chats may add.
	strayRun = 3
)

// passes splits the window's points where the meter was cleared. A chat that
// sat idle repeats an old percentage, high or low: a point that far from both
// neighbours is dropped, up to strayRun high ones in a row too, and a fall whose
// readings jump back to the old level is none.
func (w *meterWindow) passes() []meterPass {
	var points []meterPoint
	for i := 0; i < len(w.points); i++ {
		p := w.points[i]
		if run := w.strayHigh(points, i); run > 0 {
			i += run - 1
			continue
		}
		if len(points) > 0 && i+1 < len(w.points) {
			before, after := points[len(points)-1].pct, w.points[i+1].pct
			if after >= before && before-p.pct >= clearDrop && after-p.pct >= clearDrop {
				continue
			}
		}
		points = append(points, p)
	}
	var passes []meterPass
	for i, p := range points {
		if i == 0 {
			passes = append(passes, meterPass{points: []meterPoint{p}})
			continue
		}
		pass := &passes[len(passes)-1]
		high := pass.points[len(pass.points)-1].pct
		switch {
		case p.pct > high:
			pass.points = append(pass.points, p)
		case high-p.pct >= clearDrop:
			if cleared, unsure := clearedAt(points[i:], high); cleared {
				passes = append(passes, meterPass{points: []meterPoint{p}, unsure: unsure})
			}
		}
	}
	return passes
}

// strayHigh is how many points from i on are old high values: at most strayRun,
// each clearDrop above both the last point kept and the one that follows them,
// which goes on from the last kept.
func (w *meterWindow) strayHigh(kept []meterPoint, i int) int {
	if len(kept) == 0 {
		return 0
	}
	before, lowest := kept[len(kept)-1].pct, math.Inf(1)
	for run := 1; run <= strayRun && i+run < len(w.points); run++ {
		lowest = min(lowest, w.points[i+run-1].pct)
		if lowest-before < clearDrop {
			return 0
		}
		if after := w.points[i+run].pct; after >= before && lowest-after >= clearDrop {
			return run
		}
	}
	return 0
}

// clearedAt judges the fall that opens rest, from high.
func clearedAt(rest []meterPoint, high float64) (cleared, unsure bool) {
	top, climbed := rest[0].pct, 1
	for _, p := range rest[1:] {
		if p.pct >= high {
			return climbed >= clearClimb && p.pct-top < clearDrop, false
		}
		if p.pct > top {
			top = p.pct
			climbed++
		}
	}
	unsure = climbed < clearClimb
	return !unsure || rest[0].pct < clearStart, unsure
}

// Gap is one thing a weekly-limit figure lacks. Low marks one that makes the
// figures read low by an amount nothing here can tell.
type Gap struct {
	Text string `json:"text"`
	Low  bool   `json:"low,omitempty"`
}

// Usage is what one machine knows of its accounts' spend and weekly meters:
// the input of the weekly-limit topic and the content of a usage export.
type Usage struct {
	Host     string
	Since    int64 // Unix ms of the store's first request; 0 with none
	From     int64 // Unix ms the spends start at
	Written  int64 // Unix ms the store was read
	Spends   []Spend
	Readings []MeterReading
	Gaps     []Gap
	// OMP: the machine's callmeter counts omp's chats too; an older one does not.
	OMP bool
}

// weeklyMeter is the meter over every model's week. A model's own weekly meter
// (seven_day_{model}, weekly_scoped:{model}) is another one.
const weeklyMeter = "seven_day"

// LoadUsage reads the store's usage after since. host names this machine.
func LoadUsage(ctx context.Context, store *callmeter.Store, host string, since time.Time) (*Usage, error) {
	if !store.SchemaComplete() {
		return nil, fmt.Errorf("callmeter report: the store's schema is incomplete: %w", store.SchemaError())
	}
	usage := &Usage{Host: hostLabel(host), From: since.UnixMilli(), Written: clock.Real.Now().UnixMilli(), OMP: true}
	// omp's chats are read from their files however old, so they never tell
	// since when Claude Code's are recorded; alone, they do say how far back.
	var first sql.NullInt64
	if err := store.DB().QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT MIN(ts) FROM requests WHERE session_id IS NULL OR session_id NOT IN (`+ompSessions+`)), MIN(ts)) FROM requests`).Scan(&first); err != nil {
		return nil, fmt.Errorf("callmeter report: read the first request's time: %w", err)
	}
	usage.Since = first.Int64
	var err error
	var other outside
	if usage.Spends, other, err = loadSpends(ctx, store, spendQuery{From: since.UnixMilli()}); err != nil {
		return nil, err
	}
	if other.requests > 0 {
		usage.Gaps = append(usage.Gaps, Gap{Text: fmt.Sprintf("%d requests worth %s went through another provider or an API key (Bedrock, Vertex, …), or omp named no account for them: "+
			"they spend no weekly limit told here and are left out; the `cost` topic has them", other.requests, dollars(float64(other.micros)/1e6))})
	}
	notes, err := recordingNotes(ctx, store, Filter{Since: since})
	if err != nil {
		return nil, err
	}
	for _, note := range notes {
		usage.Gaps = append(usage.Gaps, Gap{Text: note})
	}
	usage.Readings, err = loadReadings(ctx, store, "m.meter = ? AND m.resets_at > ?", []any{weeklyMeter, since.UnixMilli()})
	for i := range usage.Readings {
		m := &usage.Readings[i]
		if m.Seat != "" {
			m.Seat = seatName(m.Seat)
		}
		m.Host = hostLabel(m.Host)
	}
	return usage, err
}

// seatName is a seat's directory name; an omp home, always named agent, is
// `omp`, or `omp {profile}`.
func seatName(dir string) string {
	base, parent := filepath.Base(dir), filepath.Dir(dir)
	if base != "agent" {
		return base
	}
	if filepath.Base(filepath.Dir(parent)) == "profiles" {
		return "omp " + filepath.Base(parent)
	}
	return "omp"
}

// hostLabel is a host name's first label: the rest changes with the network.
func hostLabel(host string) string {
	label, _, _ := strings.Cut(strings.ToLower(host), ".")
	return label
}

// exportFormat is the version an export opens with.
const exportFormat = 1

// exportLine is one line of a usage export: the head, one row, or the end with
// the count of rows before it, whose absence is a cut-off export.
type exportLine struct {
	Format  int           `json:"callmeter_usage,omitempty"`
	Host    string        `json:"host,omitempty"`
	Since   int64         `json:"since,omitempty"`
	From    int64         `json:"from,omitempty"`
	Written int64         `json:"written,omitempty"`
	OMP     bool          `json:"omp,omitempty"`
	Spend   *Spend        `json:"spend,omitempty"`
	Reading *MeterReading `json:"reading,omitempty"`
	Gap     *Gap          `json:"gap,omitempty"`
	End     *int          `json:"end,omitempty"`
}

// Export writes the usage as JSON lines another machine's report reads.
func (u *Usage) Export(w io.Writer) error {
	buffered := bufio.NewWriter(w)
	encoder := json.NewEncoder(buffered)
	rows := 0
	put := func(line exportLine) error {
		rows++
		return encoder.Encode(line)
	}
	err := encoder.Encode(exportLine{Format: exportFormat, Host: u.Host, Since: u.Since, From: u.From, Written: u.Written, OMP: u.OMP})
	for i := 0; i < len(u.Spends) && err == nil; i++ {
		spend := u.Spends[i]
		if !spend.Unpriced {
			spend.Model = ""
		}
		err = put(exportLine{Spend: &spend})
	}
	for i := 0; i < len(u.Readings) && err == nil; i++ {
		err = put(exportLine{Reading: &u.Readings[i]})
	}
	for i := 0; i < len(u.Gaps) && err == nil; i++ {
		err = put(exportLine{Gap: &u.Gaps[i]})
	}
	if err == nil {
		err = encoder.Encode(exportLine{End: &rows})
	}
	if err = errors.Join(err, buffered.Flush()); err != nil {
		return fmt.Errorf("callmeter report: write the usage export: %w", err)
	}
	return nil
}

// ReadExport reads what Export wrote; one that is cut off is an error, never a
// smaller usage.
func ReadExport(r io.Reader) (*Usage, error) {
	decoder := json.NewDecoder(bufio.NewReader(r))
	var head exportLine
	if err := decoder.Decode(&head); err != nil || head.Format == 0 {
		return nil, errors.New("not a callmeter usage export")
	}
	if head.Format != exportFormat {
		return nil, fmt.Errorf("usage export format %d, this callmeter reads %d: bring both machines to one version", head.Format, exportFormat)
	}
	usage := &Usage{Host: head.Host, Since: head.Since, From: head.From, Written: head.Written, OMP: head.OMP}
	for rows := 0; ; rows++ {
		var line exportLine
		if err := decoder.Decode(&line); err != nil {
			return nil, fmt.Errorf("the usage export breaks off after %d rows: %w", rows, err)
		}
		switch {
		case line.End != nil:
			if *line.End != rows {
				return nil, fmt.Errorf("the usage export holds %d rows, its end says %d", rows, *line.End)
			}
			return usage, nil
		case line.Spend != nil:
			usage.Spends = append(usage.Spends, *line.Spend)
		case line.Reading != nil:
			usage.Readings = append(usage.Readings, *line.Reading)
		case line.Gap != nil:
			usage.Gaps = append(usage.Gaps, *line.Gap)
		}
	}
}

// mergeSpends joins every machine's spends, a request that reached more than
// one store counted once: it takes a recorded account over an inferred one, and
// a known price over none, from whichever copy holds it.
func mergeSpends(usages []*Usage) []Spend {
	var merged []Spend
	index := map[string]int{}
	named := func(s Spend) int {
		switch {
		case s.Account == "":
			return 0
		case s.Inferred:
			return 1
		}
		return 2
	}
	for _, usage := range usages {
		for _, s := range usage.Spends {
			i, known := index[s.ID]
			if !known {
				index[s.ID] = len(merged)
				merged = append(merged, s)
				continue
			}
			m := &merged[i]
			if named(s) > named(*m) {
				m.Account, m.Inferred = s.Account, s.Inferred
			}
			if unpriced := m.Pending || m.Unpriced; unpriced && !s.Pending && (m.Pending || !s.Unpriced) {
				m.TS, m.Micros, m.Model, m.Unpriced, m.Pending = s.TS, s.Micros, s.Model, s.Unpriced, false
			}
			m.Unhooked = m.Unhooked && s.Unhooked
		}
	}
	return merged
}
