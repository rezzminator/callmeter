// Package command owns `callmeter report`: the report action over the call
// store, its flags and the chat-name lookup; cmd/callmeter only hands it argv
// and the environment.
package command

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/config"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Usage is the report action's usage text.
const Usage = `usage: callmeter report {files|writes|commands|context|sequences|faults|sessions|prompts|effort|tokens|agents|outcomes|coverage|events|compactions|cost|hooks|turns|resumes|waiting|cache|meter|recording|weekly-limit} [--since D] [--project P]
                       [--agent-type T] [--session S] [--limit N] [--view V] [--op O] [--json]
  --since D         a duration (7d, 24h) or a date (2026-09-01); default: the whole store within retention
  --project P       working directory P or below
  --agent-type T    calls by this agent type
  --session S       one session ID
  --limit N         rows per table (default 25)
  --op O            recording only: one operation, such as hook.Stop or report.cost
  --view V          cost only: chat (default), agent or call
  --json            one JSON object on stdout instead of the text table
  For topic-specific options: callmeter report TOPIC --help

` + weeklyUsage

const weeklyUsage = `usage: callmeter report weekly-limit [HOST ...] [--from FILE] [--since D] [--json]
       callmeter report weekly-limit --export [--since D]
  Estimate each account's weekly limit, spend and remaining usage in API list dollars.
  HOST              another machine to count over ssh, in addition to configured hosts
  --from FILE       count a saved export from another machine; repeatable
  --since D         duration or date (default: 10 weeks unless retention is set)
  --json            print the report as JSON
  --export          export only local usage for another machine's --from`

type topicFunc func(context.Context, *callmeter.Store, report.Filter, report.NameOf) (*report.Table, error)

var topics = map[string]topicFunc{
	"files": report.Files, "writes": report.Writes, "commands": report.Commands,
	"context": report.Context, "sequences": report.Sequences, "faults": report.Faults,
	"sessions": report.Sessions, "prompts": report.Prompts, "effort": report.Effort, "tokens": report.Tokens,
	"agents": report.Agents, "outcomes": report.Outcomes, "coverage": report.Coverage, "events": report.Events,
	"compactions": report.Compactions, "cost": report.Cost, "hooks": report.Hooks, "turns": report.Turns,
	"resumes": report.Resumes, "waiting": report.Waiting, "cache": report.Cache, "meter": report.Meter,
	"recording": report.Recording,
	weeklyTopic: report.WeeklyLimit,
}

// TopicUsage gives only the options a topic can apply, or "" for an unknown topic.
func TopicUsage(topic string) string {
	if topics[topic] == nil {
		return ""
	}
	if topic == weeklyTopic {
		return weeklyUsage
	}
	var text strings.Builder
	fmt.Fprintf(&text, "usage: callmeter report %s [options]", topic)
	flags, _ := newFlags("callmeter report", io.Discard)
	flags.VisitAll(func(f *flag.Flag) {
		if f.Name == "export" || f.Name == "from" || !report.Applicable(topic, f.Name) {
			return
		}
		name, desc := flag.UnquoteUsage(f)
		if name != "" {
			name = " " + name
		}
		fmt.Fprintf(&text, "\n  %-20s %s", "--"+f.Name+name, desc)
	})
	return text.String()
}

// Topic is the topic args, starting with "report", ask for; "" when they name
// none, or more than the topic takes.
func Topic(args []string) string {
	flags, _ := newFlags("callmeter report", io.Discard)
	positional, _, ok := parseFlagsAnywhere(flags, args[1:])
	if !ok || !knownTopic(positional) {
		return ""
	}
	return positional[0]
}

func knownTopic(positional []string) bool {
	return len(positional) > 0 && topics[positional[0]] != nil && (len(positional) == 1 || positional[0] == weeklyTopic)
}

// CLI is `callmeter {args}` for the report action: the reports over the call
// store the hook fills, with chat names read from the transcripts. args starts
// with "report". It returns the process exit code: 0 ok, 1 a store, parse or
// report error, 2 usage.
func CLI(args []string, stdout, stderr io.Writer, getenv paths.Getenv) int {
	if len(args) > 0 && args[0] == "report" {
		return reportAction(pluginlog.With(context.Background(), pluginlog.Open("", getenv, stderr).Bind("")), args[1:], stdout, stderr, getenv)
	}
	if len(args) > 0 {
		Say(stderr, "callmeter: unknown action %q", args[0])
	}
	Say(stderr, "%v", Usage)
	pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#CLI", "unknown or missing action")
	return 2
}

type flagValues struct {
	since, project, agentType, session string
	limit                              int
	view, op                           string
	json, export                       bool
	from                               []string
}

func newFlags(name string, stderr io.Writer) (*flag.FlagSet, *flagValues) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { Say(stderr, "%v", Usage) }
	values := &flagValues{}
	flags.StringVar(&values.since, "since", "", "a duration (7d, 24h) or a date (2026-09-01)")
	flags.StringVar(&values.project, "project", "", "calls whose cwd is this dir or under it")
	flags.StringVar(&values.agentType, "agent-type", "", "calls made by this agent type")
	flags.StringVar(&values.session, "session", "", "calls in this session")
	flags.IntVar(&values.limit, "limit", report.DefaultLimit, "rows per table")
	flags.StringVar(&values.view, "view", "", "cost only: chat (default), agent or call")
	flags.StringVar(&values.op, "op", "", "one operation, such as hook.Stop or report.cost")
	flags.BoolVar(&values.json, "json", false, "one JSON object on stdout instead of the text table")
	flags.BoolVar(&values.export, "export", false, "weekly-limit only: print this machine's usage for another one's report")
	flags.Func("from", "weekly-limit only: count another machine's saved export; repeatable", func(path string) error {
		values.from = append(values.from, path)
		return nil
	})
	return flags, values
}

// parseFlagsAnywhere reads flags before and after the positional words:
// parse, take the first word, parse the rest. A bare `--` ends flag parsing,
// so every word after it stays positional. A repeated flag keeps its last
// value. It returns the positional words, an exit code and whether parsing
// succeeded; -h prints the usage and is code 0 with ok false.
func parseFlagsAnywhere(flags *flag.FlagSet, args []string) ([]string, int, bool) {
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, 0, false
			}
			return nil, 2, false
		}
		rest := flags.Args()
		if len(rest) == 0 {
			return positional, 0, true
		}
		if len(rest) < len(args) && args[len(args)-len(rest)-1] == "--" {
			return append(positional, rest...), 0, true
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// QuietAfterEnv names the variable that replaces callmeter.QuietAfter for one
// report run: a Go duration, zero or more. The e2e sets it low to settle a
// session it has just run; unset, recovery waits QuietAfter.
const QuietAfterEnv = "CALLMETER_QUIET_AFTER"

// recoverBudget and recoverLimit bound a report's settling of quiet chats,
// which over a big store takes minutes: it starts no further chat after
// recoverBudget, and cancels the one in hand at recoverLimit. A variable so a
// test can spend it at once.
var (
	recoverBudget = 2 * time.Second
	recoverLimit  = 8 * time.Second
)

// ledgerBudget and ledgerLimit bound a report's ingest of the cost ledger the
// same way: the first one over a big ledger takes minutes, which the next
// reports or `callmeter backfill` finish.
var (
	ledgerBudget = 2 * time.Second
	ledgerLimit  = 8 * time.Second
)

// quietAfter is the quiet recovery waits for this run, from QuietAfterEnv;
// false, after a line on stderr, when the value is not a duration of zero or
// more.
func quietAfter(getenv paths.Getenv, stderr io.Writer) (time.Duration, bool) {
	value := getenv(QuietAfterEnv)
	if value == "" {
		return callmeter.QuietAfter, true
	}
	quiet, err := time.ParseDuration(value)
	if err != nil || quiet < 0 {
		Say(stderr, "callmeter report: %s=%q is not a duration of zero or more, such as 1ms or 2h", QuietAfterEnv, value)
		return 0, false
	}
	return quiet, true
}

func reportAction(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	getenv paths.Getenv,
) (exitCode int) {
	flags, values := newFlags("callmeter report", stderr)
	positional, code, ok := parseFlagsAnywhere(flags, args)
	if !ok {
		if code != 0 {
			pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#reportAction", "invalid report flags or filters")
		}
		return code
	}
	if !knownTopic(positional) {
		Say(stderr, "callmeter report: want one topic, got %q", positional)
		flags.Usage()
		pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#reportAction", "report requires one known topic")
		return 2
	}
	topic := topics[positional[0]]
	weekly := positional[0] == weeklyTopic
	if err := weeklyFlags(weekly, positional[1:], values); err != nil {
		Say(stderr, "callmeter report: %v", err)
		flags.Usage()
		pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#reportAction", "invalid weekly-limit flags or hosts")
		return 2
	}
	now := clock.Real.Now()
	filter, code, ok := buildFilter(values, now, stderr)
	if !ok {
		if code != 0 {
			pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#reportAction", "invalid report flags or filters")
		}
		return code
	}
	quiet, ok := quietAfter(getenv, stderr)
	if !ok {
		pluginLog(stderr, getenv, "info", "usage-refused", "internal/callmeter/command/command.go#reportAction", "invalid quiet-after duration")
		return 2
	}
	home, err := paths.Home(getenv)
	if err != nil {
		sayFailed(stderr, getenv, "error", "store-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter")
		return 1
	}
	cfg, envErr, err := config.Resolve(paths.Config(home), getenv)
	if err != nil {
		sayFailed(stderr, getenv, "error", "config-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter")
		return 1
	}
	if envErr != nil {
		// A bad variable never stops the report: the default (keep every row) stands.
		sayFailed(stderr, getenv, "error", "config-env-invalid", "internal/callmeter/command/command.go#reportAction", envErr, "callmeter")
	}
	before := filter.Since
	filter.Since = windowSince(filter.Since, values.since, cfg.RetentionDays, now, stderr)
	if !before.IsZero() && !before.Equal(filter.Since) {
		pluginLog(stderr, getenv, "info", "retention-clamped", "internal/callmeter/command/command.go#windowSince", "report window clamped to configured retention")
	}
	if weekly {
		filter.Since = weeklySince(filter.Since, now)
	}
	path := paths.Store(home)
	// No plugin log directory: logging is off, so no missed.log can exist to count or ingest.
	missed := paths.Missed(paths.LogDir(getenv))
	// Another machine's use is reported all the same: the open then makes the store.
	others := weekly && !values.export && len(cfg.Hosts)+len(positional[1:])+len(values.from) > 0
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) && !others {
		if values.export {
			Say(stderr, "callmeter: no store at %s: nothing recorded yet", path)
			return 1
		}
		// No store to ingest into: the lines still waiting in missed.log and its
		// claims are lost events, counted read-only and named as a failure.
		counts := map[string]int{}
		var countErr error
		if missed != "" {
			if counts, countErr = callmeter.CountMissed(missed); countErr != nil {
				sayFailed(stderr, getenv, "error", "missed-count-failed", "internal/callmeter/command/command.go#reportAction", countErr, "callmeter: count missed.log")
			}
		}
		notes := missedNotes(counts)
		if countErr != nil {
			notes = append(notes, noteMissedUnreadable)
		}
		if err := printNoStore(stdout, values.json, positional[0], path, notes); err != nil {
			sayFailed(stderr, getenv, "error", "report-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: report %s", positional[0])
			return 1
		}
		return 1 // could not look
	}
	db, err := callmeter.OpenDB(ctx, path)
	if err != nil {
		sayFailed(stderr, getenv, "error", "store-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: cannot open store %s", path)
		return 1
	}
	defer func() {
		if err := db.Close(); err != nil {
			sayFailed(stderr, getenv, "error", "store-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: close store")
			if exitCode == 0 {
				exitCode = 1
			}
		}
	}()
	db.SetRetention(cfg.Retention())
	names := &transcriptNames{ctx: ctx, db: db.DB(), getenv: getenv, stderr: stderr}
	// The upkeep before the topic never voids it: a step that fails is said,
	// logged and named in a note, and the topic reads the store as it stands.
	var upkeep []string
	if missed != "" {
		if _, err := db.IngestMissed(ctx, missed); err != nil {
			sayFailed(stderr, getenv, "error", "missed-ingest-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: ingest missed.log")
			upkeep = append(upkeep, noteMissedNotIngested)
		}
	}
	if _, pruneNotes, err := report.PruneExpired(ctx, db, now); err != nil {
		sayFailed(stderr, getenv, "warning", "prune-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter")
		upkeep = append(upkeep, notePruneFailed)
	} else {
		upkeep = append(upkeep, pruneNotes...)
	}
	// Chats gone quiet are settled from their transcripts before the topic
	// reads the store: a call a killed session left in flight, a request no
	// hook swept. Only the chats the topic reads, and no longer than the bound.
	recovered, err := db.RecoverScoped(ctx, now, quiet, callmeter.RecoverScope{
		Session: filter.Session, Since: filter.Since, Budget: recoverBudget, Limit: recoverLimit,
	})
	if err != nil {
		sayFailed(stderr, getenv, "warning", "recover-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: recover quiet sessions")
		upkeep = append(upkeep, noteRecoverFailed)
	}
	if recovered.Left > 0 {
		// The next report goes on from here; what is still pending is counted as a gap.
		upkeep = append(upkeep, noteRecoverStopped)
	}
	recovery := recoveryNotes(recovered.Skipped)
	for _, skipped := range recovered.Skipped {
		Say(stderr, "callmeter: recover quiet sessions: skipped: %v", skipped)
		pluginLogRow(stderr, getenv, skippedRow(skipped))
	}
	// Parsing is slow over commands no report has read yet: a topic that reads
	// none leaves them, and the others parse their own window and chat.
	if slices.Contains(commandlessTopics, positional[0]) {
	} else if _, err := report.EnsureParsedIn(ctx, db, getenv("HOME"), filter); err != nil {
		sayFailed(stderr, getenv, "error", "parse-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: parse commands")
		upkeep = append(upkeep, noteParseFailed)
	}
	// Calls no transcript records come in from the optional cost ledger, and every
	// settled request gets its price, before a topic that prints requests reads the store.
	var ledgerLeft string
	if !slices.Contains(requestlessTopics, positional[0]) {
		if _, _, err := db.PriceUnpriced(ctx); err != nil {
			sayFailed(stderr, getenv, "error", "price-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: price requests")
			upkeep = append(upkeep, notePriceFailed)
		}
		filter.Ledger = ingestLedger(ctx, db, getenv, now, stderr)
		if ledgerLeft = notReadYet(filter.Ledger); ledgerLeft != "" {
			upkeep = append(upkeep, noteLedgerStopped)
		}
	}
	// An own seat that cannot be resolved stays empty: coverage names it in a note.
	filter.OwnSeat, _ = paths.SeatDir(getenv)
	for _, home := range omp.Homes(getenv) {
		filter.OmpHomes = append(filter.OmpHomes, home.Dir)
	}
	if weekly {
		usage, err := localUsage(ctx, db, cfg, filter.Since, getenv, stderr)
		if err == nil {
			for _, note := range upkeep {
				usage.Gaps = append(usage.Gaps, report.Gap{Text: note, Low: slices.Contains(lowNotes, note)})
			}
			for _, note := range recovery {
				usage.Gaps = append(usage.Gaps, report.Gap{Text: note, Low: true})
			}
			if values.export {
				err = usage.Export(stdout)
			}
		}
		if err != nil {
			sayFailed(stderr, getenv, "error", "report-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: report %s", positional[0])
			return 1
		}
		if values.export {
			return 0
		}
		upkeep, recovery = nil, nil // named in the usage's gaps
		filter.WeeklyLimit = gatherUsage(ctx, usage, append(cfg.Hosts, positional[1:]...), values.from, filter.Since, now, getenv, stderr)
	}
	err = nil // the upkeep's own failures are told above, and are notes of the table
	var lookedAt string
	var facts *report.Looked
	var notLooked *report.NotLooked
	if facts, err = report.Look(ctx, db, filter, now); errors.As(err, &notLooked) {
		lookedAt, err = notLooked.Error(), nil
	} else if err == nil {
		lookedAt = facts.Line()
	}
	var table *report.Table
	switch {
	case err != nil:
	case notLooked != nil && !others:
		table = &report.Table{} // an empty answer would read as "nothing happened"
	default:
		// With another machine's use asked for, its numbers are shown under the
		// line that says this one's could not be looked at.
		table, err = topic(ctx, db, filter, names.nameOf)
	}
	if err == nil {
		if recovered.Left > 0 {
			lookedAt += fmt.Sprintf("; %d quiet chats not recovered yet", recovered.Left)
		}
		lookedAt += ledgerLeft
		table.Looked, table.Facts = lookedAt, facts
		table.Notes = append(table.Notes, report.InapplicableNotes(positional[0], filter)...)
		table.Notes = append(table.Notes, recovery...)
		table.Notes = append(table.Notes, upkeep...)
		// The hint is only a hint: a store read failing here leaves the table whole.
		if older, olderErr := report.OlderRulesNotes(home, now); olderErr != nil {
			sayFailed(stderr, getenv, "warning", "older-rules-failed", "internal/callmeter/command/command.go#reportAction", olderErr, "callmeter: read the last privacy check")
		} else {
			table.Notes = append(table.Notes, older...)
		}
	}
	if err == nil {
		if values.json {
			err = table.RenderJSON(stdout, positional[0])
		} else {
			err = table.Render(stdout)
		}
	}
	if err != nil {
		sayFailed(stderr, getenv, "error", "report-failed", "internal/callmeter/command/command.go#reportAction", err, "callmeter: report %s", positional[0])
		return 1
	}
	if notLooked != nil {
		return 1
	}
	return 0
}

// commandlessTopics read no command_parts and no parse fault: their reports
// parse nothing. A topic not named here has the commands parsed first.
var commandlessTopics = []string{
	"agents", "cache", "compactions", "cost", "coverage", "effort", "events", "hooks", "meter",
	"outcomes", "prompts", "recording", "resumes", "sessions", "tokens", "turns", "waiting", weeklyTopic,
}

// requestlessTopics print no request and no price: their reports leave the
// cost ledger and the unpriced requests alone. A topic not named here has the
// ledger read and every settled request priced first.
var requestlessTopics = []string{
	"agents", "commands", "compactions", "coverage", "effort", "events", "faults", "files", "hooks",
	"outcomes", "recording", "resumes", "sequences", "turns", "writes",
}

// The notes of a report whose upkeep step failed (reportAction): each says what
// the topic's numbers may lack, the error itself on stderr and in the log.
const (
	noteMissedUnreadable  = "missed.log could not be read: events it holds are not counted"
	noteMissedNotIngested = "missed.log not ingested: unrecorded event counts may be low"
	notePruneFailed       = "prune failed: rows past retention kept"
	noteRecoverStopped    = "quiet chats not all recovered in the time given: run the topic again to settle more of them"
	noteLedgerStopped     = "cost ledger not all read in the time given: calls it holds are missing from the costs; run the topic again to read more of it, or `callmeter backfill` for all of it"
	noteRecoverFailed     = "quiet sessions not recovered: calls and requests they left open stay as their hooks wrote them"
	noteParseFailed       = "commands not parsed: command, file and write counts may be low"
	notePriceFailed       = "prices not refreshed: requests priced since the last report show no cost"
)

// ingestLedger brings the cost ledger in. A ledger that cannot be read is one
// stderr line and a summary naming the failure, never "no ledger": the reports
// still run, and the cost topic says its side calls are not counted.
func ingestLedger(ctx context.Context, db *callmeter.Store, getenv paths.Getenv, now time.Time, stderr io.Writer) *callmeter.LedgerSummary {
	dir := paths.CostLedger(getenv)
	if dir == "" {
		return &callmeter.LedgerSummary{} // no ledger is set
	}
	summary, err := db.IngestLedgerScoped(ctx, dir, now, callmeter.LedgerScope{Budget: ledgerBudget, Limit: ledgerLimit})
	if err != nil {
		sayFailed(stderr, getenv, "warning", "ledger-unreadable", "internal/callmeter/command/command.go#ingestLedger", err, "callmeter: cost ledger")
		summary.Err = err.Error()
	}
	if summary.SkipCause != nil {
		pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "ledger-file-skipped", Where: "internal/callmeter/command/command.go#ingestLedger"}, summary.SkipCause, nil)
	}
	return &summary
}

// notReadYet names what the ingest's bound left, as the end of a report's
// first line; "" for nothing.
func notReadYet(l *callmeter.LedgerSummary) string {
	var left []string
	for _, part := range []struct {
		n    int
		what string
	}{{l.FilesLeft, "files"}, {l.TranscriptsLeft, "transcripts"}, {l.CallsLeft, "calls"}} {
		if part.n > 0 {
			left = append(left, fmt.Sprintf("%d %s", part.n, part.what))
		}
	}
	if len(left) == 0 {
		return ""
	}
	return "; cost ledger: " + strings.Join(left, ", ") + " not read yet"
}

// lowNotes are the upkeep notes of a step whose failure can leave requests or
// their dollars out of the store.
var lowNotes = []string{noteMissedUnreadable, noteMissedNotIngested, noteRecoverStopped, noteRecoverFailed, noteLedgerStopped, notePriceFailed}

// recoveryNotes summarizes skipped transcripts without exposing paths or OS
// errors, counting a transcript skipped by more than one read once.
func recoveryNotes(skipped []error) []string {
	if len(skipped) == 0 {
		return nil
	}
	transcripts := 0
	seen := map[callmeter.SkippedRead]bool{}
	for _, err := range skipped {
		var read *callmeter.SkippedRead
		if errors.As(err, &read) {
			key := callmeter.SkippedRead{Session: read.Session, Path: read.Path}
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		transcripts++
	}
	label := "unreadable"
	switch {
	case errors.Is(skipped[0], fs.ErrPermission):
		label = "permission denied"
	case errors.Is(skipped[0], fs.ErrNotExist):
		label = "not found"
	}
	return []string{fmt.Sprintf("%d transcripts could not be read by recovery (first: %s)", transcripts, label)}
}

// unrecordedWhy names each stage of a missed.log line as the store's own
// "events unrecorded" notes do (report.recordingNotes), in their order.
var unrecordedWhy = []struct{ stage, why string }{
	{callmeter.StageBinary, "binary unavailable"},
	{callmeter.StageTerminated, "hook terminated before recording"},
}

// missedNotes is the one failure note over missed lines counted with no store,
// `{n} events unrecorded: {why}: {n}, …`; none when no line waits.
func missedNotes(counts map[string]int) []string {
	total, parts := 0, []string{}
	for _, lost := range unrecordedWhy {
		if n := counts[lost.stage]; n > 0 {
			total += n
			parts = append(parts, fmt.Sprintf("%s: %d", lost.why, n))
		}
	}
	if total == 0 {
		return []string{}
	}
	return []string{fmt.Sprintf("%d events unrecorded: %s", total, strings.Join(parts, ", "))}
}

// printNoStore says no store file exists, so nothing could be looked at: that
// line on stdout, each note (events lost before any store existed) under it,
// or with --json the object whose `store` is "absent".
func printNoStore(stdout io.Writer, asJSON bool, topic, path string, notes []string) error {
	lookedAt := "could not look: no store at " + path
	if !asJSON {
		_, err := fmt.Fprintln(stdout, strings.Join(append([]string{lookedAt}, prefixed("note: ", notes)...), "\n"))
		return err
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(struct {
		Topic   string     `json:"topic"`
		Store   string     `json:"store"`
		Path    string     `json:"path"`
		Looked  string     `json:"looked_at"`
		Columns []string   `json:"columns"`
		Rows    [][]string `json:"rows"`
		Notes   []string   `json:"notes"`
	}{topic, "absent", path, lookedAt, []string{}, [][]string{}, notes})
}

func prefixed(prefix string, lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = prefix + line
	}
	return out
}

// weeklyFlags refuses the weekly-limit topic's own flags on another topic, a
// word that is no host name, and an export of other machines' usage.
func weeklyFlags(weekly bool, hosts []string, values *flagValues) error {
	if !weekly {
		if values.export || len(values.from) > 0 {
			return errors.New("--export and --from belong to weekly-limit alone")
		}
		return nil
	}
	if values.export && (len(hosts) > 0 || len(values.from) > 0 || values.json) {
		return errors.New("--export prints this machine's usage alone: give it no host, --from or --json")
	}
	for _, host := range hosts {
		if err := config.ValidHost(host); err != nil {
			return err
		}
	}
	return nil
}

// buildFilter turns the flags into a report.Filter: --since a time or, unset,
// none (the whole store; windowSince bounds it by a retention), --project
// absolute.
func buildFilter(values *flagValues, now time.Time, stderr io.Writer) (report.Filter, int, bool) {
	since, err := report.ParseSince(values.since, now)
	if err != nil {
		Say(stderr, "%v", err)
		return report.Filter{}, 2, false
	}
	project := values.project
	if project != "" {
		if project, err = filepath.Abs(project); err != nil {
			Say(stderr, "callmeter: --project %s: %v", values.project, err)
			return report.Filter{}, 2, false
		}
	}
	if values.view != "" && !slices.Contains(report.CostViews, values.view) {
		Say(stderr, "callmeter: --view %q is none of %s", values.view, strings.Join(report.CostViews, ", "))
		return report.Filter{}, 2, false
	}
	if _, known := outcome.Ops[values.op]; values.op != "" && !known {
		Say(stderr, "callmeter: --op %q is no operation of callmeter, such as hook.Stop or report.cost", values.op)
		return report.Filter{}, 2, false
	}
	return report.Filter{
		Since: since, Project: project, AgentType: values.agentType, Session: values.session,
		Limit: values.limit, CostView: values.view, Op: values.op,
	}, 0, true
}

// windowSince bounds a report's since by the retention window in days, from
// CALLMETER_RETENTION_DAYS or else config.json (config.Resolve); 0 keeps every row, so since stands. With a window, an unset
// since is its start and one older than it is clamped to it with one stderr
// note, since the store holds nothing before it. raw is the --since text.
func windowSince(since time.Time, raw string, retentionDays int, now time.Time, stderr io.Writer) time.Time {
	if retentionDays == 0 {
		return since
	}
	floor := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	switch {
	case since.IsZero():
		return floor
	case since.Before(floor):
		fmt.Fprintf(stderr, "callmeter: --since %s is older than the %d-day retention window; clamped to %s\n",
			raw, retentionDays, floor.UTC().Format(time.RFC3339))
		return floor
	}
	return since
}

// pluginLog adds metadata beside existing CLI output, never changing it.
func pluginLog(stderr io.Writer, getenv paths.Getenv, level, event, where, msg string) {
	pluginLogRow(stderr, getenv, pluginlog.Row{Level: level, Event: event, Msg: msg, Where: where})
}

// pluginLogRow writes row; the log door redacts it (internal/pluginlog).
func pluginLogRow(stderr io.Writer, getenv paths.Getenv, row pluginlog.Row) {
	pluginlog.Open("", getenv, stderr).Bind("").Record(row)
}

// skippedRow is the recover-skipped row of one skipped read. A read that lost
// only undecodable lines (callmeter.LinesSkipped: Claude Code's file, the rest
// kept) or found no transcript (removed by Claude Code's cleanup) is info: an
// expected state every report meets again. Any other read failed, its session
// left unsettled until the operator makes the file readable: a warning.
func skippedRow(err error) pluginlog.Row {
	row := pluginlog.Row{Level: "warning", Event: "recover-skipped", Where: "internal/callmeter/command/command.go#reportAction", Detail: skippedDetail(err)}
	switch {
	case callmeter.LinesSkipped(err):
		row.Level, row.Msg = "info", "recovery skipped lines of a quiet session's transcript and kept the rest"
	case errors.Is(err, fs.ErrNotExist):
		row.Level, row.Msg = "info", "recovery found no transcript for a quiet session"
	}
	var read *callmeter.SkippedRead
	if errors.As(err, &read) {
		row.Session = read.Session
	}
	return row
}

// skippedDetail says why recovery skipped a transcript read, in labels only:
// the stage of the read (SkippedRead.Stage) and a reason from a fixed
// vocabulary. The path and the error text stay out, since the error may quote
// transcript content (the plugin log strips them for the same reason).
func skippedDetail(err error) pluginlog.Fields {
	detail := pluginlog.Fields{pluginlog.FieldReason: "unreadable"}
	var read *callmeter.SkippedRead
	if errors.As(err, &read) && read.Stage != "" {
		detail[pluginlog.FieldStage] = read.Stage
	}
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	switch {
	case read != nil && read.Stage == callmeter.StageSanitizeInput:
		detail[pluginlog.FieldReason] = "refused" // read in full; its input was not taken
	case errors.Is(err, fs.ErrNotExist):
		detail[pluginlog.FieldReason] = "not found"
	case errors.Is(err, fs.ErrPermission):
		detail[pluginlog.FieldReason] = "permission denied"
	case errors.As(err, &syntax), errors.As(err, &typed):
		detail[pluginlog.FieldReason] = "malformed"
	}
	return detail
}
