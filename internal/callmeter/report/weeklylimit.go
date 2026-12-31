package report

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// WeeklyLimitInput is what the CLI gathered for the weekly-limit topic: this
// machine's usage first, then every other machine's, and what could not be read.
type WeeklyLimitInput struct {
	Now    time.Time
	Usages []*Usage
	Gaps   []Gap
}

const (
	// minClimb is the fewest percentage points a limit is measured over: a
	// percentage is a whole number, so ten points already leave 10 % either way.
	minClimb = 10
	// minWeekClimb is the same for a week that counts towards the usual limit.
	minWeekClimb = 20
	// A stall is a stretch whose spend is worth at least stallExcess points
	// more than the meter moved, and stallRatio times its move: the meter was
	// cleared inside it with no reading to show the fall.
	stallExcess, stallRatio = 10, 4
	// minStretches is how many stretches of minClimb points the ordinary rate
	// needs before a stall can be told from it.
	minStretches = 3
	// maxSpread is how many times the dollars per point of the lower quarter of
	// stretches the upper quarter's may be. A doubled limit and rounding stay
	// under it; spend of a machine that is not counted does not.
	maxSpread = 4
	// rateChange is the ratio between the dollars per point of two parts of a
	// climb that makes them two rates.
	rateChange = 1.5
	// lateStart is how late into a week a store may begin and still hold it.
	lateStart = 12 * time.Hour
)

// LimitRange is a full week's limit in dollars and the range the meter's whole
// percentages allow.
type LimitRange struct {
	USD  float64 `json:"usd"`
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// LimitSegment is a part of a week with one start and one rate. Limit is nil
// when its climb is too small to measure.
type LimitSegment struct {
	Start   string      `json:"start"` // "week", "reset", "unsure reset", "stall" or "rate"
	From    time.Time   `json:"from"`
	To      time.Time   `json:"to"`
	FromPct float64     `json:"from_percentage"`
	ToPct   float64     `json:"to_percentage"`
	USD     float64     `json:"usd"`
	Limit   *LimitRange `json:"limit,omitempty"`
}

// LimitWeek is one past week: its limit, or why it is left out.
type LimitWeek struct {
	ResetsAt time.Time   `json:"resets_at"`
	Limit    *LimitRange `json:"limit,omitempty"`
	LeftOut  string      `json:"left_out,omitempty"`
}

// LimitNow is the week that is running.
type LimitNow struct {
	ResetsAt    time.Time      `json:"resets_at"`
	AsOf        time.Time      `json:"as_of"`
	UsedPct     float64        `json:"used_percentage"`
	USD         float64        `json:"usd"`
	SinceUSD    float64        `json:"since_reading_usd"` // the part of USD spent after AsOf
	UnhookedUSD float64        `json:"unhooked_usd"`
	Segments    []LimitSegment `json:"segments"`
	TimesUsual  *float64       `json:"times_usual,omitempty"`
	LeftUSD     *float64       `json:"left_usd,omitempty"`
	LeftAt      string         `json:"left_at,omitempty"` // the rate LeftUSD stands on: "present" or "usual"
}

// AccountLimit is one account's answer.
type AccountLimit struct {
	Account  string      `json:"account"`  // the id's first eight characters
	Provider string      `json:"provider"` // whose account it is: "claude" or "chatgpt"
	Seats    []string    `json:"seats"`
	Usual    *LimitRange `json:"usual,omitempty"` // the median week; Low and High the lowest and highest
	Weeks    []LimitWeek `json:"weeks"`
	Now      *LimitNow   `json:"now,omitempty"`
	Floor    bool        `json:"floor"` // spend is known to be missing: the true limits are higher
}

// WeeklyLimit estimates each account's hidden weekly limit in API list
// dollars: the median of the past weeks whose meter ran undisturbed, the
// running week beside it, and every gap that makes them wrong. Its rows are
// one line per fact, ACCOUNT, WHAT, VALUE; --json adds the numbers.
func WeeklyLimit(_ context.Context, _ *callmeter.Store, f Filter, nameOf NameOf) (*Table, error) {
	in := f.WeeklyLimit
	if in == nil {
		return nil, fmt.Errorf("callmeter report: weekly-limit was given no usage")
	}
	t := &Table{
		Title:  f.title("weekly-limit", newNames(nameOf)) + " · times UTC",
		Header: []string{"ACCOUNT", "WHAT", "VALUE"},
		Empty: "callmeter: no weekly meter readings; put `callmeter meter` in the status line command to record them, " +
			"or bring past ones in with `callmeter import-readings`",
	}
	accounts, gaps := estimateWeekly(in, f.Since)
	if slices.ContainsFunc(in.Usages, func(u *Usage) bool { return len(u.Readings) > 0 }) {
		t.Empty = "callmeter: no week that can be told lies whole in the time read; ask for more with --since"
	}
	if len(accounts) > f.limit() {
		t.Notes = append(t.Notes, fmt.Sprintf("%d more accounts not shown: raise --limit", len(accounts)-f.limit()))
		accounts = accounts[:f.limit()]
	}
	for _, account := range accounts {
		t.Rows = append(t.Rows, account.rows()...)
	}
	for _, gap := range gaps {
		t.Notes = append(t.Notes, gap.Text)
	}
	t.Detail = struct {
		Accounts []AccountLimit `json:"accounts"`
		Gaps     []Gap          `json:"gaps"`
	}{accounts, gaps}
	return t, nil
}

func estimateWeekly(in *WeeklyLimitInput, since time.Time) (accounts []AccountLimit, gaps []Gap) {
	gaps = append(gaps, in.Gaps...)
	spends := mergeSpends(in.Usages)
	var readings []MeterReading
	hosts, missing := []string{}, []string{}
	for i, usage := range in.Usages {
		if !slices.Contains(hosts, usage.Host) {
			hosts = append(hosts, usage.Host)
		}
		readings = append(readings, usage.Readings...)
		for _, gap := range usage.Gaps {
			if i > 0 { // the first is this machine
				gap.Text = usage.Host + ": " + gap.Text
			}
			gaps = append(gaps, gap)
		}
		if !usage.OMP {
			gaps = append(gaps, Gap{usage.Host + ": its callmeter is older than this one and counts no omp chat: update it there if omp runs on it", false})
		}
	}
	nameless := 0
	seats := map[string][]string{}
	chatGPT := map[string]bool{} // the accounts that are ChatGPT's
	for _, m := range readings {
		if m.Host != "" && !slices.Contains(hosts, m.Host) && !slices.Contains(missing, m.Host) {
			missing = append(missing, m.Host)
		}
		if m.Account == "" {
			nameless++
		} else if m.Seat != "" && !slices.Contains(seats[m.Account], m.Seat) {
			seats[m.Account] = append(seats[m.Account], m.Seat)
		}
		if callmeter.IsChatGPTTier(m.Tier) {
			chatGPT[m.Account] = true
		}
	}
	for _, host := range missing {
		gaps = append(gaps, Gap{fmt.Sprintf("host %s sent meter readings but its spend is not counted: name it as `weekly-limit {ssh name}`", host), true})
	}
	if nameless > 0 {
		gaps = append(gaps, Gap{fmt.Sprintf("%d weekly readings name no account and are left out", nameless), false})
	}
	readings = slices.DeleteFunc(readings, func(m MeterReading) bool { return m.Account == "" })
	low := slices.ContainsFunc(gaps, func(g Gap) bool { return g.Low })
	gaps = append(gaps, spendGaps(spends)...)
	// Accounts with a request that carries no dollars; the family's own name
	// with a request of no account, which may be any of that family's.
	uncounted := map[string]bool{}
	for _, s := range spends {
		switch {
		case s.Account == "":
			uncounted[s.family()] = true
		case s.Pending || s.Unpriced:
			uncounted[s.Account] = true
		}
		if s.ChatGPT && s.Account != "" {
			chatGPT[s.Account] = true
		}
	}

	byAccount := map[string][]Spend{}
	for _, s := range spends {
		byAccount[s.Account] = append(byAccount[s.Account], s)
	}
	windows, early := map[string][]*meterWindow{}, map[string]bool{}
	var order []string
	for _, w := range meterWindows(readings) {
		if w.start() < since.UnixMilli() {
			early[w.account] = true
			continue // its first days lie before the spend that was read
		}
		if windows[w.account] == nil {
			order = append(order, w.account)
		}
		windows[w.account] = append(windows[w.account], w)
	}
	for account := range byAccount {
		if account != "" && windows[account] == nil && !early[account] {
			gaps = append(gaps, Gap{fmt.Sprintf("account %s has spend but no weekly meter reading: no limit can be told", shortAccount(account)), false})
		}
	}
	for account := range early {
		if windows[account] == nil {
			gaps = append(gaps, Gap{fmt.Sprintf("account %s: every week it has readings of began before %s, where the time read starts: give two weeks or more with --since, or keep more days in retention_days", shortAccount(account), stampText(since)), false})
		}
	}
	slices.SortFunc(order, func(a, b string) int { // Claude's first
		if chatGPT[a] != chatGPT[b] {
			if chatGPT[b] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	slices.SortFunc(gaps[len(in.Gaps):], func(a, b Gap) int { return strings.Compare(a.Text, b.Text) })
	for _, account := range order {
		a := accountWeeks{now: in.Now, windows: windows[account], all: newSpendLine(byAccount[account], func(Spend) bool { return true }),
			unhooked: newSpendLine(byAccount[account], func(s Spend) bool { return s.Unhooked })}
		for _, usage := range in.Usages {
			if slices.ContainsFunc(usage.Spends, func(s Spend) bool { return s.Account == account && !s.Unhooked }) {
				a.sources = append(a.sources, usage)
			}
		}
		result := a.estimate()
		result.Provider = claudeFamily
		if chatGPT[account] {
			result.Provider = chatGPTFamily
		}
		result.Account, result.Seats, result.Floor = shortAccount(account), seats[account], low || uncounted[account] || uncounted[result.Provider]
		sort.Strings(result.Seats)
		for _, text := range a.unseen {
			result.Floor = true
			gaps = append(gaps, Gap{fmt.Sprintf("account %s: %s", result.Account, text), true})
		}
		switch {
		case a.apart:
			result.Floor = true
			gaps = append(gaps, Gap{fmt.Sprintf("account %s: its meter and its counted spend do not rise together: part of its use is not counted (another machine, %s), and a meter cleared mid-week cannot be told", result.Account, elsewhere[result.Provider]), true})
		case !a.judged:
			gaps = append(gaps, Gap{fmt.Sprintf("account %s has too few readings to tell a meter cleared mid-week from heavy use", result.Account), false})
		}
		accounts = append(accounts, result)
	}
	if len(hosts) > 0 {
		unseen := elsewhere[claudeFamily]
		if slices.ContainsFunc(accounts, func(a AccountLimit) bool { return a.Provider == chatGPTFamily }) {
			unseen += ", " + elsewhere[chatGPTFamily]
		}
		gaps = append(gaps, Gap{"counted: Claude Code and omp on " + strings.Join(hosts, ", ") +
			"; use on any other machine or on " + unseen + " fills the meter unseen, so name each machine you use", false})
	}
	return accounts, gaps
}

// elsewhere is where an account can be used with nothing of it counted.
var elsewhere = map[string]string{claudeFamily: "claude.ai", chatGPTFamily: "chatgpt.com or in Codex"}

// spendGaps names the requests whose dollars or account are unknown.
func spendGaps(spends []Spend) (gaps []Gap) {
	var pending, unpriced, inferred, nameless int
	var lost, given int64
	models := map[string]bool{}
	for _, s := range spends {
		switch {
		case s.Pending:
			pending++
		case s.Unpriced:
			unpriced++
			if s.Model != "" {
				models[s.Model] = true
			}
		}
		if s.Inferred {
			inferred++
			given += s.Micros
		}
		if s.Account == "" {
			nameless++
			lost += s.Micros
		}
	}
	if pending > 0 {
		gaps = append(gaps, Gap{fmt.Sprintf("%d requests are still pending and carry no cost: the figures are a floor", pending), true})
	}
	if unpriced > 0 {
		names := make([]string, 0, len(models))
		for name := range models {
			names = append(names, name)
		}
		sort.Strings(names)
		which := ""
		if len(names) > 0 {
			which = " (" + strings.Join(names, ", ") + ")"
		}
		gaps = append(gaps, Gap{fmt.Sprintf("%d requests have no price%s: the figures are a floor", unpriced, which), true})
	}
	if nameless > 0 {
		gaps = append(gaps, Gap{fmt.Sprintf("%d requests worth %s belong to no known account: the figures are a floor", nameless, dollars(float64(lost)/1e6)), true})
	}
	if inferred > 0 {
		gaps = append(gaps, Gap{fmt.Sprintf("%d requests worth %s hold no account and were given the usual one of their chat or seat", inferred, dollars(float64(given)/1e6)), false})
	}
	return gaps
}

// accountWeeks is one account's weekly windows and its spend.
type accountWeeks struct {
	now           time.Time
	windows       []*meterWindow // newest first
	all, unhooked spendLine
	sources       []*Usage // the machines whose hooks recorded the account
	ordinary      float64  // the median micros per point; 0 when judged is false
	judged        bool
	apart         bool     // the stretches' rates lie too far apart to know the ordinary one
	unseen        []string // what of the running week's spend is known to be missing
}

// stretch is a segment while it is measured.
type stretch struct {
	start  string
	points []meterPoint
}

func (s stretch) climb() float64 { return s.points[len(s.points)-1].pct - s.points[0].pct }

func (a *accountWeeks) spent(from, to int64) float64 {
	micros, _ := a.all.between(from, to)
	return float64(micros)
}

// climbs are the window's passes as stretches; the first opens at the window's
// start with nothing used.
func climbs(w *meterWindow) []stretch {
	var out []stretch
	for i, pass := range w.passes() {
		s := stretch{start: "reset", points: pass.points}
		if pass.unsure {
			s.start = "unsure reset"
		}
		if i == 0 {
			s = stretch{start: "week", points: append([]meterPoint{{w.start(), 0}}, pass.points...)}
		}
		out = append(out, s)
	}
	return out
}

func (a *accountWeeks) estimate() AccountLimit {
	var rates []float64
	for _, w := range a.windows {
		for _, s := range climbs(w) {
			from := s.points[0]
			for _, p := range s.points[1:] {
				if p.pct-from.pct >= minClimb {
					rates = append(rates, a.spent(from.ts, p.ts)/(p.pct-from.pct))
					from = p
				}
			}
		}
	}
	if len(rates) >= minStretches {
		quarter := len(rates) / 4
		slices.Sort(rates)
		if a.apart = rates[len(rates)-1-quarter] > maxSpread*rates[quarter]; !a.apart {
			a.judged, a.ordinary = true, median(rates)
		}
	}
	// An early reset can name a new reset time while the old one lies ahead, and
	// a stray reading any: the running week is the one read last.
	var current *meterWindow
	for _, w := range a.windows {
		if w.resets > a.now.UnixMilli() && (current == nil || w.lastRead() > current.lastRead()) {
			current = w
		}
	}
	out := AccountLimit{Weeks: []LimitWeek{}}
	var limits []float64
	for _, w := range a.windows {
		segments := a.segments(w)
		if w.resets > a.now.UnixMilli() {
			if w == current {
				out.Now = a.running(w, segments)
			} else {
				out.Weeks = append(out.Weeks, LimitWeek{ResetsAt: stamp(w.resets), LeftOut: "a later reading names another reset time"})
			}
			continue
		}
		week := LimitWeek{ResetsAt: stamp(w.resets)}
		if week.LeftOut = a.leftOut(w, segments); week.LeftOut == "" {
			week.Limit = segments[0].Limit
			limits = append(limits, week.Limit.USD)
		}
		out.Weeks = append(out.Weeks, week)
	}
	switch len(limits) {
	case 0:
	case 1:
		for _, week := range out.Weeks {
			if week.Limit != nil {
				out.Usual = week.Limit
			}
		}
	default:
		out.Usual = &LimitRange{USD: median(limits), Low: slices.Min(limits), High: slices.Max(limits)}
	}
	if out.Now != nil {
		out.Now.compare(out.Usual)
	}
	return out
}

// segments cuts the window where its meter was cleared, seen as a fall or as a
// stall, and where the dollars per point changed.
func (a *accountWeeks) segments(w *meterWindow) []LimitSegment {
	var out []LimitSegment
	for _, climb := range climbs(w) {
		for _, part := range a.cutStalls(climb) {
			for _, s := range a.cutRates(part) {
				first, last := s.points[0], s.points[len(s.points)-1]
				spent := a.spent(first.ts, last.ts)
				out = append(out, LimitSegment{Start: s.start, From: stamp(first.ts), To: stamp(last.ts), FromPct: first.pct,
					ToPct: last.pct, USD: spent / 1e6, Limit: limitOf(spent/1e6, s.climb())})
			}
		}
	}
	return out
}

func (a *accountWeeks) cutStalls(climb stretch) []stretch {
	parts := []stretch{{start: climb.start, points: climb.points[:1]}}
	for i, p := range climb.points[1:] {
		before := climb.points[i]
		if rise := p.pct - before.pct; a.ordinary > 0 {
			if worth := a.spent(before.ts, p.ts) / a.ordinary; worth-rise >= stallExcess && worth >= stallRatio*max(rise, 1) {
				parts = append(parts, stretch{start: "stall", points: []meterPoint{p}})
				continue
			}
		}
		part := &parts[len(parts)-1]
		part.points = append(slices.Clip(part.points), p)
	}
	return parts
}

// cutRates cuts a climb at the reading that parts its two most different
// rates, then each side again, while the two are rateChange apart beyond what
// whole percentages allow.
func (a *accountWeeks) cutRates(s stretch) []stretch {
	first, last := s.points[0], s.points[len(s.points)-1]
	best, bestScore := 0, 0.0
	for k := 1; k < len(s.points)-1; k++ {
		p := s.points[k]
		rise, rest := p.pct-first.pct, last.pct-p.pct
		if rise < minClimb || rest < minClimb {
			continue
		}
		before, after := a.spent(first.ts, p.ts), a.spent(p.ts, last.ts)
		ratio := math.Max(before, 1) / rise / (math.Max(after, 1) / rest)
		lowBefore, highBefore := before/(rise+1), before/(rise-1)
		lowAfter, highAfter := after/(rest+1), after/(rest-1)
		if math.Max(ratio, 1/ratio) < rateChange || (lowBefore <= highAfter && lowAfter <= highBefore) {
			continue
		}
		if score := rise * rest / (rise + rest) * math.Pow(math.Log(ratio), 2); score > bestScore {
			best, bestScore = k, score
		}
	}
	if best == 0 {
		return []stretch{s}
	}
	return append(a.cutRates(stretch{s.start, s.points[:best+1]}), a.cutRates(stretch{"rate", s.points[best:]})...)
}

// limitOf is the full week's limit of usd spent over climb points: each end is
// a whole percentage, so the true climb lies within a point of it. nil under
// minClimb, and with nothing spent: that use was not counted.
func limitOf(usd, climb float64) *LimitRange {
	if climb < minClimb || usd <= 0 {
		return nil
	}
	return &LimitRange{USD: 100 * usd / climb, Low: 100 * usd / (climb + 1), High: 100 * usd / (climb - 1)}
}

// leftOut says why a past week does not count towards the usual limit.
func (a *accountWeeks) leftOut(w *meterWindow, segments []LimitSegment) string {
	for _, source := range a.sources {
		if source.Since > w.start()+lateStart.Milliseconds() {
			return fmt.Sprintf("callmeter on %s recorded nothing before %s", source.Host, stampText(stamp(source.Since)))
		}
	}
	for _, other := range a.windows {
		if other == w || w.start() >= other.resets || other.start() >= w.resets {
			continue
		}
		if len(other.points) == len(w.points) && other.resets > w.resets {
			return "its readings overlap the week to " + stampText(stamp(other.resets)) + ", which is the newer"
		}
		if len(other.points) > len(w.points) {
			return "its readings overlap the week to " + stampText(stamp(other.resets)) + ", which has more of them"
		}
	}
	for _, s := range segments[1:] {
		switch s.Start {
		case "reset", "unsure reset":
			return "the meter was reset by " + stampText(s.From)
		case "stall":
			return fmt.Sprintf("the meter stalled at %s under heavy spend until %s: it was likely reset", percentText(s.FromPct), stampText(s.From))
		}
	}
	if len(segments) > 1 {
		return "the dollars per point changed at " + stampText(segments[1].From)
	}
	if climb := segments[0].ToPct; climb < minWeekClimb {
		return fmt.Sprintf("too few points: the last reading was %s, %d%% is needed", percentText(climb), minWeekClimb)
	}
	if segments[0].USD == 0 {
		return "no spend is recorded for it"
	}
	if a.apart {
		return "part of the account's use is not counted"
	}
	return ""
}

func (a *accountWeeks) running(w *meterWindow, segments []LimitSegment) *LimitNow {
	last := segments[len(segments)-1]
	now := &LimitNow{ResetsAt: stamp(w.resets), AsOf: last.To, UsedPct: last.ToPct, Segments: segments}
	for _, source := range a.sources {
		if source.Since > w.start()+lateStart.Milliseconds() {
			a.unseen = append(a.unseen, fmt.Sprintf("callmeter on %s recorded nothing before %s: this week's use before it is not counted", source.Host, stampText(stamp(source.Since))))
		}
	}
	if slices.ContainsFunc(segments, func(s LimitSegment) bool { return s.USD == 0 && s.ToPct-s.FromPct >= minClimb }) {
		a.unseen = append(a.unseen, "its meter rose this week with no spend counted for it: that use was on another machine, or outside Claude Code and omp")
	}
	now.SinceUSD = a.spent(last.To.UnixMilli(), a.now.UnixMilli()) / 1e6
	now.USD = a.spent(w.start(), a.now.UnixMilli()) / 1e6
	unhooked, _ := a.unhooked.between(w.start(), a.now.UnixMilli())
	now.UnhookedUSD = float64(unhooked) / 1e6
	return now
}

// compare sets the running week beside the usual one. What is left is what the
// last reading left, less what was spent since.
func (n *LimitNow) compare(usual *LimitRange) {
	limit := n.Segments[len(n.Segments)-1].Limit
	if limit != nil && usual != nil && usual.USD > 0 {
		times := limit.USD / usual.USD
		n.TimesUsual = &times
	}
	n.LeftAt = "present"
	if limit == nil {
		limit, n.LeftAt = usual, "usual"
	}
	if limit == nil {
		n.LeftAt = ""
		return
	}
	left := max(max(100-n.UsedPct, 0)/100*limit.USD-n.SinceUSD, 0)
	n.LeftUSD = &left
}

// rows are the account's lines, its name on the first alone.
func (a AccountLimit) rows() [][]string {
	atLeast := ""
	if a.Floor {
		atLeast = "at least "
	}
	name := a.Account
	if a.Provider == chatGPTFamily {
		name = "ChatGPT " + name
	}
	if len(a.Seats) > 0 {
		name += " (" + strings.Join(a.Seats, ", ") + ")"
	}
	var rows [][]string
	add := func(what, value string) {
		rows = append(rows, []string{name, what, value})
		name = ""
	}
	if a.Provider == chatGPTFamily {
		add("dollars", "OpenAI's API list prices: what the same use would cost there, never a bill of the subscription")
	}
	used, leftOut := 0, []LimitWeek{}
	for _, week := range a.Weeks {
		if week.Limit != nil {
			used++
		} else {
			leftOut = append(leftOut, week)
		}
	}
	switch {
	case a.Usual == nil:
		add("usual limit", fmt.Sprintf("not known: no undisturbed past week among %d", len(a.Weeks)))
	default:
		add("usual limit", fmt.Sprintf("%s%s a week, range %s to %s, from %s", atLeast, dollars(a.Usual.USD), dollars(a.Usual.Low),
			dollars(a.Usual.High), counted(used, "week")))
	}
	if a.Now == nil {
		add("this week", "no reading of the running week")
	} else {
		n := a.Now
		week := fmt.Sprintf("%s used at %s, resets %s", percentText(n.UsedPct), stampText(n.AsOf), stampText(n.ResetsAt))
		if last := len(n.Segments) - 1; n.Segments[last].Start == "unsure reset" {
			week += fmt.Sprintf(" (after a fall from %s that may be a reset)", percentText(n.Segments[last-1].ToPct))
		}
		add("this week", week)
		spent := atLeast + dollars(n.USD) + " so far"
		if n.UnhookedUSD > 0 {
			spent += fmt.Sprintf(", %s of it in chats the hooks did not record", dollars(n.UnhookedUSD))
		}
		add("spent", spent)
		for i, s := range n.Segments {
			what := "limit now"
			if i < len(n.Segments)-1 {
				what = "earlier"
			}
			add(what, s.text(atLeast))
		}
		if n.TimesUsual != nil {
			aside := ""
			if a.Floor { // the missing use may lie in either
				aside = ", uncounted use aside"
			}
			add("against usual", fmt.Sprintf("%.2fx the usual limit%s", *n.TimesUsual, aside))
		}
		if n.LeftUSD != nil {
			add("left", fmt.Sprintf("%sabout %s at the %s rate", atLeast, dollars(*n.LeftUSD), n.LeftAt))
		}
	}
	for _, week := range leftOut {
		add("week left out", fmt.Sprintf("to %s: %s", stampText(week.ResetsAt), week.LeftOut))
	}
	return rows
}

// segmentStart says in words what opened a segment.
var segmentStart = map[string]string{
	"week": "since the week began", "reset": "since the meter was reset", "stall": "since a likely reset the readings missed",
	"unsure reset": "since a fall that may be a reset", "rate": "since the dollars per point changed",
}

func (s LimitSegment) text(atLeast string) string {
	where := fmt.Sprintf("%s to %s, %s to %s, %s (%s)", percentText(s.FromPct), percentText(s.ToPct), stampText(s.From), stampText(s.To),
		dollars(s.USD), segmentStart[s.Start])
	if s.Limit == nil && s.ToPct-s.FromPct >= minClimb {
		return "no spend is counted for it: " + where
	}
	if s.Limit == nil {
		return fmt.Sprintf("too few points to tell: %s of the %d needed, %s", percentCell(s.ToPct-s.FromPct), minClimb, where)
	}
	return fmt.Sprintf("%s%s a week, range %s to %s, from %s", atLeast, dollars(s.Limit.USD), dollars(s.Limit.Low), dollars(s.Limit.High), where)
}

func median(values []float64) float64 {
	sorted := slices.Sorted(slices.Values(values))
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

func stamp(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func stampText(t time.Time) string { return t.Format("2006-01-02 15:04") }

func percentText(p float64) string { return percentCell(p) + "%" }

func counted(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// dollars is an amount with its thousands parted, cents only under $10.
func dollars(usd float64) string {
	if usd < 10 {
		return fmt.Sprintf("$%.2f", usd)
	}
	digits := fmt.Sprintf("%.0f", usd)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return "$" + digits
}
