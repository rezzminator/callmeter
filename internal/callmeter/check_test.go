package callmeter

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
)

func TestCheckCountsWhatTheStoreMayNotHold(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "callmeter.db")
	if _, err := OpenReadOnly(ctx, path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing store opened: %v", err)
	}
	store, err := OpenDB(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO sessions(session_id, model) VALUES('s1', 'claude-demo')`,
		`INSERT INTO sessions(session_id, model) VALUES('s2', 'mail demo@'||'example.test')`,
		`INSERT INTO sessions(session_id, model) VALUES('s3', 'sk-inventedinvented')`,
		`INSERT INTO calls(tool_use_id, tool, error) VALUES('t1', 'Bash', 'invented free text')`,
		// Words that hold a prefix but start no secret.
		`INSERT INTO sessions(session_id, model) VALUES('s4', 'task-inventedinventedinvented a/sk-'||'inventedinventedinvented')`,
		// Commands and paths are stored as typed, their addresses included.
		`INSERT INTO calls(tool_use_id, tool, input, file_path) VALUES('t2', 'Bash',
			'{"command":"git clone git@'||'example.test:demo/x"}', '/tmp/demo-proj/unit@'||'example.test')`,
		`INSERT INTO command_parts(tool_use_id, seq, args, files, parse_status, parser) VALUES('t2', 0,
			'["git@'||'example.test:demo/x"]', '["/tmp/demo-proj/unit@'||'example.test"]', 'ok', 1)`,
	} {
		if _, err := store.DB().ExecContext(ctx, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.DB().ExecContext(ctx, `DELETE FROM sessions`); err == nil {
		t.Fatal("a read-only handle wrote")
	}
	got, err := Check(ctx, db.DB())
	want := []Finding{
		{Column: "sessions.model", What: "an email address", N: 1},
		{Column: "sessions.model", What: "a secret's shape", N: 1},
		{Column: "calls.error", What: "text the privacy rules now remove (`callmeter redact` rewrites it)", N: 1},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %+v err=%v, want %+v", got, err, want)
	}
}
