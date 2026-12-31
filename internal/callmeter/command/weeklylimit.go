package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/config"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/runner"
)

// weeklyTopic is the one topic that reads other machines and unhooked homes.
const weeklyTopic = "weekly-limit"

const (
	// weeklyWindow is how far back the topic reads without --since.
	weeklyWindow = 70 * 24 * time.Hour
	// searchBudget bounds the search for unhooked homes.
	searchBudget = time.Minute
	// hostWait bounds the machines' answers, asked all at once: each one's own
	// search and a first reading of its unhooked homes included. This machine's
	// own reading before it and hostWait stay under the 10 minutes a command
	// Claude Code runs may take.
	hostWait = 7 * time.Minute
	// exportAge is how old a saved export may be and still count as its
	// machine's use up to now.
	exportAge = time.Hour
)

// TempRoots are the system's temp directories, searched for unhooked homes; a
// variable so a test never walks the real ones.
var TempRoots = []string{"/tmp", "/var/tmp"}

// remote runs ssh; a variable so a test answers in its place.
var remote runner.Runner = runner.Real{}

// remoteScript runs the usage export on another machine: its newest cached
// callmeter, under whatever shell ssh gives. It holds no single quote.
const remoteScript = `b=${CALLMETER_BIN:-}; if [ -z "$b" ]; then h=${CALLMETER_HOME:-${XDG_STATE_HOME:-$HOME/.local/state}/callmeter}; ` +
	`for f in "$h"/bin/*/callmeter; do if [ -x "$f" ]; then if [ -z "$b" ] || [ "$f" -nt "$b" ]; then b=$f; fi; fi; done; fi; ` +
	`if [ -z "$b" ]; then echo "callmeter is not installed there" >&2; exit 127; fi; exec "$b" report ` + weeklyTopic + ` --export --since `

// weeklySince is the start of the topic's reading: --since, else weeklyWindow,
// as a whole UTC day, which every machine is then given.
func weeklySince(since, now time.Time) time.Time {
	if since.IsZero() {
		since = now.Add(-weeklyWindow)
	}
	return since.UTC().Truncate(24 * time.Hour)
}

// localUsage reads the unhooked homes into the store, then the store's usage.
func localUsage(ctx context.Context, db *callmeter.Store, cfg config.Config, since time.Time, getenv paths.Getenv, stderr io.Writer) (*report.Usage, error) {
	search := callmeter.UnhookedSearch{Named: cfg.UnhookedRoots, Since: since, Budget: searchBudget}
	for _, root := range append([]string{getenv("HOME"), getenv("TMPDIR")}, TempRoots...) {
		if root != "" {
			search.Roots = append(search.Roots, root)
		}
	}
	for _, home := range omp.Homes(getenv) {
		search.Roots = append(search.Roots, home.Dirs()...)
	}
	if db.Retention() > 0 {
		if floor := clock.Real.Now().Add(-db.Retention()); floor.After(search.Since) {
			search.Since = floor
		}
	}
	found, err := db.IngestUnhooked(ctx, search)
	gaps := unhookedGaps(found)
	if err != nil {
		sayFailed(stderr, getenv, "warning", "unhooked-failed", "internal/callmeter/command/weeklylimit.go#localUsage", err, "callmeter: read unhooked homes")
		gaps = append(gaps, report.Gap{Text: "the homes without the hooks could not all be read: their spend is missing", Low: true})
	}
	host, err := os.Hostname()
	if err != nil {
		host = "this machine"
	}
	usage, err := report.LoadUsage(ctx, db, host, since)
	if err != nil {
		return nil, err
	}
	usage.Gaps = append(gaps, usage.Gaps...)
	return usage, nil
}

func unhookedGaps(found callmeter.UnhookedSummary) (gaps []report.Gap) {
	if found.Stopped {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("the search for homes without the hooks stopped after %s: name their directories in unhooked_roots", searchBudget), Low: true})
	}
	for _, root := range found.Missing {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("unhooked_roots names %s, which could not be opened", root), Low: true})
	}
	if found.Unreadable > 0 {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("%d transcripts or directories of homes without the hooks could not be read", found.Unreadable), Low: true})
	}
	if found.Closed > 0 {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("%d directories could not be listed in the search for homes without the hooks: a home under one is not counted", found.Closed)})
	}
	if found.Partial > 0 {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("%d transcripts of homes without the hooks hold lines that did not decode: a request in them is not counted", found.Partial), Low: true})
	}
	if found.Unrecorded > 0 {
		gaps = append(gaps, report.Gap{Text: fmt.Sprintf("%d chats the hooks never recorded sit in homes several accounts share: whose they are is unknown, and they are not counted (`callmeter report coverage` lists them)", found.Unrecorded), Low: true})
	}
	return gaps
}

// gatherUsage is the weekly-limit topic's input: this machine's usage, each
// named machine's over ssh and each export file's. A machine or file that
// cannot be read is a gap, never left out in silence.
func gatherUsage(ctx context.Context, own *report.Usage, hosts, files []string, since, now time.Time, getenv paths.Getenv, stderr io.Writer) *report.WeeklyLimitInput {
	in := &report.WeeklyLimitInput{Now: now, Usages: []*report.Usage{own}}
	add := func(name string, usage *report.Usage, err error) {
		if err != nil {
			sayFailed(stderr, getenv, "warning", "host-unread", "internal/callmeter/command/weeklylimit.go#gatherUsage", err, "callmeter: weekly-limit: %s", name)
			in.Gaps = append(in.Gaps, report.Gap{Text: fmt.Sprintf("%s is NOT counted: %v", name, err), Low: true})
			return
		}
		if usage.From > since.UnixMilli() {
			in.Gaps = append(in.Gaps, report.Gap{Text: fmt.Sprintf("%s reads only from %s: its earlier use is not counted", name,
				time.UnixMilli(usage.From).UTC().Format("2006-01-02")), Low: true})
		}
		in.Usages = append(in.Usages, usage)
	}
	var asked []string
	for _, host := range hosts {
		if !slices.Contains(asked, host) {
			asked = append(asked, host)
		}
	}
	type answer struct {
		usage *report.Usage
		err   error
	}
	answers := make([]answer, len(asked))
	var wait sync.WaitGroup
	for i, host := range asked {
		wait.Add(1)
		go func() {
			defer wait.Done()
			answers[i].usage, answers[i].err = hostUsage(ctx, host, since)
		}()
	}
	wait.Wait()
	for i, host := range asked {
		add("host "+host, answers[i].usage, answers[i].err)
	}
	for _, path := range files {
		file, err := os.Open(path)
		if err != nil {
			add("export "+path, nil, err)
			continue
		}
		usage, err := report.ReadExport(file)
		err = errors.Join(err, file.Close())
		add("export "+path, usage, err)
		if err == nil && now.UnixMilli()-usage.Written > exportAge.Milliseconds() {
			in.Gaps = append(in.Gaps, report.Gap{Text: fmt.Sprintf("export %s was written at %s: use on that machine since then is not counted", path,
				time.UnixMilli(usage.Written).UTC().Format("2006-01-02 15:04")), Low: true})
		}
	}
	return in
}

// hostUsage asks one machine for its usage over ssh, never prompting.
func hostUsage(ctx context.Context, host string, since time.Time) (*report.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, hostWait)
	defer cancel()
	result, err := remote.Run(ctx, []string{"ssh", "-C", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", host,
		"exec sh -c '" + remoteScript + since.Format("2006-01-02") + "'"}, runner.RunOptions{})
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("no answer within %s", hostWait)
	case err != nil:
		return nil, err
	case result.ExitCode == 2:
		return nil, errors.New("its callmeter is older than this one and has no weekly-limit: update the plugin there")
	case result.ExitCode != 0:
		lines := strings.Split(strings.TrimSpace(string(result.Stderr)), "\n")
		return nil, fmt.Errorf("exit code %d: %s", result.ExitCode, lines[len(lines)-1])
	}
	return report.ReadExport(bytes.NewReader(result.Stdout))
}
