package callmeter

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// TestWriteBatchesEndsAWriteByItsRowsAndItsTime: a write ends at 500 rows or
// once its time is up, whichever comes first, always takes one row, and every
// row is written once.
func TestWriteBatchesEndsAWriteByItsRowsAndItsTime(t *testing.T) {
	saved := ShortWrite
	t.Cleanup(func() { ShortWrite = saved })
	for _, tc := range []struct {
		name  string
		limit time.Duration
		rows  int
		want  []int // rows of each write
	}{
		{"no row", time.Hour, 0, nil},
		{"a full write", time.Hour, 500, []int{500}},
		{"a row more", time.Hour, 501, []int{500, 1}},
		{"no time", 0, 3, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ShortWrite = tc.limit
			var got, seen []int
			rows := make([]int, tc.rows)
			for i := range rows {
				rows[i] = i
			}
			written := 0
			b := &Backfiller{Store: openTestStore(t), Pause: func() {
				got = append(got, len(seen)-written)
				written = len(seen)
			}}
			changed, also, err := WriteBatches(context.Background(), b.Write, rows, func(_ *Tx, row int) (int64, int64, error) {
				seen = append(seen, row)
				return 1, 2, nil
			})
			if err != nil || changed != int64(tc.rows) || also != int64(2*tc.rows) || !slices.Equal(got, tc.want) || !slices.Equal(seen, rows) {
				t.Errorf("WriteBatches = %d, %d, %v; writes of %v rows, want %v, each row once", changed, also, err, got, tc.want)
			}
		})
	}
}

// TestBackfillStepsWriteThroughWriteBatches: a column's backfill ends its
// writes as WriteBatches does, never all its rows in one.
func TestBackfillStepsWriteThroughWriteBatches(t *testing.T) {
	saved := ShortWrite
	t.Cleanup(func() { ShortWrite = saved })
	ShortWrite = 0
	store := openTestStore(t)
	if _, err := store.DB().Exec("INSERT INTO calls (tool_use_id, error) VALUES ('c1', ?1), ('c2', ?1)", OutcomeRejectedByUser); err != nil {
		t.Fatal(err)
	}
	var flagged []int
	b := &Backfiller{Store: store, Pause: func() { flagged = append(flagged, count(t, store, "calls WHERE is_interrupt = 1")) }}
	got, err := b.Interrupts(context.Background())
	if want := (BackfillCount{Kind: BackfillInterrupt, Done: 2}); err != nil || got != want || !slices.Equal(flagged, []int{1, 2}) {
		t.Errorf("Interrupts = %+v, %v; flagged after each write %v; want %+v, [1 2]", got, err, flagged, want)
	}
}

// TestBackfillTranscriptsWritesALongEndedChatInBatches: a chat only its lost
// call has read again is written in the batches any quiet chat gets, the step
// that gives the call back last, so a cut run is finished by the next.
func TestBackfillTranscriptsWritesALongEndedChatInBatches(t *testing.T) {
	store, start := openTestStore(t), time.Now().Add(-3*time.Hour)
	main := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj", "sess-1.jsonl")
	lines := []string{toolUseLine("msg_lost", "toolu_lost", 5, start.Add(time.Second)),
		quietResultLine("toolu_lost", failedResult, true, start.Add(1500*time.Millisecond))}
	for n := range 60 {
		lines = append(lines, textLine("msg_"+string(rune('A'+n)), secretMessage, 5, start.Add(time.Duration(n+2)*time.Second)))
	}
	writeFile(t, main, strings.Join(lines, "\n")+"\n")
	if err := os.Chtimes(main, start, start); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO sessions (session_id, first_ts, last_ts, transcript_path, end_reason) VALUES ('sess-1', ?1, ?1, ?2, 'other');
		INSERT INTO events (event_id, event, ts, session_id) VALUES ('end', 'SessionEnd', ?1, 'sess-1');
		INSERT INTO requests (request_id, session_id, ts, stop_reason, calls, pending) VALUES ('msg_lost', 'sess-1', ?1, 'tool_use', 0, 0)`,
		start.UnixMilli(), main); err != nil {
		t.Fatal(err)
	}
	var stored, calls []int
	saved := pauseClock
	t.Cleanup(func() { pauseClock = saved })
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) {
		stored, calls = append(stored, count(t, store, "requests")), append(calls, count(t, store, "calls"))
	}}
	b := &Backfiller{Store: store}
	got, skipped, err := b.Transcripts(context.Background())
	if want := (BackfillCount{Kind: BackfillTranscript, Done: 1}); err != nil || got != want || len(skipped) != 0 {
		t.Errorf("Transcripts = %+v, %v, %v; want %+v", got, skipped, err, want)
	}
	if !slices.Equal(stored, []int{1, 3, 7, 15}) || !slices.Equal(calls, []int{0, 0, 0, 0}) {
		t.Errorf("requests and calls at each pause = %v, %v; want [1 3 7 15] and no call yet", stored, calls)
	}
	if requests, calls := count(t, store, "requests"), count(t, store, "calls"); requests != 61 || calls != 1 {
		t.Errorf("requests, calls = %d, %d; want 61, 1", requests, calls)
	}
}

// TestBackfillTranscriptsPausesBetweenChats: the hooks get the store between
// two chats, and a finished backfill has nothing left.
func TestBackfillTranscriptsPausesBetweenChats(t *testing.T) {
	store, start := openTestStore(t), time.Now().Add(-3*time.Hour)
	projects := filepath.Join(t.TempDir(), "projects", "-tmp-demo-proj")
	for _, n := range []string{"1", "2"} {
		main := filepath.Join(projects, "sess-"+n+".jsonl")
		writeFile(t, main, toolUseLine("msg_"+n, "toolu_"+n, 5, start.Add(time.Second))+"\n"+
			quietResultLine("toolu_"+n, failedResult, true, start.Add(2*time.Second))+"\n")
		if err := os.Chtimes(main, start, start); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(`INSERT INTO sessions (session_id, first_ts, last_ts, transcript_path, end_reason) VALUES (?1, ?2, ?2, ?3, 'other');
			INSERT INTO events (event_id, event, ts, session_id) VALUES ('end-' || ?1, 'SessionEnd', ?2, ?1);
			INSERT INTO requests (request_id, session_id, ts, stop_reason, calls, pending) VALUES (?4, ?1, ?2, 'tool_use', 0, 0)`,
			"sess-"+n, start.UnixMilli(), main, "msg_"+n); err != nil {
			t.Fatal(err)
		}
	}
	var calls []int
	saved := pauseClock
	t.Cleanup(func() { pauseClock = saved })
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) { calls = append(calls, count(t, store, "calls")) }}
	b := &Backfiller{Store: store}
	for _, want := range []BackfillCount{{Kind: BackfillTranscript, Done: 2}, {Kind: BackfillTranscript}} {
		got, skipped, err := b.Transcripts(context.Background())
		if err != nil || got != want || len(skipped) != 0 {
			t.Errorf("Transcripts = %+v, %v, %v; want %+v", got, skipped, err, want)
		}
	}
	if !slices.Equal(calls, []int{1}) {
		t.Errorf("calls stored at each pause = %v, want [1]", calls)
	}
	if n := count(t, store, "calls WHERE tool_use_id = 'toolu_1' AND request_id = 'msg_1'"); n != 1 || count(t, store, "requests WHERE calls = 1") != 2 {
		t.Errorf("call toolu_1 rows = %d, requests with a call = %d; want 1, 2", n, count(t, store, "requests WHERE calls = 1"))
	}
}
