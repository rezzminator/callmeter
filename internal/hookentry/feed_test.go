package hookentry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
	"github.com/rezzminator/callmeter/internal/outcome"
)

// A fed event whose store fails goes back to its reader: given again it is
// stored, once, and no loss is counted.
func TestAFedEventTheStoreRefusedIsGivenAgain(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	path := filepath.Join(home, "callmeter.db")
	open := func() *callmeter.Store {
		store, err := callmeter.OpenDB(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	env := func(name string) string { return map[string]string{"CALLMETER_HOME": home, "HOME": home}[name] }
	files := outcome.Files{Home: home, Logs: filepath.Join(home, "logs")}
	event := Fed{At: 1_790_000_000_000, ID: "a prompt",
		Payload: []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"s1","transcript_path":"/none/s1.jsonl","cwd":"/work","prompt_id":"p1"}`)}
	again := event
	again.Payload = []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"s1","transcript_path":"/none/s1.jsonl","cwd":"/work","prompt_id":"p1","permission_mode":"plan"}`)

	closed := open()
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	feed := Feed{Store: closed, Engine: callmeter.EngineOmp, Seat: "/work/omp", Getenv: env, Files: files}
	if err := feed.Record(ctx, event); err == nil {
		t.Fatal("a closed store took the event")
	}
	store := open()
	feed.Store = store
	for _, given := range []Fed{event, again} { // its ID says it is the same one
		if err := feed.Record(ctx, given); err != nil {
			t.Fatal(err)
		}
	}
	var events, faults, ts int64
	var engine string
	if err := store.DB().QueryRow(`SELECT (SELECT COUNT(*) FROM events), (SELECT COUNT(*) FROM faults), (SELECT MAX(ts) FROM events), engine FROM sessions`).Scan(&events, &faults, &ts, &engine); err != nil {
		t.Fatal(err)
	}
	if events != 1 || faults != 0 || ts != event.At || engine != callmeter.EngineOmp {
		t.Errorf("%d events at %d of engine %s, %d faults, want the one at its own time", events, ts, engine, faults)
	}
	if missed, err := os.ReadFile(filepath.Join(home, "logs", "missed.count")); err == nil && strings.Trim(string(missed), "0\n") != "" {
		t.Errorf("the refused event was counted lost: %s", missed)
	}
}
