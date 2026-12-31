// Package ingest records omp chats into the callmeter store: it reads the new
// entries of their session files and gives each to the hook handler as the
// event Claude Code would have fired (hookentry.Feed). Live recording, where
// omp's extension says that a file moved, and the reading of old chats are the
// same code from another offset (omp_files), so nothing is lost when a process
// dies, and reading a file again stores nothing twice.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/callmeter/report"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/hookentry"
	"github.com/rezzminator/callmeter/internal/omp"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/pluginlog"
)

// Request is one `callmeter omp ingest`.
type Request struct {
	Home   string    // the omp home the chat ran in; "" is told from File
	File   string    // a main session file, or a sub-agent's; "" for events alone
	All    bool      // every chat of Home, or of every omp home on the machine
	Events io.Reader // the extension's lines, nil for none
	Getenv paths.Getenv
}

// Summary is what one ingest did.
type Summary struct {
	Chats, Unchanged int // read, and skipped since no file of theirs moved
	Entries          int
	Readings         int     // usage meters taken from omp's own history
	Warnings         []error // lines and values left out, the rest recorded
}

// run is one ingest.
type run struct {
	store    *callmeter.Store
	getenv   paths.Getenv
	files    outcome.Files
	home     string
	accounts *omp.Accounts
	summary  *Summary
}

func (r *run) warn(err error) {
	if err != nil {
		r.summary.Warnings = append(r.summary.Warnings, err)
	}
}

// keepEvery is how many entries are recorded before the place is kept: a run
// cut off is read again from there.
const keepEvery = 1000

// kept is called at such a place; a test cuts the run off there.
var kept func()

// Run records what is new. An error is a chat that was not read to its end;
// its place is where the last write left it, and the next run goes on from
// there.
func Run(ctx context.Context, request Request) (summary Summary, err error) {
	callmeterHome, err := paths.Home(request.Getenv)
	if err != nil {
		return summary, err
	}
	var events []extra
	var held []heldFile
	if request.Events != nil {
		var bad error
		if events, held, bad = readExtra(request.Events); bad != nil {
			summary.Warnings = append(summary.Warnings, bad)
		}
	}
	store, err := callmeter.OpenDBWaiting(ctx, paths.Store(callmeterHome), clock.Bound(callmeter.AsyncBusyTimeout))
	if err != nil {
		return summary, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	if !store.SchemaComplete() {
		return summary, fmt.Errorf("the store has not gained its new tables yet: %w", store.SchemaError())
	}
	r := &run{store: store, files: outcome.Files{Home: callmeterHome, Logs: paths.LogDir(request.Getenv)}, summary: &summary,
		// What Claude Code sets says nothing of an omp chat.
		getenv: func(name string) string {
			if strings.HasPrefix(name, "CLAUDE") {
				return ""
			}
			return request.Getenv(name)
		}}
	r.ingestMissed(ctx)
	homes := omp.Homes(request.Getenv)
	if !request.All {
		return summary, r.one(ctx, request, homes, events, held)
	}
	if request.Home != "" {
		home := filepath.Clean(request.Home)
		if i := slices.IndexFunc(homes, func(h omp.Home) bool { return slices.Contains(h.Dirs(), home) }); i >= 0 {
			homes = homes[i : i+1]
		} else {
			homes = []omp.Home{{Dir: home, Sessions: filepath.Join(home, "sessions")}}
		}
	}
	for _, home := range homes {
		err = errors.Join(err, r.all(ctx, home))
	}
	return summary, err
}

// ingestMissed stores what earlier runs of the binary could not, as every hook
// does first.
func (r *run) ingestMissed(ctx context.Context) {
	if r.files.Logs == "" {
		return
	}
	if _, err := r.store.IngestMissed(ctx, paths.Missed(r.files.Logs)); err != nil {
		r.warn(fmt.Errorf("ingest the missed runs: %w", err))
	}
	if _, err := r.store.IngestKept(ctx, r.files.Logs); err != nil {
		r.warn(fmt.Errorf("ingest the kept meter readings: %w", err))
	}
}

// at sets the run on home, whose accounts are those of all of homes that share
// its sessions folder.
func (r *run) at(ctx context.Context, home string, homes []omp.Home) {
	dirs := []string{home}
	for _, h := range homes {
		if all := h.Dirs(); slices.Contains(all, home) {
			dirs = append(dirs, slices.DeleteFunc(all, func(dir string) bool { return dir == home })...)
		}
	}
	accounts, err := omp.LoadAccounts(dirs...)
	r.home, r.accounts = home, accounts
	r.warn(err)
	host, err := os.Hostname()
	r.warn(err)
	for _, dir := range dirs {
		added, err := r.store.ImportUsageHistory(ctx, dir, present(host))
		r.summary.Readings += added
		if !errors.Is(err, fs.ErrNotExist) {
			r.warn(err)
		}
	}
}

// one records the chat of request.File with the events of the extension; where
// the chat has no file, its entries as the extension held them, or the events
// alone.
func (r *run) one(ctx context.Context, request Request, homes []omp.Home, events []extra, held []heldFile) error {
	home, file := request.Home, request.File
	if file != "" {
		if resolved, err := filepath.EvalSymlinks(file); err == nil {
			file = omp.MainOf(resolved)
		}
	}
	if home == "" {
		folder := filepath.Dir(filepath.Dir(file)) // {home}/sessions/{folder}/{file}
		home = filepath.Dir(folder)
		for _, h := range homes {
			if h.Sessions == folder {
				home = h.Dir
			}
		}
	}
	r.at(ctx, filepath.Clean(home), homes)
	if len(held) > 0 {
		return r.locked(ctx, func() error { return r.held(ctx, held, events) })
	}
	if file != "" {
		if _, err := omp.ReadHeader(file); err == nil {
			return r.locked(ctx, func() error { return r.chat(ctx, file, events) })
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, omp.ErrNoHeader) {
			return err
		}
	}
	return r.locked(ctx, func() error { return r.fileless(ctx, file, events) })
}

// all records every chat of home whose files moved since they were read.
func (r *run) all(ctx context.Context, home omp.Home) error {
	r.at(ctx, home.Dir, []omp.Home{home})
	files, err := omp.SessionFiles(home.Dir)
	if err != nil {
		return err
	}
	read, err := r.store.OmpFileStats(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, file := range files {
		if resolved, err := filepath.EvalSymlinks(file); err == nil {
			file = resolved
		}
		if unmoved(file, read) {
			r.summary.Unchanged++
			continue
		}
		if _, err := omp.ReadHeader(file); err != nil {
			if !errors.Is(err, omp.ErrNoHeader) {
				failed = errors.Join(failed, err)
			}
			continue // no chat, or none yet
		}
		if err := r.locked(ctx, func() error { return r.chat(ctx, file, nil) }); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", file, err))
			if callmeter.IsBusy(err) {
				return failed
			}
		}
	}
	return failed
}

// unmoved reports whether every file of the chat in main is as it was read.
func unmoved(main string, read map[string]callmeter.OmpFile) bool {
	for _, file := range append([]omp.Agent{{Path: main}}, omp.Agents(main)...) {
		info, err := os.Stat(file.Path)
		was, known := read[file.Path]
		if err != nil || !known || info.Size() != was.Size || info.ModTime().UnixNano() != was.MTime {
			return false
		}
	}
	return true
}

// lockWait bounds the wait for another ingest, lockRetry how often it looks.
const (
	lockWait  = 2 * time.Minute
	lockRetry = 50 * time.Millisecond
)

// lockFile is the file two ingests on one store take turns by.
const lockFile = "omp.lock"

// locked runs fn while no other ingest runs: two that read one file from one
// offset would record the same events side by side.
func (r *run) locked(ctx context.Context, fn func() error) error {
	file, err := os.OpenFile(filepath.Join(r.files.Home, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("lock the omp ingest: %w", err)
	}
	defer func() { _ = file.Close() }() // and with it the lock
	deadline := clock.Real.Now().Add(clock.Bound(lockWait))
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return fn()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("lock the omp ingest: %w", err)
		}
		if clock.Real.Now().After(deadline) {
			return fmt.Errorf("another omp ingest held the lock for %v", lockWait)
		}
		if err := clock.Real.Sleep(ctx, lockRetry); err != nil {
			return fmt.Errorf("lock the omp ingest: %w", err)
		}
	}
}

// chat records what is new in the chat of file, its sub-agents' files and
// events, all in the order of their time.
func (r *run) chat(ctx context.Context, file string, events []extra) error {
	header, err := omp.ReadHeader(file)
	if err != nil {
		return err
	}
	var sources []*source
	for _, agent := range append([]omp.Agent{{ID: header.ID, Path: file}}, omp.Agents(file)...) {
		s := &source{id: agent.ID, path: agent.Path}
		if s.header, err = omp.ReadHeader(agent.Path); err != nil {
			if s.path == file || !errors.Is(err, omp.ErrNoHeader) {
				return err
			}
			continue // not written yet
		}
		if agent.Path != file {
			s.agent = agent.ID
			if s.agentType, s.parentCall, err = omp.ReadAgentMeta(agent.Path); err != nil {
				return err
			}
		}
		sources = append(sources, s)
	}
	return r.read(ctx, r.chatOf(header.ID, file, events), sources)
}

// held records a chat that keeps no session file (`omp --no-session`) from the
// lines the extension passes on, main first: all of the chat so far each time,
// of which only what is new is taken. They are never written to disk.
func (r *run) held(ctx context.Context, files []heldFile, events []extra) error {
	var sources []*source
	for _, file := range files {
		s := &source{held: file.lines}
		var err error
		if s.header, err = omp.HeaderOf(bytes.NewReader(file.lines)); err != nil {
			return fmt.Errorf("the entries of a chat with no file: %w", err)
		}
		s.id = s.header.ID
		if len(sources) > 0 {
			s.agent = omp.AgentIDOf(sources[0].id, file.name)
			s.id = s.agent
			if s.agentType, s.parentCall, err = omp.AgentMetaOf(bytes.NewReader(file.lines)); err != nil {
				return fmt.Errorf("the entries of a sub-agent with no file: %w", err)
			}
		}
		sources = append(sources, s)
	}
	c := r.chatOf(sources[0].id, "", events)
	c.feed.NoTranscript = true
	return r.read(ctx, c, sources)
}

// read records the sources of c, its main chat first, from where each stands.
func (r *run) read(ctx context.Context, c *chat, sources []*source) error {
	stored, err := r.store.OmpFiles(ctx, c.session)
	if err != nil {
		return err
	}
	header := sources[0].header
	copied := header.CopiedBefore()
	c.restored = stored
	defer func() {
		for _, s := range sources {
			s.close()
		}
	}()
	for _, s := range sources {
		if err := s.open(stored[s.id], copied); err != nil {
			return err
		}
		if s.agent == "" {
			c.main = s
			if s.base == 0 && s.st.Start == nil {
				source := "startup"
				if copied > 0 {
					source = "fork"
				}
				s.st.Start = &start{At: int64(header.Timestamp), Source: source}
			}
		}
		if err := s.advance(); err != nil {
			return err
		}
		c.sources = append(c.sources, s)
	}
	if err := c.follow(ctx); err != nil {
		return err
	}
	for _, s := range c.sources {
		r.warn(s.failed)
	}
	r.summary.Chats++
	return nil
}

func (r *run) chatOf(session, path string, events []extra) *chat {
	r.store.OnlyFor(session)
	c := &chat{run: r, session: session, path: path, extra: events, restored: map[string]callmeter.OmpFile{},
		feed: hookentry.Feed{Store: r.store, Engine: callmeter.EngineOmp, Seat: r.home, Getenv: r.getenv, Files: r.files}}
	c.extra = slices.DeleteFunc(c.extra, func(e extra) bool { return e.Session != "" && e.Session != session && session != "" })
	return c
}

// follow records entry after entry, the earliest of the heads each time, and
// keeps the place every keepEvery of them.
func (c *chat) follow(ctx context.Context) error {
	for n := 1; ; n++ {
		var head *source
		for _, s := range c.sources {
			if s.next != nil && (head == nil || s.time < head.time) {
				head = s
			}
		}
		if len(c.extra) > 0 && (head == nil || c.extra[0].At < head.time) {
			event := c.extra[0]
			c.extra = c.extra[1:]
			if err := c.told(ctx, event); err != nil {
				return err
			}
			continue
		}
		if head == nil {
			break
		}
		if err := c.entry(ctx, head); err != nil {
			return fmt.Errorf("omp session %s at byte %d: %w", head.path, head.line, err)
		}
		c.summary.Entries++
		head.taken()
		if err := head.advance(); err != nil {
			return err
		}
		if n%keepEvery == 0 {
			if err := c.keep(ctx); err != nil {
				return err
			}
			if kept != nil {
				kept()
			}
		}
	}
	if s := c.main; s != nil && s.st.Start != nil && s.st.Model != "" { // begun, and nothing said yet
		if err := c.sessionStart(ctx, s); err != nil {
			return err
		}
	}
	if err := c.running(ctx); err != nil {
		return err
	}
	c.named()
	if err := c.keep(ctx); err != nil {
		return err
	}
	if c.since == 0 {
		return nil
	}
	_, err := report.EnsureParsedIn(ctx, c.store, c.getenv("HOME"), report.Filter{Session: c.session, Since: time.UnixMilli(c.since)})
	if err != nil {
		return fmt.Errorf("parse the commands of %s: %w", c.session, err)
	}
	return nil
}

// named gives the requests whose account was not known when they were read
// theirs, once omp's meters name it.
func (c *chat) named() {
	for _, s := range c.sources {
		for account, requests := range s.st.Spending.Payers.Named(c.accounts) {
			c.later(func(ctx context.Context, tx *callmeter.Tx) error { return tx.SetRequestAccount(ctx, account, requests) })
		}
	}
}

// fileless records the events of chats that keep no session file, or none yet:
// their starts, ends and limits are all that is known of them.
func (r *run) fileless(ctx context.Context, file string, events []extra) error {
	bySession := map[string][]extra{}
	var sessions []string
	for _, event := range events {
		if _, ok := bySession[event.Session]; !ok {
			sessions = append(sessions, event.Session)
		}
		bySession[event.Session] = append(bySession[event.Session], event)
	}
	for _, session := range sessions {
		c := r.chatOf(session, file, bySession[session])
		if session == "" { // limits need no chat
			c.extra = slices.DeleteFunc(c.extra, func(e extra) bool { return e.Type != "limits" })
		}
		c.feed.NoTranscript = true
		if err := c.follow(ctx); err != nil {
			return err
		}
		r.summary.Chats++
	}
	return nil
}

// Log writes what an ingest left out to the plugin log.
func (s Summary) Log(ctx context.Context) {
	for _, warning := range s.Warnings {
		pluginlog.From(ctx).Failed(pluginlog.Row{Level: "warning", Event: "omp-ingest-partial", Msg: "an omp chat was recorded with less",
			Where: "internal/omp/ingest/ingest.go#Run"}, warning, nil)
	}
}
