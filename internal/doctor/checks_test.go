package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/selfcheck"
)

func TestEveryAlarmNamesEveryField(t *testing.T) {
	if len(Alarms) == 0 {
		t.Fatal("no alarm registered")
	}
	for _, alarm := range Alarms {
		v := reflect.ValueOf(alarm)
		for i := range v.NumField() {
			if v.Field(i).String() == "" {
				t.Errorf("alarm %q: field %s is empty", alarm.ID, v.Type().Field(i).Name)
			}
		}
	}
}

func TestAnnounceSaysEachCauseOnceAndItsEndOnce(t *testing.T) {
	dir := t.TempDir()
	home, logs := filepath.Join(dir, "state"), filepath.Join(dir, "logs")
	for _, d := range []string{home, logs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	committed := now.Add(-time.Hour)
	if err := outcome.Beat(home, committed); err != nil {
		t.Fatal(err)
	}
	const (
		full   = "callmeter records nothing on this machine: the store's disk is full — run `callmeter doctor`"
		broken = "callmeter records nothing on this machine: the store is corrupt — run `callmeter doctor`"
		again  = "callmeter records again"
		roomy  = "callmeter: the disk it records on has room again"
	)
	low := strconv.FormatInt(1<<62, 10) // no disk has this much free
	for _, step := range []struct {
		name    string
		word    outcome.Word
		cause   outcome.Cause
		env     map[string]string
		at      time.Time
		marker  bool // the wrapper said its binary could not run
		want    string
		beating string
	}{
		{name: "a run that records", word: outcome.Done, cause: outcome.Stored, beating: "ok"},
		{name: "one busy store", word: outcome.Failed, cause: outcome.StoreBusy, beating: "ok"},
		{name: "a run stopped by a signal", word: outcome.Cut, cause: outcome.Signal, beating: "ok"},
		{name: "switched off", word: outcome.Failed, cause: outcome.StoreFull, env: map[string]string{envAlarms: "off"}, beating: "ok"},
		{name: "the store is full", word: outcome.Failed, cause: outcome.StoreFull, want: full, beating: alarmStopped},
		{name: "still full", word: outcome.Failed, cause: outcome.StoreFull, beating: alarmStopped},
		{name: "busy while full ends nothing", word: outcome.Failed, cause: outcome.StoreBusy, beating: alarmStopped},
		{name: "another cause", word: outcome.Failed, cause: outcome.StoreCorrupt, want: broken, beating: alarmStopped},
		{name: "recording again", word: outcome.Done, cause: outcome.Stored, want: again, beating: "ok"},
		{name: "the end is said once", word: outcome.Done, cause: outcome.Stored, beating: "ok"},
		{name: "the wrapper's alarm ends", word: outcome.Done, cause: outcome.Stored, marker: true, want: again, beating: "ok"},
		{name: "disk under the limit", word: outcome.Done, cause: outcome.Stored, env: map[string]string{envDiskBytes: low}, want: "free where it records", beating: "ok"},
		{name: "once a day", word: outcome.Done, cause: outcome.Stored, env: map[string]string{envDiskBytes: low}, beating: "ok"},
		{name: "the next day", word: outcome.Done, cause: outcome.Stored, env: map[string]string{envDiskBytes: low}, at: now.Add(24 * time.Hour), want: "free where it records", beating: "ok"},
		{name: "room again", word: outcome.Done, cause: outcome.Stored, env: map[string]string{envDiskBytes: "1"}, want: roomy, beating: "ok"},
		{name: "a dip that is over", word: outcome.Done, cause: outcome.Stored, env: map[string]string{envDiskBytes: "1"}, beating: "ok"},
	} {
		if step.marker {
			if err := os.WriteFile(filepath.Join(logs, binaryMissingMarker), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		env := map[string]string{envDiskBytes: "1"}
		for k, v := range step.env {
			env[k] = v
		}
		at := step.at
		if at.IsZero() {
			at = now
		}
		got, err := Announce(Seen{Getenv: func(k string) string { return env[k] }, Home: home, Logs: logs, Now: at, Word: step.word, Cause: step.cause})
		if step.name == "disk under the limit" || step.name == "the next day" {
			if !strings.HasPrefix(got, "callmeter: only ") || !strings.Contains(got, step.want) {
				t.Fatalf("%s: got %q, err %v", step.name, got, err)
			}
		} else if got != step.want || err != nil {
			t.Fatalf("%s: got %q err %v, want %q", step.name, got, err, step.want)
		}
		line, err := os.ReadFile(outcome.HeartbeatPath(home))
		info, statErr := os.Stat(outcome.HeartbeatPath(home))
		if err != nil || statErr != nil || string(line) != step.beating+"\n" || !info.ModTime().Equal(committed) {
			t.Fatalf("%s: heartbeat %q (%v %v), want %q at its commit's time", step.name, line, err, statErr, step.beating)
		}
	}
	if _, err := os.Stat(filepath.Join(logs, binaryMissingMarker)); !os.IsNotExist(err) {
		t.Fatalf("the wrapper's marker stayed: %v", err)
	}
}

// chatOnDisk writes the transcript of an unrecorded chat, modified a minute ago,
// whose latest entry is at last, beside a store that is days older.
func chatOnDisk(t *testing.T, lab *doctorLab, store *callmeter.Store, session, last string) {
	t.Helper()
	if _, err := store.DB().Exec(`INSERT OR IGNORE INTO sessions(session_id, first_ts, last_ts) VALUES ('older', ?1, ?1)`,
		now.Add(-240*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	path := lab.write(filepath.Join(filepath.Dir(lab.logs), "user", ".claude", "projects", "-demo", session+".jsonl"),
		`{"type":"user","timestamp":"2026-11-29T11:00:00Z"}`+"\n"+`{"type":"assistant","timestamp":"`+last+`"}`+"\n")
	lab.age(path, now.Add(-time.Minute))
}

func TestWatchLines(t *testing.T) {
	ms := now.UnixMilli()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, lab *doctorLab, store *callmeter.Store)
		want  []string
	}{
		{"all is well", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			write := func(path string, v any) {
				if err := selfcheck.Write(path, v); err != nil {
					t.Fatal(err)
				}
			}
			write(selfcheck.ReconcilePath(lab.home), selfcheck.Reconcile{TS: ms - 3_600_000, Compared: 20, Equal: 20, Seed: 5})
			write(selfcheck.RedactPath(lab.home), selfcheck.Redact{TS: ms - 3_600_000})
		}, []string{
			"ok modes: the store and its folder are the owner's alone",
			"ok last-event: the last event was recorded 5m0s ago",
			"ok lost-events: none lost since 2026-11-30T12:00:00Z",
			"ok write-hold: the longest write since 2026-11-30T12:00:00Z held the lock 2500 ms, the limit 2500 ms",
			"ok self-check: 1h0m0s ago: 20 chats compared with transcripts, 0 differ, 0 unknowable (seed 5)",
			"ok redact-check: 1h0m0s ago: 0 values that must not be stored or logged",
		}},
		{"the check found values", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			redact, _ := json.Marshal(selfcheck.Redact{TS: ms - 3_600_000, Found: 2})
			lab.write(selfcheck.RedactPath(lab.home), string(redact))
		}, []string{
			"ok modes: the store and its folder are the owner's alone",
			"ok last-event: the last event was recorded 5m0s ago",
			"ok lost-events: none lost since 2026-11-30T12:00:00Z",
			"ok write-hold: the longest write since 2026-11-30T12:00:00Z held the lock 2500 ms, the limit 2500 ms",
			"WARN self-check: not yet compared with transcripts — fix: run `callmeter selfcheck`",
			"WARN redact-check: 1h0m0s ago: 2 values that must not be stored or logged — fix: run `callmeter redact`, then `callmeter redact --check`",
		}},
		{"a recorded config dir that is gone holds no chat", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			if _, err := store.DB().Exec(`INSERT INTO sessions(session_id, seat_dir, first_ts, last_ts) VALUES ('s1', ?, ?2, ?2)`,
				filepath.Join(lab.logs, "gone-seat"), ms-120_000); err != nil {
				t.Fatal(err)
			}
		}, []string{
			"ok coverage: since 2026-11-30T12:00:00Z: 0 transcripts modified in window, 0 recorded, 0 unrecorded",
		}},
		{"a chat whose file alone changed did not run", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			chatOnDisk(t, lab, store, "touched", "2026-11-30T11:59:59.999Z")
		}, []string{
			"ok coverage: since 2026-11-30T12:00:00Z: 1 transcripts modified in window, 0 recorded, 1 unrecorded",
		}},
		{"a chat that ran unrecorded", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			chatOnDisk(t, lab, store, "touched", "2026-11-30T11:59:59.999Z")
			chatOnDisk(t, lab, store, "ran", "2026-11-30T12:00:00Z")
		}, []string{
			"WARN coverage: 1 chat changed since 2026-11-30T12:00:00Z never recorded, the latest ran in {home}/../user/.claude (no-hook) — fix: check that the plugin is on for that seat, then reload the chat",
		}},
		{"everything wrong", func(t *testing.T, lab *doctorLab, store *callmeter.Store) {
			if _, err := store.DB().Exec(`INSERT INTO run_counts VALUES (?1, 'hook.Stop', 'failed', 'store-full', 2, 0, 0, 2501, ?1, ?1)`, ms-60_000); err != nil {
				t.Fatal(err)
			}
			lab.age(outcome.HeartbeatPath(lab.home), now.Add(-time.Hour))
			transcript := lab.write(filepath.Join(filepath.Dir(lab.logs), "user", ".claude", "projects", "-demo", "gone.jsonl"),
				`{"type":"user","timestamp":"2026-12-01T11:00:00Z","message":{"role":"user","content":"x"}}`+"\n")
			lab.age(transcript, now.Add(-49*time.Minute))
			if err := os.Chmod(paths.Store(lab.home), 0o644); err != nil {
				t.Fatal(err)
			}
			lab.write(selfcheck.ReconcilePath(lab.home), `{broken`)
			redact, _ := json.Marshal(selfcheck.Redact{TS: ms - (9 * 24 * time.Hour).Milliseconds(), Found: 3})
			lab.write(selfcheck.RedactPath(lab.home), string(redact))
		}, []string{
			"WARN modes: readable by others: {home}/callmeter.db is 644 — fix: chmod go-rwx on each",
			"FAIL last-event: the last event was recorded 1h0m0s ago and {home}/../user/.claude/projects/-demo/gone.jsonl changed 11m0s after it — fix: do what the other FAIL lines say, then reload that chat",
			"WARN lost-events: 2 lost since 2026-11-30T12:00:00Z, the first at 2026-12-01T11:59:00Z (store-full) — fix: `callmeter report recording` names each run",
			"WARN write-hold: hook.Stop held the write lock 2501 ms since 2026-11-30T12:00:00Z, over 2500 ms — fix: `callmeter report recording --op hook.Stop`, then shorten that write",
			"WARN self-check: could not look: selfcheck: decode {home}/checks/reconcile.json: invalid character 'b' looking for beginning of object key string",
			"WARN redact-check: 216h0m0s ago: 3 values that must not be stored or logged; older than the weekly check allows — fix: run `callmeter selfcheck`",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newDoctorLab(t)
			if err := os.MkdirAll(lab.home, 0o700); err != nil {
				t.Fatal(err)
			}
			store, err := callmeter.OpenDB(context.Background(), paths.Store(lab.home))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if _, err := store.DB().Exec(`INSERT INTO run_counts VALUES (?1, 'hook.Stop', 'done', 'stored', 1, 0, 0, 2500, ?1, ?1)`, ms-120_000); err != nil {
				t.Fatal(err)
			}
			if err := outcome.Beat(lab.home, now.Add(-5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, lab, store)
			checks := []string{"modes", "last-event", "lost-events", "write-hold", "self-check", "redact-check"}
			if strings.Contains(tc.want[0], " coverage: ") {
				checks = []string{"coverage"}
			}
			var got []string
			for _, line := range lab.run() {
				for _, check := range checks {
					if strings.Contains(line, " "+check+": ") {
						got = append(got, line)
					}
				}
			}
			user := filepath.Join(filepath.Dir(lab.logs), "user")
			replace := strings.NewReplacer("{home}/../user", user, "{home}", lab.home)
			var want []string
			for _, line := range tc.want {
				want = append(want, replace.Replace(line))
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
