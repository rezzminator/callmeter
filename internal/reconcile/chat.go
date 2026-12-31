package reconcile

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/command"
	"github.com/rezzminator/callmeter/internal/pluginlog"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// The three verdicts of one chat.
const (
	VerdictEqual      = "equal"
	VerdictDiffers    = "differs"
	VerdictUnknowable = "unknowable"
)

// errNoChat is a --session id the store holds no row of.
var errNoChat = errors.New("the store has no such chat")

type chat struct {
	id, transcriptPath string
	firstTS            int64
	live               bool // a hook ran within the quiet window
	omp                bool
}

// Command runs `callmeter reconcile`: --session {id} compares one chat,
// --sample N a random sample of chats quiet for an hour, whose counts it
// stores under home for the report and doctor. The store at db is only read.
// It returns 0 when it could look, whatever it found, 2 on wrong usage, else 1.
func Command(ctx context.Context, args []string, db, home string, now time.Time, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	flags.SetOutput(stderr)
	session := flags.String("session", "", "compare one chat, by its session id")
	sample := flags.Int("sample", 0, "compare this many chats picked at random among those quiet for an hour")
	seed := flags.Int64("seed", 0, "the sample's seed (default: from the clock)")
	projects := flags.String("projects", "", "comma-separated Claude Code projects dirs (default: ~/.claude/projects and every recorded seat's)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 || (*session == "") == (*sample <= 0) {
		command.Say(stderr, "%s", "usage: callmeter reconcile --session {id} | --sample {n} [--seed {s}]")
		return 2
	}
	if *seed == 0 {
		*seed = now.UnixNano()
	}
	var dirs []string
	for _, p := range strings.Split(*projects, ",") {
		if p = strings.TrimSpace(p); p != "" {
			dirs = append(dirs, p)
		}
	}
	result, err := compareChats(ctx, db, dirs, *session, *sample, *seed, now, stdout)
	if err != nil {
		command.Say(stderr, "reconcile: %v", err)
		logFailed(ctx, err)
		return 1
	}
	if *session != "" {
		return 0
	}
	fmt.Fprintf(stdout, "reconcile: seed %d, chats %d: %d equal, %d differs, %d unknowable\n",
		result.Seed, result.Equal+result.Differ+result.Unknowable, result.Equal, result.Differ, result.Unknowable)
	if result.Compared == 0 {
		// Nothing was compared: the last real result stays the stored one.
		command.Say(stderr, "%s", "reconcile: no chat could be compared: nothing was checked")
		return 1
	}
	if err := selfcheck.Write(selfcheck.ReconcilePath(home), result); err != nil {
		command.Say(stderr, "reconcile: %v", err)
		logFailed(ctx, err)
		return 1
	}
	return 0
}

// compareChats compares the chat session names, or n sampled ones, printing
// one line per chat.
func compareChats(ctx context.Context, path string, projects []string, session string, n int, seed int64, now time.Time, stdout io.Writer) (result selfcheck.Reconcile, err error) {
	result = selfcheck.Reconcile{TS: now.UnixMilli(), Seed: seed}
	store, err := callmeter.OpenReadOnly(ctx, path)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	db := store.DB()
	seats := map[string]bool{}
	var chats []chat
	// A chat still running differs only by what has not landed yet: a sample
	// takes those quiet for quietAfterMS.
	quiet := now.UnixMilli() - quietAfterMS
	err = queryEach(ctx, db, `SELECT session_id, COALESCE(transcript_path,''), COALESCE(first_ts,0), COALESCE(last_ts, first_ts, 0), COALESCE(seat_dir,''), COALESCE(engine = 'omp', 0) FROM sessions ORDER BY session_id`,
		func(r *sql.Rows) error {
			var c chat
			var last int64
			var seat string
			if err := r.Scan(&c.id, &c.transcriptPath, &c.firstTS, &last, &seat, &c.omp); err != nil {
				return err
			}
			if seat != "" && !c.omp { // an omp chat's file is the one its row names
				seats[seat] = true
			}
			c.live = last >= quiet
			if (session != "" && c.id == session) || (session == "" && c.firstTS > 0 && !c.live) {
				chats = append(chats, c)
			}
			return nil
		})
	if err != nil {
		return result, fmt.Errorf("store %s: read sessions: %w", path, err)
	}
	if session != "" && len(chats) == 0 {
		return result, fmt.Errorf("session %s: %w", session, errNoChat)
	}
	if session == "" {
		rand.New(rand.NewSource(seed)).Shuffle(len(chats), func(i, j int) { chats[i], chats[j] = chats[j], chats[i] })
		chats = chats[:min(n, len(chats))]
	}
	if len(projects) == 0 {
		if projects, err = defaultProjects(seats); err != nil {
			return result, err
		}
	}
	index, unreadDirs := diskIndex(projects)
	for _, c := range chats {
		verdict, why, err := compareChat(ctx, db, c, index, unreadDirs)
		if err != nil {
			return result, fmt.Errorf("chat %s: %w", c.id, err)
		}
		switch verdict {
		case VerdictEqual:
			result.Equal++
		case VerdictDiffers:
			result.Differ++
		default:
			result.Unknowable++
		}
		if c.live {
			why = append(why, "the chat may still be running: rows not landed yet read as missing")
		}
		line := "chat " + c.id + " " + verdict
		if len(why) > 0 {
			line += ": " + strings.Join(why, "; ")
		}
		fmt.Fprintln(stdout, line)
	}
	result.Compared = result.Equal + result.Differ
	return result, nil
}

// diffs counts what disagrees, printed in the order first seen.
type diffs struct {
	order []string
	n     map[string]int64
}

func (d *diffs) add(what string, by int64) {
	if by == 0 {
		return
	}
	if d.n == nil {
		d.n = map[string]int64{}
	}
	if _, seen := d.n[what]; !seen {
		d.order = append(d.order, what)
	}
	d.n[what] += by
}

func (d *diffs) why() []string {
	var out []string
	for _, what := range d.order {
		// A token or price difference is signed, store minus transcript.
		if strings.Contains(what, "store minus transcript") {
			out = append(out, fmt.Sprintf("%s %+d", what, d.n[what]))
		} else {
			out = append(out, fmt.Sprintf("%s %d", what, d.n[what]))
		}
	}
	return out
}

// compareChat compares one chat's requests, tokens, price, tool calls, prompts
// and turns. No transcript, or one that cannot be read whole, is unknowable,
// never equal.
func compareChat(ctx context.Context, db *sql.DB, c chat, index map[string]string, unreadDirs []mismatch) (verdict string, why []string, err error) {
	path := index[c.id]
	if path == "" && c.transcriptPath != "" {
		// Outside every projects dir: the path the hook stored.
		switch _, err := os.Stat(c.transcriptPath); {
		case err == nil:
			path = c.transcriptPath
		case !errors.Is(err, fs.ErrNotExist):
			return VerdictUnknowable, []string{"transcript unreadable: " + err.Error()}, nil
		}
	}
	w := newWorld(c.firstTS, math.MaxInt64)
	w.from[c.id] = c.firstTS
	switch {
	case path == "":
	case c.omp:
		w.readOmp(c.id, path)
	default:
		w.readSession(c.id, path)
	}
	if len(w.unread) > 0 {
		return VerdictUnknowable, []string{fmt.Sprintf("transcript unreadable (%d items, the first: %s)", len(w.unread), w.unread[0].detail)}, nil
	}
	main := w.mains[c.id]
	if main == nil || (main.windowLines == 0 && len(w.messages) == 0) {
		reason := "no transcript"
		if main != nil {
			reason = "no transcript line since the chat was first recorded"
		} else if len(unreadDirs) > 0 {
			reason += " found; " + unreadDirs[0].detail
		}
		return VerdictUnknowable, []string{reason}, nil
	}
	st, costs, err := loadChat(ctx, db, c.id)
	if err != nil {
		return "", nil, err
	}
	var d diffs
	held := func(query, id string) (bool, error) {
		var one int
		err := db.QueryRowContext(ctx, query, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	var tokenTranscript, tokenStore tokens
	var priceTranscript, priceStore int64
	var settled, pending int
	for id, m := range w.messages {
		r := st.requests[id]
		if r == nil {
			// A resumed chat's transcript repeats the earlier chat's messages.
			elsewhere, err := held(`SELECT 1 FROM requests WHERE request_id = ?`, id)
			if err != nil {
				return "", nil, fmt.Errorf("look up request %s: %w", id, err)
			}
			tools := len(m.toolIDs) > 0
			switch {
			case elsewhere,
				tools && (provisional(st, m) || !w.returned(sortedKeys(m.toolIDs)...) || w.stopped(sortedKeys(m.toolIDs)...)),
				!tools && !turnEnded(st, m, w.until):
			default:
				d.add("requests missing from the store", 1)
			}
			continue
		}
		if r.pending != 0 {
			pending++
			continue
		}
		settled++
		tokenTranscript.addTo(m.usage)
		tokenStore.addTo(r.usage)
		if r.calls >= 0 && r.calls != int64(len(m.toolIDs)) {
			d.add("requests with another tool count", 1)
		}
		if cost, ok := costs[id]; ok {
			price, known := callmeter.PriceMicros(m.model, m.usage.input, m.usage.output, m.usage.cacheRead, m.usage.cacheCreation, m.write5m, m.write1h)
			if m.micros != nil {
				price, known = *m.micros, true
			}
			if known {
				priceTranscript += price
				priceStore += cost
			}
		}
	}
	for id, r := range st.requests {
		if r.pending == 0 && !strings.HasPrefix(id, "pending:") && w.inWindow(r.ts) && w.messages[id] == nil {
			d.add("requests the transcript does not hold", 1)
		}
	}
	d.add("input tokens, store minus transcript", tokenStore.input-tokenTranscript.input)
	d.add("output tokens, store minus transcript", tokenStore.output-tokenTranscript.output)
	d.add("cache read tokens, store minus transcript", tokenStore.cacheRead-tokenTranscript.cacheRead)
	d.add("cache write tokens, store minus transcript", tokenStore.cacheCreation-tokenTranscript.cacheCreation)
	d.add("price in USD micros, store minus transcript", priceStore-priceTranscript)
	for id := range w.uses {
		if st.calls[id] != nil {
			continue
		}
		elsewhere, err := held(`SELECT 1 FROM calls WHERE tool_use_id = ?`, id)
		if err != nil {
			return "", nil, fmt.Errorf("look up call %s: %w", id, err)
		}
		if !elsewhere && w.returned(id) {
			d.add("tool calls missing from the store", 1)
		}
	}
	// A call under a request the transcript holds is one the transcript issued.
	for id, c := range st.calls {
		if w.messages[c.requestID] != nil && w.uses[id] == nil {
			d.add("tool calls the transcript does not hold", 1)
		}
	}
	comparePrompts(&d, st, w, main)
	if len(d.order) > 0 {
		return VerdictDiffers, d.why(), nil
	}
	if settled == 0 && pending > 0 {
		return VerdictUnknowable, []string{"every request is still pending: no tokens to compare"}, nil
	}
	return VerdictEqual, nil, nil
}

// comparePrompts compares the main chat's prompts and, for a chat driven by the
// CLI alone (other entrypoints write no turn_duration), its turns.
func comparePrompts(d *diffs, st *storeData, w *world, main *transcript) {
	prompts := map[string]int64{}
	var submits []sEvent
	var stops int
	for _, e := range st.events {
		if e.agent != "" || !w.inWindow(e.ts) {
			continue
		}
		switch {
		case e.event == "UserPromptSubmit" && e.promptID != "":
			prompts[e.promptID] = e.ts
			submits = append(submits, e)
		case e.event == "Stop" && !e.stopHookActive:
			stops++
		}
	}
	early := recordedEarly(main, submits)
	for p := range main.prompts {
		if _, ok := prompts[p]; !ok && !early[p] {
			d.add("prompts missing from the store", 1)
		}
	}
	for p, ts := range prompts {
		if !main.prompts[p] && !blockedNear(main.blocks, ts) {
			d.add("prompts the transcript does not hold", 1)
		}
	}
	if turns := main.turnDurations - main.failedDurations; main.entrypoints["cli"] && len(main.entrypoints) == 1 && stops != turns {
		d.add("turns recorded but not in the transcript", int64(max(stops-turns, 0)))
		d.add("turns in the transcript but not recorded", int64(max(turns-stops, 0)))
	}
}

// recordedEarly is the ids of main's queued prompts the store holds under
// another prompt's id: Claude Code runs UserPromptSubmit when a prompt is typed,
// with the id of the turn then running, and gives the prompt its own id once
// the turn ends. submits are the main chat's UserPromptSubmit rows. Each
// row past its id's first answers one prompt at most, of the same size, sent no
// earlier than blockedWindow before the row; a queued_command the model took
// mid-turn uses up its row the same way. A queued prompt whose row is lost stays
// missing.
func recordedEarly(main *transcript, submits []sEvent) map[string]bool {
	submits = slices.Clone(submits)
	slices.SortStableFunc(submits, func(a, b sEvent) int { return cmp.Compare(a.ts, b.ts) })
	own := map[string]bool{}
	var spare []sEvent
	for _, e := range submits {
		if own[e.promptID] {
			spare = append(spare, e)
		}
		own[e.promptID] = true
	}
	early := map[string]bool{}
	running := "" // the latest prompt recorded under its own id
	for _, p := range main.sent {
		if own[p.id] {
			running = p.id
			continue
		}
		if !p.queued || early[p.id] {
			continue
		}
		for i, e := range slices.Backward(spare) {
			if e.promptBytes != p.bytes || e.ts > p.ts+blockedWindow || (p.id != "" && e.promptID != running) {
				continue
			}
			spare = slices.Delete(spare, i, i+1)
			if p.id != "" {
				early[p.id] = true
			}
			break
		}
	}
	return early
}

// loadChat reads one chat's rows, and the stored price of each request the
// price table or omp priced (a price from Claude Code's own ledger is in no
// transcript, so it is not compared).
func loadChat(ctx context.Context, db *sql.DB, session string) (*storeData, map[string]int64, error) {
	st := &storeData{calls: map[string]*sCall{}, requests: map[string]*sRequest{}}
	costs := map[string]int64{}
	steps := []struct {
		name, query string
		scan        func(*sql.Rows) error
	}{
		{"requests", `SELECT request_id, COALESCE(session_id,''), COALESCE(agent_id,''), COALESCE(ts,0), COALESCE(input_tokens,0), COALESCE(output_tokens,0), COALESCE(cache_read_tokens,0), COALESCE(cache_creation_tokens,0), COALESCE(calls,-1), COALESCE(pending,0),
			CASE WHEN cost_source IN ('` + callmeter.CostSourceTable + `', '` + callmeter.CostSourceOmp + `') THEN cost_usd_micros END FROM requests WHERE session_id = ? AND source IS NOT 'ledger'`,
			func(r *sql.Rows) error {
				q := &sRequest{}
				var cost sql.NullInt64
				if err := r.Scan(&q.id, &q.session, &q.agent, &q.ts, &q.usage.input, &q.usage.output, &q.usage.cacheRead, &q.usage.cacheCreation, &q.calls, &q.pending, &cost); err != nil {
					return err
				}
				st.requests[q.id] = q
				if cost.Valid {
					costs[q.id] = cost.Int64
				}
				return nil
			}},
		{"calls", `SELECT tool_use_id, COALESCE(request_id,'') FROM calls WHERE session_id = ?`,
			func(r *sql.Rows) error {
				c := &sCall{}
				if err := r.Scan(&c.id, &c.requestID); err != nil {
					return err
				}
				st.calls[c.id] = c
				return nil
			}},
		{"events", `SELECT COALESCE(e.event,''), COALESCE(e.agent_id,''), COALESCE(e.prompt_id,''), COALESCE(e.ts,0), COALESCE(t.stop_hook_active,0) = 1, COALESCE(e.prompt_bytes,-1) FROM events e LEFT JOIN turns t ON t.event_id = e.event_id WHERE e.session_id = ?`,
			func(r *sql.Rows) error {
				e := sEvent{session: session}
				if err := r.Scan(&e.event, &e.agent, &e.promptID, &e.ts, &e.stopHookActive, &e.promptBytes); err != nil {
					return err
				}
				st.events = append(st.events, e)
				return nil
			}},
	}
	for _, step := range steps {
		if err := queryEach(ctx, db, step.query, step.scan, session); err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", step.name, err)
		}
	}
	return st, costs, nil
}

// logFailed keeps why a reconcile run could not finish in the plugin log.
func logFailed(ctx context.Context, err error) {
	pluginlog.From(ctx).Failed(pluginlog.Row{Level: "error", Event: "reconcile-failed", Where: "internal/reconcile/chat.go#Command"}, err, nil)
}
