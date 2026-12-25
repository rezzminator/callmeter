package report

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/selfcheck"
)

// TestLookedAt: the first line names the window, the runs, the losses with
// their cause and the chats without cost; a window nothing was recorded in is
// an answer that could not be given, never an empty one.
func TestLookedAt(t *testing.T) {
	const counts = `INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts) VALUES (?1 - ?1 % 3600000, ?2, ?3, ?4, ?5, 0, 0, 0, ?6, ?1)`
	day := testNow.Add(-24 * time.Hour)
	for _, tc := range []struct {
		name  string
		since time.Time
		seed  func(run func(query string, args ...any))
		want  string
		why   string // of a *NotLooked
	}{
		{"every run counted, two causes", day, func(run func(string, ...any)) {
			run(counts, ms(time.Hour), "hook.PostToolUse", "done", "stored", 10, ms(48*time.Hour))
			run(counts, ms(time.Hour), "hook.PostToolUse", "failed", "store-busy", 2, ms(time.Hour))
			run(counts, ms(time.Hour), "hook.Stop", "cut", "signal", 1, ms(time.Hour))
			run(counts, ms(time.Hour), "report.cost", "failed", "command-failed", 5, ms(time.Hour)) // no hook run
			run(counts, ms(25*time.Hour), "hook.Stop", "failed", "panic", 7, ms(48*time.Hour))      // before the window
			run(`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', ?, ?)`, ms(time.Hour), ms(3*time.Minute))
			run(`INSERT INTO requests (request_id, session_id, ts, pending) VALUES ('r1', 's1', ?, 1)`, ms(time.Hour))
			run(`INSERT INTO requests (request_id, session_id, ts, pending) VALUES ('r2', 's2', ?, 1), ('r3', 's2', ?, 0)`, ms(time.Hour), ms(time.Hour))
		}, "looked at: since 2026-09-22 12:00 UTC, 13 hook runs, last event 3 min ago; lost 3 (most: store-busy); 1 chats without cost; not yet compared with transcripts", ""},
		{"counting began inside the window", day, func(run func(string, ...any)) {
			run(counts, ms(time.Hour), "hook.Stop", "done", "stored", 1, ms(2*time.Hour))
			run(`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', ?, ?)`, ms(time.Hour), ms(59*time.Second))
		}, "looked at: since 2026-09-22 12:00 UTC, 1 hook runs (counted since 2026-09-23 10:00 UTC), last event 59 s ago; lost 0; 0 chats without cost; not yet compared with transcripts", ""},
		{"nothing counted yet, a loss known by its fault", time.Time{}, func(run func(string, ...any)) {
			run(`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', ?, ?)`, ms(time.Hour), ms(2*time.Hour))
			run(`INSERT INTO faults (ts, stage, error) VALUES (?, 'terminated', 'terminated by SIGTERM')`, ms(time.Hour))
			run(`INSERT INTO faults (ts, stage, error) VALUES (?, 'parse', 'no loss')`, ms(time.Hour))
		}, "looked at: all time, 0 hook runs counted yet, last event 2 h ago; lost 1 (signal); 0 chats without cost; not yet compared with transcripts", ""},
		{"losses from before counting, each labelled by its fault's text", time.Time{}, func(run func(string, ...any)) {
			run(`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', ?, ?)`, ms(time.Hour), ms(2*time.Hour))
			run(`INSERT INTO faults (ts, stage, error) VALUES (?1, 'terminated', 'Stop: terminated by store busy (pid 7)'),
				(?1, 'terminated', 'PostToolUse: terminated by store busy (pid 8)'), (?1, 'terminated', 'Stop: terminated by SIGTERM (pid 9)')`, ms(time.Hour))
		}, "looked at: all time, 0 hook runs counted yet, last event 2 h ago; lost 3 (most: store-busy); 0 chats without cost; not yet compared with transcripts", ""},
		{"an empty store", time.Time{}, func(func(string, ...any)) {}, "", "could not look: no hook run was ever recorded here"},
		{"the last event before the window", day, func(run func(string, ...any)) {
			run(`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', ?, ?)`, ms(80*time.Hour), ms(72*time.Hour))
		}, "", "could not look: no hook run since 2026-09-22 12:00 UTC, the last event is 3 days old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t)
			tc.seed(func(query string, args ...any) { exec(t, store, query, args...) })
			got, err := LookedAt(context.Background(), store, Filter{Since: tc.since}, testNow)
			var not *NotLooked
			switch {
			case tc.why != "" && (!errors.As(err, &not) || err.Error() != tc.why):
				t.Errorf("error = %v, want the *NotLooked %q", err, tc.why)
			case tc.why == "" && err != nil:
				t.Fatalf("LookedAt: %v", err)
			}
			if got != tc.want {
				t.Errorf("line = %q\nwant   %q", got, tc.want)
			}
		})
	}
}

func TestComparedSaysHowOldTheLastComparisonIs(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, file, want string
	}{
		{"none stored", "", "not yet compared with transcripts"},
		{"fresh", `{"ts":1796896800000,"compared":20,"differ":2}`, "compared with transcripts 2 h ago, 2 of 20 differ"},
		{"old", `{"ts":1796122800000,"compared":20}`, "compared with transcripts 9 days ago, 0 of 20 differ (over 7 days old)"},
		{"unreadable", `{broken`, "could not look at the comparison with transcripts"},
	} {
		home := t.TempDir()
		if c.file != "" {
			path := selfcheck.ReconcilePath(home)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(c.file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := compared(home, now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestRecordingLossNamesTheCauseCountLossesDoes: the view recording_loss and
// the reports label a loss from before runs were counted alike.
func TestRecordingLossNamesTheCauseCountLossesDoes(t *testing.T) {
	t.Run("a loss filled in from the transcript is none", func(t *testing.T) {
		store := openStore(t)
		exec(t, store, `INSERT INTO run_counts VALUES (?1, 'hook.Stop', 'lost', 'recovered', 3, 0, 0, 0, ?1, ?1)`, ms(time.Hour))
		if losses, err := CountLosses(context.Background(), store, 0); err != nil || losses.Lost != 0 || len(losses.causes) != 0 {
			t.Errorf("CountLosses = %+v, %v; want nothing lost", losses, err)
		}
		var got string
		if err := store.DB().QueryRow("SELECT lost || ' ' || COALESCE(cause, '-') FROM recording_loss").Scan(&got); err != nil || got != "3 -" {
			t.Errorf("recording_loss lost and cause = %q, %v; want 3 -", got, err)
		}
	})
	for _, tc := range []struct{ stage, fault, want string }{
		{"binary", "Stop: binary missing", "binary-missing"},
		{"binary", "Stop: terminated by store busy", "binary-missing"},
		{"terminated", "Stop: terminated by store busy (pid 7)", "store-busy"},
		{"terminated", "Stop: terminated by SIGTERM (pid 9)", "signal"},
		{"terminated", "terminated by store busy", "signal"},
	} {
		t.Run(tc.stage+" "+tc.fault, func(t *testing.T) {
			store := openStore(t)
			exec(t, store, "INSERT INTO faults (ts, stage, error) VALUES (?, ?, ?)", ms(time.Hour), tc.stage, tc.fault)
			losses, err := CountLosses(context.Background(), store, 0)
			if err != nil || !slices.Equal(losses.causes, []string{tc.want}) {
				t.Errorf("CountLosses causes = %q, %v; want %q", losses.causes, err, tc.want)
			}
			var cause string
			if err := store.DB().QueryRow("SELECT cause FROM recording_loss").Scan(&cause); err != nil || cause != tc.want {
				t.Errorf("recording_loss cause = %q, %v; want %q", cause, err, tc.want)
			}
		})
	}
}
