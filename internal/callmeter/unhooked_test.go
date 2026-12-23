package callmeter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// writeHome puts a config home at dir signed in to account ("" for none).
func writeHome(t *testing.T, dir, accountFile, account string) {
	t.Helper()
	content := `{"numStartups":1}`
	if account != "" {
		content = fmt.Sprintf(`{"oauthAccount":{"accountUuid":%q,"emailAddress":"x@example.com"}}`, account)
	}
	writeFile(t, filepath.Join(dir, "projects", "-p", ".keep"), "")
	writeFile(t, accountFile, content)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// usageLine is one assistant entry of a transcript.
func usageLine(id string, output int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-09-20T10:00:00Z","requestId":"req_%[1]s","message":{"id":%[1]q,`+
		`"model":"claude-opus-5-5","content":[{"type":"text","text":"private words"}],"usage":{"input_tokens":10,"output_tokens":%[2]d}}}`+"\n", id, output)
}

func TestIngestUnhookedReadsTheHomesTheHooksMiss(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	// A sandbox home, one level under the deepest searched directory's bound.
	deep := at("a", "b", "c", "d", "e", "f", "g", "conf")
	writeHome(t, deep, filepath.Join(deep, ".claude.json"), "acct-1")
	chat := filepath.Join(deep, "projects", "-p", "s1.jsonl")
	writeFile(t, chat, usageLine("m1", 5)+`{"type":"assistant" broken`+"\n")
	writeFile(t, filepath.Join(deep, "projects", "-p", "s1", "subagents", "agent-x.jsonl"), usageLine("m2", 7))
	// A user home of its own: the account file sits beside .claude.
	writeHome(t, at("fakehome", ".claude"), at("fakehome", ".claude.json"), "acct-2")
	writeFile(t, at("fakehome", ".claude", "projects", "-p", "s2.jsonl"), usageLine("m3", 9)+usageLine("m1", 2)) // m1: a copy that stops early, in the home found first
	writeHome(t, at("keyed"), at("keyed", ".claude.json"), "")
	writeFile(t, at("keyed", "projects", "-p", "s3.jsonl"), usageLine("m4", 1))
	// Never found: too deep, a skipped directory, no account file, too old.
	for name, dir := range map[string]string{"m5": filepath.Join(filepath.Dir(deep), "one", "deeper"), "m6": at("node_modules", "conf")} {
		writeHome(t, dir, filepath.Join(dir, ".claude.json"), "acct-1")
		writeFile(t, filepath.Join(dir, "projects", "-p", name+".jsonl"), usageLine(name, 1))
	}
	writeFile(t, at("app", "projects", "-p", "s7.jsonl"), usageLine("m7", 1))
	old := filepath.Join(deep, "projects", "-p", "old.jsonl")
	writeFile(t, old, usageLine("m8", 1))
	since := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, since.Add(-time.Hour), since.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Two seats the hooks record, one account: only the chat the store lacks is
	// read. Two seats of two accounts sharing transcripts: it is counted, not read.
	for _, seat := range []struct{ dir, account string }{{"seat", "acct-1"}, {"one", "acct-1"}, {"two", "acct-2"}} {
		writeHome(t, at(seat.dir), at(seat.dir, ".claude.json"), seat.account)
		if _, err := store.DB().Exec("INSERT INTO requests (request_id, session_id, ts, seat_dir) VALUES (?, 'known', 1, ?)", "r-"+seat.dir, at(seat.dir)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(at("two", "projects")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(at("one", "projects"), at("two", "projects")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"seat", "one"} {
		writeFile(t, at(dir, "projects", "-p", "known.jsonl"), usageLine("hooked", 1))
		writeFile(t, at(dir, "projects", "-p", "missed.jsonl"), usageLine("missed-"+dir, 1))
	}

	// A covered home's chat the store knows by a cost ledger row alone is missed too.
	if _, err := store.DB().Exec("INSERT INTO requests (request_id, session_id, ts, source) VALUES ('req_side', 'missed', 1, 'ledger')"); err != nil {
		t.Fatal(err)
	}
	// No regular file: a pipe would hold the read for ever.
	if err := syscall.Mkfifo(at("keyed", "projects", "-p", "pipe.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An account file caught half written: its home waits for the next run.
	writeHome(t, at("torn"), at("torn", ".claude.json"), "acct-1")
	writeFile(t, at("torn", ".claude.json"), `{"oauthAcc`)
	writeFile(t, at("torn", "projects", "-p", "s8.jsonl"), usageLine("m99", 4))

	// A directory the search cannot list is counted, never read as empty.
	closed := at("closed")
	if err := os.MkdirAll(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o700); err != nil {
			t.Errorf("reopen %s: %v", closed, err)
		}
	})

	// A default root that is there and cannot be listed counts too.
	closedRoot := filepath.Join(t.TempDir(), "closed root")
	if err := os.Mkdir(closedRoot, 0); err != nil {
		t.Fatal(err)
	}

	search := UnhookedSearch{Roots: []string{root, at("absent default"), closedRoot}, Named: []string{at("named but gone")}, Since: since, Budget: time.Minute}
	ingest := func() string {
		t.Helper()
		summary, err := store.IngestUnhooked(ctx, search)
		if err != nil {
			t.Fatalf("IngestUnhooked: %v", err)
		}
		return strings.ReplaceAll(fmt.Sprintf("%+v", summary), root, "")
	}
	if got, want := ingest(), "{Homes:3 Files:5 Unreadable:1 Closed:2 Partial:1 Stopped:false Missing:[/named but gone] Unrecorded:1}"; got != want {
		t.Errorf("first ingest = %s, want %s", got, want)
	}
	rows := func() string {
		return keys(t, store.DB(), "SELECT request_id || ' ' || session_id || ' ' || COALESCE(account_uuid, '-') || ' ' || output_tokens FROM unhooked_requests ORDER BY request_id")
	}
	const want = "m1 s2 acct-2 5,m2 s1 acct-1 7,m3 s2 acct-2 9,m4 s3 - 1,missed-seat missed acct-1 1"
	if got := rows(); got != want {
		t.Errorf("rows = %s, want %s", got, want)
	}
	if got, want := ingest(), "{Homes:3 Files:0 Unreadable:1 Closed:2 Partial:0 Stopped:false Missing:[/named but gone] Unrecorded:1}"; got != want {
		t.Errorf("a second ingest = %s, want nothing read: %s", got, want)
	}
	writeFile(t, chat, usageLine("m1", 5)+usageLine("m9", 3))
	if got, want := ingest(), "{Homes:3 Files:1 Unreadable:1 Closed:2 Partial:0 Stopped:false Missing:[/named but gone] Unrecorded:1}"; got != want {
		t.Errorf("an ingest after one chat grew = %s, want that one read: %s", got, want)
	}
	if got, want := rows(), strings.Replace(want, ",missed", ",m9 s1 acct-1 3,missed", 1); got != want {
		t.Errorf("rows after one chat grew = %s, want %s", got, want)
	}
	if got := keys(t, store.DB(), "SELECT request_id FROM requests ORDER BY 1"); got != "r-one,r-seat,r-two,req_side" {
		t.Errorf("the hooks' requests = %s, want them untouched", got)
	}
	writeHome(t, at("torn"), at("torn", ".claude.json"), "acct-1")
	if got, want := ingest(), "{Homes:4 Files:1 Unreadable:0 Closed:2 Partial:0 Stopped:false Missing:[/named but gone] Unrecorded:1}"; got != want {
		t.Errorf("an ingest once the account file is whole = %s, want %s", got, want)
	}
	if got := keys(t, store.DB(), "SELECT account_uuid || ' ' || api_request_id FROM unhooked_requests WHERE request_id = 'm99'"); got != "acct-1 req_m99" {
		t.Errorf("the request of the home whose account file was torn = %q, want acct-1 req_m99", got)
	}
	search.Budget = time.Nanosecond
	if summary, err := store.IngestUnhooked(ctx, search); err != nil || !summary.Stopped {
		t.Errorf("a search out of time = %+v, %v; want it to say it stopped", summary, err)
	}
}

// TestIngestUnhookedHoldsTheStoreInShortBatches: a long transcript is stored 500
// requests at a time, the store left to the other writers between two batches,
// and counts as read only once the last of them is in.
func TestIngestUnhookedHoldsTheStoreInShortBatches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := openTestStore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeHome(t, root, filepath.Join(root, ".claude.json"), "acct-1")
	const requests = 1001
	var transcript strings.Builder
	for n := range requests {
		transcript.WriteString(usageLine(fmt.Sprintf("m%04d", n), 1))
	}
	writeFile(t, filepath.Join(root, "projects", "-p", "long.jsonl"), transcript.String())
	search := UnhookedSearch{Roots: []string{root}, Since: time.Now().Add(-time.Hour), Budget: time.Minute}
	var stored []int
	cut := true
	saved := pauseClock
	t.Cleanup(func() { pauseClock = saved })
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) {
		stored = append(stored, count(t, store, "unhooked_requests"))
		if n := count(t, store, "unhooked_files"); n != 0 {
			t.Errorf("transcripts marked read at a pause = %d, want 0", n)
		}
		if cut {
			cancel()
		}
	}}
	if summary, err := store.IngestUnhooked(ctx, search); err == nil || summary.Files != 0 {
		t.Errorf("an ingest cut at its first pause = %+v, %v; want an error and no file read", summary, err)
	}
	cut = false
	if summary, err := store.IngestUnhooked(context.Background(), search); err != nil || summary.Files != 1 {
		t.Errorf("the ingest after it = %+v, %v; want the transcript read", summary, err)
	}
	if want := []int{500, 500, 1000}; !slices.Equal(stored, want) {
		t.Errorf("requests stored at each pause = %v, want %v", stored, want)
	}
	if n, files := count(t, store, "unhooked_requests"), count(t, store, "unhooked_files"); n != requests || files != 1 {
		t.Errorf("stored = %d requests of %d transcripts, want %d of 1", n, files, requests)
	}
}

// TestIngestUnhookedCountsTheTranscriptsMarkedBeforeAFailure: two transcripts
// share one 500-row batch and the rest of the second goes in the next.
func TestIngestUnhookedCountsTheTranscriptsMarkedBeforeAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := openTestStore(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeHome(t, root, filepath.Join(root, ".claude.json"), "acct-1")
	for name, requests := range map[string]int{"a": 10, "b": 700} {
		var transcript strings.Builder
		for n := range requests {
			transcript.WriteString(usageLine(fmt.Sprintf("%s%04d", name, n), 1))
		}
		writeFile(t, filepath.Join(root, "projects", "-p", name+".jsonl"), transcript.String())
	}
	saved := pauseClock
	t.Cleanup(func() { pauseClock = saved })
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) { cancel() }}
	summary, err := store.IngestUnhooked(ctx, UnhookedSearch{Roots: []string{root}, Since: time.Now().Add(-time.Hour), Budget: time.Minute})
	if marked := count(t, store, "unhooked_files"); err == nil || marked != 1 || summary.Files != marked {
		t.Errorf("a cut ingest = %+v, %v with %d transcripts marked read; want an error and that 1 counted", summary, err, marked)
	}
}
