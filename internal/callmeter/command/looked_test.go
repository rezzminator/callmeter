package command

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// TestEveryTopicOpensWithWhatItLookedAt walks the topic registry: on a seeded
// store every topic opens with the exact same line and carries it as fields in
// --json; on a missing and on an empty store it could not look and exits 1.
func TestEveryTopicOpensWithWhatItLookedAt(t *testing.T) {
	seeded := newLab(t)
	seeded.exec(t,
		`INSERT INTO sessions (session_id, first_ts, last_ts) VALUES ('s1', {now}-10800000, {now}-10800000)`,
		`INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts) VALUES (0, 'hook.Stop', 'done', 'stored', 3, 0, 0, 0, 1000, {now}-10800000)`,
		`INSERT INTO run_counts (hour, op, outcome, cause, n, ms_sum, ms_max, hold_ms_max, first_ts, last_ts) VALUES (0, 'hook.Stop', 'failed', 'store-busy', 2, 0, 0, 0, 1000, {now}-10800000)`,
	)
	empty := newLab(t)
	empty.exec(t)
	missing := newLab(t)
	const line = "looked at: since 2020-01-01 00:00 UTC, 5 hook runs, last event 3 h ago; lost 2 (store-busy); 0 chats without cost; not yet compared with transcripts"
	names := make([]string, 0, len(topics))
	for topic := range topics {
		names = append(names, topic)
	}
	slices.Sort(names)
	if len(names) == 0 {
		t.Fatal("the topic registry is empty")
	}
	for _, topic := range names {
		for _, tc := range []struct {
			store string
			lab   lab
			code  int
			first string
		}{
			{"seeded", seeded, 0, line},
			{"empty", empty, 1, "could not look: no hook run was ever recorded here"},
			{"missing", missing, 1, "could not look: no store at " + missing.storePath},
		} {
			code, stdout, stderr := tc.lab.run("report", topic, "--since", "2020-01-01")
			first, _, _ := strings.Cut(stdout, "\n")
			if code != tc.code || first != tc.first {
				t.Errorf("report %s on the %s store = %d %q\nwant %d %q\nstderr: %s", topic, tc.store, code, first, tc.code, tc.first, stderr)
			}
			code, stdout, stderr = tc.lab.run("report", topic, "--since", "2020-01-01", "--json")
			var got struct {
				LookedAt string `json:"looked_at"`
				Looked   *struct {
					HookRuns  int64  `json:"hook_runs"`
					Lost      int64  `json:"lost"`
					LostCause string `json:"lost_cause"`
				} `json:"looked"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("report %s --json on the %s store: %v\n%s%s", topic, tc.store, err, stdout, stderr)
			}
			if code != tc.code || got.LookedAt != tc.first || (got.Looked != nil) != (tc.code == 0) ||
				(got.Looked != nil && (got.Looked.HookRuns != 5 || got.Looked.Lost != 2 || got.Looked.LostCause != "store-busy")) {
				t.Errorf("report %s --json on the %s store = %d %s\nwant %d, looked_at %q and its fields", topic, tc.store, code, stdout, tc.code, tc.first)
			}
		}
	}
	if _, err := os.Stat(missing.storePath); !os.IsNotExist(err) {
		t.Errorf("a report created the store %s (stat err %v)", filepath.Base(missing.storePath), err)
	}
}

// exec makes the fixture's store and runs statements on it, {now} the time in
// Unix milliseconds.
func (fixture lab) exec(t *testing.T, statements ...string) {
	t.Helper()
	store, err := callmeter.OpenDB(context.Background(), fixture.storePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().UnixMilli()
	for _, statement := range statements {
		if _, err := store.DB().Exec(strings.ReplaceAll(statement, "{now}", strconv.FormatInt(now, 10))); err != nil {
			t.Errorf("seed %s: %v", statement, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}
