package callmeter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ledgerWant is what one run of a report's ingest must say: Bytes and Files
// what it read, the rest over the whole ledger however little that was.
type ledgerWant struct {
	Bytes                                             int64
	Files, Rows, Faults, Held, Unrecorded, Side, Left int
}

func wanted(s LedgerSummary) ledgerWant {
	return ledgerWant{s.BytesRead, s.FilesRead, s.Rows, s.Faults, s.Held, s.HeldUnrecorded, s.Side, s.FilesLeft + s.TranscriptsLeft + s.CallsLeft}
}

// appendText adds text, no newline of its own, to the ledger file.
func (e *ledgerEnv) appendText(text string) {
	e.t.Helper()
	path := filepath.Join(e.dir, ledgerSession+".jsonl")
	data, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(path, append(data, text...), 0o600)
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

// touch moves path's time an hour on, as any later write would.
func (e *ledgerEnv) touch(path string) {
	e.t.Helper()
	info, err := os.Stat(path)
	if err == nil {
		err = os.Chtimes(path, info.ModTime().Add(time.Hour), info.ModTime().Add(time.Hour))
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

// TestIngestLedgerReadsOnlyWhatIsNew: after a first run over a ledger file of
// calls 1 to 3, the first two held by the main transcript, each later run reads
// the bytes added since and no other, or a replaced file from its start, and
// its counts still cover the whole ledger. The requests end as one run over the
// last state of the files leaves them.
func TestIngestLedgerReadsOnlyWhatIsNew(t *testing.T) {
	type step struct {
		change func(e *ledgerEnv)
		want   func(e *ledgerEnv) ledgerWant
	}
	ledgerPath := func(e *ledgerEnv) string { return filepath.Join(e.dir, ledgerSession+".jsonl") }
	const agent = "a0000000000000002"
	appended := func(want ledgerWant, line func(e *ledgerEnv) string) step {
		return step{func(e *ledgerEnv) { e.append(line(e)) }, func(e *ledgerEnv) ledgerWant {
			want.Bytes, want.Files = byteLen(line(e)), 1
			return want
		}}
	}
	exactly := func(want ledgerWant) func(*ledgerEnv) ledgerWant { return func(*ledgerEnv) ledgerWant { return want } }
	sample := func(n int) func(*ledgerEnv) string { return func(e *ledgerEnv) string { return e.sample[n-1] } }
	for _, tc := range []struct {
		name  string
		steps []step
		// leaves names what an earlier run stored that the last files no longer
		// hold, so no single run over them would: the requests stay, uncounted.
		leaves bool
	}{
		{name: "nothing", steps: []step{{func(*ledgerEnv) {}, exactly(ledgerWant{Rows: 3, Held: 2, Side: 1})}}},
		{name: "a line", steps: []step{appended(ledgerWant{Rows: 4, Held: 2, Side: 2}, sample(5))}},
		{name: "a line that is no call, counted again by no later run", steps: []step{
			appended(ledgerWant{Rows: 3, Faults: 1, Held: 2, Side: 1}, func(*ledgerEnv) string { return `["not","an","object"]` }),
			{func(*ledgerEnv) {}, exactly(ledgerWant{Rows: 3, Faults: 1, Held: 2, Side: 1})},
			appended(ledgerWant{Rows: 4, Faults: 1, Held: 2, Side: 2}, sample(5)),
		}},
		{name: "half a line, then the rest", steps: []step{
			{func(e *ledgerEnv) { e.appendText(e.sample[4][:40]) }, exactly(ledgerWant{Files: 1, Rows: 3, Held: 2, Side: 1})},
			{func(e *ledgerEnv) { e.appendText(e.sample[4][40:] + "\n") }, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[4]), Files: 1, Rows: 4, Held: 2, Side: 2}
			}},
		}},
		{name: "a better line of a side call", steps: []step{
			appended(ledgerWant{Rows: 4, Held: 2, Side: 2}, func(e *ledgerEnv) string {
				return e.line(7, map[string]any{"cost_usd_micros": nil, "join": "span"})
			}),
			appended(ledgerWant{Rows: 4, Held: 2, Side: 2}, sample(7)),
		}},
		{name: "a lesser line of a held call and of a side call", steps: []step{
			appended(ledgerWant{Rows: 3, Held: 2, Side: 1}, func(e *ledgerEnv) string {
				return e.line(1, map[string]any{"cost_usd_micros": 1, "join": "log"})
			}),
			appended(ledgerWant{Rows: 3, Held: 2, Side: 1}, func(e *ledgerEnv) string {
				return e.line(3, map[string]any{"cost_usd_micros": 1, "join": "log"})
			}),
		}},
		{name: "a transcript line and its request, of a side call", steps: []step{
			{func(e *ledgerEnv) { e.transcribe("", 1, 2, 3); e.storeRequest(3, false) }, exactly(ledgerWant{Rows: 3, Held: 3})},
		}},
		{name: "a call its transcript holds, then its request", steps: []step{
			{func(e *ledgerEnv) { e.transcribe(agent, 4); e.append(e.sample[3]) }, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[3]), Files: 1, Rows: 4, Held: 3, Unrecorded: 1, Side: 1}
			}},
			{func(e *ledgerEnv) { e.storeRequest(4, false) }, exactly(ledgerWant{Rows: 4, Held: 3, Side: 1})},
		}},
		{name: "a call whose transcript is deleted before its request is stored", steps: []step{
			{func(e *ledgerEnv) { e.transcribe(agent, 4); e.append(e.sample[3]) }, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[3]), Files: 1, Rows: 4, Held: 3, Unrecorded: 1, Side: 1}
			}},
			{func(e *ledgerEnv) {
				if err := os.Remove(SubagentTranscriptPath(filepath.Join(e.proj, ledgerSession+".jsonl"), agent)); err != nil {
					e.t.Fatal(err)
				}
			}, exactly(ledgerWant{Rows: 4, Held: 2, Side: 2})},
		}},
		{name: "a shorter file", leaves: true, steps: []step{
			{func(e *ledgerEnv) { e.writeLedger(ledgerSession, e.sample[:2]...) }, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[:2]...), Files: 1, Rows: 2, Held: 2}
			}},
		}},
		{name: "another file of the same size", leaves: true, steps: []step{
			{func(e *ledgerEnv) {
				e.writeLedger(ledgerSession, e.sample[0], e.sample[1], strings.Replace(e.sample[2], sampleRequestID(3), sampleRequestID(5), 1))
				e.touch(ledgerPath(e))
			}, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[:3]...), Files: 1, Rows: 3, Held: 2, Side: 1}
			}},
		}},
		{name: "another, longer file", leaves: true, steps: []step{
			{func(e *ledgerEnv) { e.writeLedger(ledgerSession, e.sample[4:11]...) }, func(e *ledgerEnv) ledgerWant {
				return ledgerWant{Bytes: byteLen(e.sample[4:11]...), Files: 1, Rows: 7, Side: 7}
			}},
		}},
		{name: "no file any more", leaves: true, steps: []step{
			{func(e *ledgerEnv) {
				if err := os.Remove(ledgerPath(e)); err != nil {
					e.t.Fatal(err)
				}
			}, exactly(ledgerWant{})},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := func() *ledgerEnv {
				e := newLedgerEnv(t)
				e.writeLedger(ledgerSession, e.sample[:3]...)
				e.transcribe("", 1, 2)
				e.storeRequest(1, true)
				e.storeRequest(2, true)
				return e
			}
			e, once := start(), start()
			if got, want := wanted(e.ingest()), (ledgerWant{Bytes: byteLen(e.sample[:3]...), Files: 1, Rows: 3, Held: 2, Side: 1}); got != want {
				t.Fatalf("first run = %+v, want %+v", got, want)
			}
			first := e.requestsDump()
			var last ledgerWant
			for i, s := range tc.steps {
				s.change(e)
				s.change(once)
				last = s.want(e)
				if got := wanted(e.ingest()); got != last {
					t.Errorf("run %d = %+v, want %+v", i+2, got, last)
				}
			}
			if tc.leaves {
				for _, request := range strings.Split(first, ",") {
					if !strings.Contains(e.requestsDump(), request) {
						t.Errorf("request %s of the first run is gone:\n%s", request, e.requestsDump())
					}
				}
				return
			}
			got := wanted(once.ingest())
			last.Bytes, last.Files, got.Bytes, got.Files = 0, 0, 0, 0
			if got != last {
				t.Errorf("one run over the last state = %+v, want the same counts %+v", got, last)
			}
			if stepwise, single := e.requestsDump(), once.requestsDump(); stepwise != single {
				t.Errorf("requests differ from one run over the last state:\nruns %s\none  %s", stepwise, single)
			}
		})
	}
}

// TestIngestLedgerReadsATranscriptOnce: a transcript is read again only when its
// size or time changed, and then from where the last run stopped, unless it was
// replaced. Its first line, already read, is rewritten in place to name call 2,
// so only a run that reads it again finds call 2 held.
func TestIngestLedgerReadsATranscriptOnce(t *testing.T) {
	assistant := func(n int) string {
		return fmt.Sprintf(`{"type":"assistant","requestId":%q,"message":{"id":"msg_invented_%d"}}`+"\n", sampleRequestID(n), n)
	}
	pad := `{"type":"user","text":"` + strings.Repeat("x", 2*ledgerTail) + `"}` + "\n"
	for _, tc := range []struct {
		name    string
		then    string
		changed bool
		side    []int
	}{
		{"unchanged", assistant(2) + strings.ReplaceAll(pad, "x", "y"), false, []int{2, 5}},
		{"grown", assistant(1) + pad + assistant(5), true, []int{2}},
		{"shorter", assistant(2), true, []int{5}},
		{"replaced by a longer one of the same bytes before the offset", assistant(2) + pad + strings.ReplaceAll(pad, "x", "y"), true, []int{5}},
		{"replaced before its end by one of its size", assistant(2) + pad, true, []int{5}},
		{"replaced to its end", assistant(2) + strings.ReplaceAll(pad, "x", "y"), true, []int{5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLedgerEnv(t)
			e.transcribe("", 1)
			main := filepath.Join(e.proj, ledgerSession+".jsonl")
			write := func(text string) {
				t.Helper()
				if err := os.WriteFile(main, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(assistant(1) + pad)
			info, err := os.Stat(main)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []int{1, 2, 5} {
				e.storeRequest(n, false)
			}
			e.writeLedger(ledgerSession, e.sample[0], e.sample[2])
			if got := e.ingest(); got.Held != 1 || got.Side != 1 {
				t.Fatalf("first run = %+v, want call 1 held and call 3 a side call", got)
			}
			write(tc.then)
			if err := os.Chtimes(main, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if tc.changed {
				e.touch(main)
			}
			e.append(e.sample[1], e.sample[4])
			e.ingest()
			want := []string{sampleRequestID(3)}
			for _, n := range tc.side {
				want = append(want, sampleRequestID(n))
			}
			got := keys(t, e.store.DB(), "SELECT request_id FROM requests WHERE source = 'ledger'")
			if len(strings.Split(got, ",")) != len(want) {
				t.Fatalf("side calls = %s, want %v", got, want)
			}
			for _, id := range want {
				if !strings.Contains(got, id) {
					t.Errorf("side calls = %s, want %v", got, want)
				}
			}
		})
	}
}

// threeLedgers writes three sessions' ledger files; the first one's calls 1, 2
// and 4 are held by its two transcripts.
func (e *ledgerEnv) threeLedgers() {
	e.t.Helper()
	e.writeLedger(ledgerSession, e.sample[:5]...)
	e.transcribe("", 1, 2)
	e.transcribe("a0000000000000002", 4)
	for _, n := range []int{1, 2, 4} {
		e.storeRequest(n, false)
	}
	for i, session := range []string{"00000000-0000-4000-8000-0000000000b1", "00000000-0000-4000-8000-0000000000b2"} {
		var lines []string
		for n := 6 + 3*i; n < 9+3*i; n++ {
			lines = append(lines, e.line(n, map[string]any{"session_id": session}))
		}
		e.writeLedger(session, lines...)
	}
}

// TestIngestLedgerGoesOnWhereABoundedRunStopped: a run past its bound names
// what it left and keeps what it read; the next ones go on from there, and the
// store ends as one unbounded run leaves it.
func TestIngestLedgerGoesOnWhereABoundedRunStopped(t *testing.T) {
	whole := newLedgerEnv(t)
	whole.threeLedgers()
	want := wanted(whole.ingest())
	if want.Rows != 11 || want.Held != 3 || want.Side != 8 || want.Left != 0 {
		t.Fatalf("unbounded run = %+v, want 11 calls, 3 held, 8 side calls, nothing left", want)
	}
	for _, tc := range []struct {
		name  string
		scope LedgerScope
		left  []int // ledger files left by each run
	}{
		{"by its time", LedgerScope{Budget: time.Nanosecond}, []int{2, 1, 0}},
		{"to two files", LedgerScope{Files: 2}, []int{1, 0}},
		{"to every file", LedgerScope{Files: 3, Budget: time.Hour, Limit: time.Hour}, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLedgerEnv(t)
			e.threeLedgers()
			var got ledgerWant
			for run, left := range tc.left {
				sum, err := e.store.IngestLedgerScoped(context.Background(), e.dir, e.now, tc.scope)
				if err != nil || sum.FilesLeft != left || sum.Files != 3 {
					t.Fatalf("run %d = %+v, %v; want %d of 3 files left", run+1, sum, err, left)
				}
				got = wanted(sum)
			}
			got.Bytes, got.Files = want.Bytes, want.Files
			if got != want {
				t.Errorf("last run = %+v, want the counts of one unbounded run %+v", got, want)
			}
			if bounded, single := e.requestsDump(), whole.requestsDump(); bounded != single {
				t.Errorf("requests differ from one unbounded run:\nbounded %s\none     %s", bounded, single)
			}
		})
	}
	// Cut at once, a run reads nothing, says so, and changes no request.
	e := newLedgerEnv(t)
	e.threeLedgers()
	before := e.requestsDump()
	sum, err := e.store.IngestLedgerScoped(context.Background(), e.dir, e.now, LedgerScope{Limit: time.Nanosecond})
	if err != nil || sum.FilesLeft != 3 || sum.BytesRead != 0 || e.requestsDump() != before {
		t.Errorf("a run cut at once = %+v, %v; want 3 files left, none read, no request changed", sum, err)
	}
}

// TestIngestLedgerSurvivesAKillBetweenItsWrites: whichever write a run dies
// before, the next run leaves the store and its counts as a run never killed
// does: no call lost, none counted twice.
func TestIngestLedgerSurvivesAKillBetweenItsWrites(t *testing.T) {
	whole := newLedgerEnv(t)
	whole.threeLedgers()
	want := wanted(whole.ingest())
	killed := errors.New("killed")
	for at := 0; ; at++ {
		e := newLedgerEnv(t)
		e.threeLedgers()
		writes := 0
		_, err := e.store.IngestLedgerScoped(context.Background(), e.dir, e.now, LedgerScope{
			Write: func(ctx context.Context, fn func(*Tx) error) error {
				if writes == at {
					return killed
				}
				writes++
				return e.store.Batch(ctx, fn)
			},
		})
		if err == nil {
			if at < 8 { // two writes to a ledger file, one of transcripts, one of settled calls
				t.Fatalf("a run made %d writes, want 8 or more", at)
			}
			return
		}
		if !errors.Is(err, killed) {
			t.Fatal(err)
		}
		got := wanted(e.ingest())
		got.Bytes, got.Files = want.Bytes, want.Files
		if got != want {
			t.Errorf("killed before write %d, then run again = %+v, want %+v", at+1, got, want)
		}
		if after, single := e.requestsDump(), whole.requestsDump(); after != single {
			t.Errorf("killed before write %d: requests differ from a run never killed:\nkilled %s\none    %s", at+1, after, single)
		}
	}
}

// TestLedgerRowsOutliveUpkeep: redact, its check and a prune run over a store
// holding every kind of ledger row and leave them as they are, so the next run
// reads nothing again; calls the prune took are not brought back.
func TestLedgerRowsOutliveUpkeep(t *testing.T) {
	ctx := context.Background()
	e := newLedgerEnv(t)
	e.threeLedgers()
	e.transcribe("a0000000000000002", 4, 5) // call 5's request is not stored yet
	e.transcribe("", 1, 2, 15)              // call 15's only line can still get a better one
	e.storeRequest(15, true)
	e.append(e.line(15, map[string]any{"join": "log"}))
	want := wanted(e.ingest())
	bookkeeping := func() string {
		return keys(t, e.store.DB(), `SELECT 'file ' || file_id || ' ' || kind || ' ' || read_to || ' ' || calls FROM ledger_files
			UNION ALL SELECT 'call ' || request_id || ' ' || state FROM ledger_calls
			UNION ALL SELECT 'hold ' || request_id || ' ' || message_id FROM ledger_holds ORDER BY 1`)
	}
	kept := bookkeeping()
	for _, held := range []string{"file 1 ledger", "transcript", callSide, callWaiting, callHeld, "hold " + sampleRequestID(5)} {
		if !strings.Contains(kept, held) {
			t.Fatalf("bookkeeping lacks a %q row:\n%s", held, kept)
		}
	}
	if _, err := e.store.DB().Exec("INSERT INTO requests (request_id, ts) VALUES ('msg_expired', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Backfiller{Store: e.store}).Redact(ctx); err != nil {
		t.Fatal(err)
	}
	if findings, err := Check(ctx, e.store.DB()); err != nil || len(findings) != 0 {
		t.Errorf("Check = %+v, %v; want nothing found", findings, err)
	}
	if removed, err := e.store.Prune(ctx, e.now.Add(-testRetention)); err != nil || removed != 1 {
		t.Errorf("Prune = %d, %v; want the one expired request", removed, err)
	}
	if after := bookkeeping(); after != kept {
		t.Errorf("upkeep changed the bookkeeping:\nbefore %s\nafter  %s", kept, after)
	}
	want.Bytes, want.Files = 0, 0
	if got := wanted(e.ingest()); got != want {
		t.Errorf("the next run = %+v, want nothing read and %+v", got, want)
	}
	// Every call is past the retention two hours later than it.
	e.now = e.now.Add(testRetention + 2*time.Hour)
	if _, err := e.store.Prune(ctx, e.now.Add(-testRetention)); err != nil {
		t.Fatal(err)
	}
	if got := wanted(e.ingest()); got.Rows != 0 || got.Side != 0 || got.Bytes != 0 {
		t.Errorf("a run after the prune took every call = %+v, want none counted, none read", got)
	}
	if n, _ := e.sum("1 = 1"); n != 0 {
		t.Errorf("requests = %d, want none brought back", n)
	}
}
