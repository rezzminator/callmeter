package callmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/sqlitedb"
)

// oldRows are rows as the store held them before the heredoc and free-text
// rules: invented content only.
var oldRows = []string{
	`INSERT INTO calls (tool_use_id, tool, ts, cwd, input, error) VALUES
		('toolu_heredoc', 'Bash', 1, '/tmp/demo-proj',
		 '{"command":"cat > /tmp/demo-proj/a.txt <<''EOF''\nprivate-body-line\nEOF\nwc -l /tmp/demo-proj/a.txt","description":"Write private-description"}',
		 'Exit code 1' || char(10) || 'private-output-line'),
		('toolu_plain', 'Bash', 2, '/tmp/demo-proj', '{"command":"ls /tmp/demo-proj"}', NULL),
		('toolu_message', 'SendMessage', 3, '/tmp/demo-proj', '{"message":"private-message","to":"helper"}', NULL),
		('toolu_denied', 'Bash', 4, '/tmp/demo-proj', '{"command":"ls"}', 'denied by permission'),
		('toolu_read', 'Read', 5, '/tmp/demo-proj', '{"file_path":"/tmp/demo-proj/a.txt"}', 'private-tool-output'),
		('toolu_key', 'Bash', 6, '/tmp/demo-proj', '{"command":"export K=sk-' || 'inventedinventedinvented"}', NULL)`,
	`INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status, parser) VALUES
		('toolu_heredoc', 0, 'sh', 'cat', '[]', '[]', 'ok', 1),
		('toolu_heredoc', 1, 'sh', 'wc', '["-l"]', '[]', 'ok', 1),
		('toolu_plain', 0, 'sh', 'ls', '[]', '[]', 'ok', 1),
		('toolu_key', 0, 'sh', 'export', '["K=sk-' || 'inventedinventedinvented"]', '[]', 'ok', 1)`,
	`INSERT INTO events (event_id, event, ts, detail) VALUES
		('ev1', 'Notification', 6, '{"notification_type":"idle","message":"private-note"}'),
		('ev2', 'Notification', 7, '{"notification_type":"idle","message_bytes":4}'),
		('ev3', 'PermissionDenied', 8, '{"reason":"private-reason"}'),
		('ev4', 'StopFailure', 9, '{"error":"rate_limit"}'),
		('ev5', 'PermissionDenied', 10, '{"tool_name":"Bash","tool_use_id_bytes":12}'),
		('ev6', 'PermissionDenied', 11, '{"tool_use_id":"toolu_denied"}'),
		('ev8', 'PermissionDenied', 13, '{"tool_name":"mcp__mail__send","tool_input":{"destination":"private-to@x","timeout":3}}')`,
	`INSERT INTO events (event_id, event, ts, tool_name, detail) VALUES
		('ev7', 'PermissionRequest', 12, 'mcp__ide__run', '{"tool_input":{"source":"SECRETCODE","timeout":3}}')`,
	`INSERT INTO faults (ts, tool_use_id, stage, error) VALUES
		(10, 'toolu_plain', 'parse', 'part 0 (): 1:9: private-token must be followed by )'),
		(11, 'toolu_plain', 'parse', 'part 2 (grep): 1:4: reached EOF near private-quote'),
		(12, NULL, 'binary', 'PreToolUse: download failed')`,
}

func TestRedactRewritesStoredRows(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDB(ctx, filepath.Join(t.TempDir(), "callmeter.db"))
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	for _, stmt := range oldRows {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	counts, err := (&Backfiller{Store: store}).Redact(ctx)
	if err != nil {
		t.Fatalf("Redact: %v", err)
	}
	want := []RedactCount{{"calls.input", 3, nil}, {"calls.error", 2, nil}, {"events.detail", 4, nil}, {"faults.error", 2, nil},
		{"stop_hook_runs.name", 0, nil}, {"command_parts", 1, nil}}
	if !reflect.DeepEqual(counts, want) {
		t.Fatalf("Redact = %v, want %v", counts, want)
	}
	if findings, err := Check(ctx, store.DB()); err != nil || len(findings) != 0 {
		t.Fatalf("Check after Redact = %+v, %v; want nothing found", findings, err)
	}
	var dump string
	if err := store.DB().QueryRow(`SELECT group_concat(COALESCE(input, '') || '|' || COALESCE(error, ''), char(10)) FROM calls`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := store.DB().QueryRow(`SELECT group_concat(detail, char(10)) FROM events`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, `{"reason_bytes":14}`) || !strings.Contains(detail, `{"error":"rate_limit"}`) {
		t.Fatalf("details = %s, want the unknown reason sized and the StopFailure label kept", detail)
	}
	// A PermissionDenied detail stored before its tool_use_id was kept as an id,
	// and one stored after, are both their own sanitized form.
	if !strings.Contains(detail, `{"tool_name":"Bash","tool_use_id_bytes":12}`) || !strings.Contains(detail, `{"tool_use_id":"toolu_denied"}`) {
		t.Fatalf("details = %s, want both PermissionDenied details unchanged", detail)
	}
	// An mcp__ tool's input in a permission event keeps no string, its tool
	// read from the row's tool_name column, or from the detail of a
	// PermissionDenied stored before that event filled the column.
	if !strings.Contains(detail, `{"tool_input":{"source_bytes":10,"timeout":3}}`) || strings.Contains(detail, "SECRETCODE") {
		t.Fatalf("details = %s, want the mcp__ tool's input source sized", detail)
	}
	if !strings.Contains(detail, `{"tool_name":"mcp__mail__send","tool_input":{"destination_bytes":12,"timeout":3}}`) {
		t.Fatalf("details = %s, want the mcp__ tool named in its detail to have its input sized", detail)
	}
	var faults string
	if err := store.DB().QueryRow(`SELECT group_concat(error, '|') FROM (SELECT error FROM faults ORDER BY ts)`).Scan(&faults); err != nil {
		t.Fatal(err)
	}
	wantFaults := "part 0 (no program parsed): " + ErrorNotStored + " (40 bytes)|part 2 (grep): " + ErrorNotStored + " (35 bytes)|PreToolUse: download failed"
	if faults != wantFaults {
		t.Fatalf("faults = %q\nwant     %q", faults, wantFaults)
	}
	detail += faults
	if strings.Contains(dump+detail, "private") {
		t.Fatalf("free text left in the store:\n%s\n%s", dump, detail)
	}
	var input string
	if err := store.DB().QueryRow(`SELECT input FROM calls WHERE tool_use_id = 'toolu_heredoc'`).Scan(&input); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(input), &fields); err != nil {
		t.Fatalf("decode %s: %v", input, err)
	}
	if fields["command"] != "cat > /tmp/demo-proj/a.txt <<'EOF'\nEOF\nwc -l /tmp/demo-proj/a.txt" ||
		fields["heredoc_bytes"] != float64(len("private-body-line\n")) ||
		fields["description_bytes"] != float64(len("Write private-description")) {
		t.Fatalf("redacted input = %s", input)
	}
	var errorsKept string
	if err := store.DB().QueryRow(`SELECT group_concat(error, '|') FROM (SELECT error FROM calls WHERE error IS NOT NULL ORDER BY ts)`).Scan(&errorsKept); err != nil {
		t.Fatal(err)
	}
	if errorsKept != "Exit code 1|denied by permission|"+ErrorNotStored {
		t.Fatalf("errors = %q", errorsKept)
	}
	var parts int
	if err := store.DB().QueryRow(`SELECT count(*) FROM command_parts WHERE tool_use_id = 'toolu_plain'`).Scan(&parts); err != nil || parts != 1 {
		t.Fatalf("the unchanged call's parts = %d (%v), want 1 kept", parts, err)
	}
	again, err := (&Backfiller{Store: store}).Redact(ctx)
	if err != nil {
		t.Fatalf("second Redact: %v", err)
	}
	for _, c := range again {
		if c.Rows != 0 {
			t.Fatalf("second Redact = %v, want nothing changed", again)
		}
	}
}

// A row Redact cannot read keeps its stored text, and its command_parts,
// and is named; the rows around it are redacted in the same pass.
func TestRedactKeepsARowItCannotRead(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDB(ctx, filepath.Join(t.TempDir(), "callmeter.db"))
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	for _, stmt := range []string{
		oldRows[0], oldRows[1],
		`INSERT INTO calls (tool_use_id, tool, ts, input) VALUES ('toolu_torn', 'Bash', 6, '{"command":"cat <<EOF private-torn')`,
		`INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status, parser) VALUES
			('toolu_torn', 0, 'sh', 'cat', '[]', '[]', 'ok', 1)`,
		`INSERT INTO events (event_id, event, ts, detail) VALUES ('bad', 'Notification', 9, 'not json private-note')`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	counts, err := (&Backfiller{Store: store}).Redact(ctx)
	if err != nil {
		t.Fatalf("Redact: %v", err)
	}
	want := []RedactCount{{"calls.input", 3, []string{"toolu_torn"}}, {"calls.error", 2, nil}, {"events.detail", 0, []string{"bad"}},
		{"faults.error", 0, nil}, {"stop_hook_runs.name", 0, nil}, {"command_parts", 1, nil}}
	if !reflect.DeepEqual(counts, want) {
		t.Fatalf("Redact = %v, want %v", counts, want)
	}
	var redacted string
	if err := store.DB().QueryRow(`SELECT input FROM calls WHERE tool_use_id = 'toolu_heredoc'`).Scan(&redacted); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(redacted, "private-body-line") {
		t.Fatalf("the readable call's input = %s, want its heredoc body cut", redacted)
	}
	var torn, detail string
	var parts int
	if err := store.DB().QueryRow(`SELECT input, (SELECT count(*) FROM command_parts WHERE tool_use_id = 'toolu_torn'),
		(SELECT detail FROM events WHERE event_id = 'bad') FROM calls WHERE tool_use_id = 'toolu_torn'`).Scan(&torn, &parts, &detail); err != nil {
		t.Fatal(err)
	}
	if torn != `{"command":"cat <<EOF private-torn` || parts != 1 || detail != "not json private-note" {
		t.Fatalf("unreadable rows = input %q, %d command_parts, detail %q; want them as stored", torn, parts, detail)
	}
}

func TestSanitizeError(t *testing.T) {
	cases := map[string]string{
		"Exit code 2\nprivate-output-line":  "Exit code 2",
		"Exit code 1":                       "Exit code 1",
		OutcomeDeniedByHook:                 OutcomeDeniedByHook,
		OutcomeDeniedByPermission:           OutcomeDeniedByPermission,
		OutcomeRejectedByUser:               OutcomeRejectedByUser,
		OutcomeRefused:                      OutcomeRefused,
		"File does not exist: private-path": ErrorNotStored,
		"Exit code 1 private-tail":          ErrorNotStored,
	}
	for text, want := range cases {
		if got := SanitizeError(text); got != want {
			t.Errorf("SanitizeError(%q) = %q, want %q", text, got, want)
		}
	}
}

// A Stop-hook name an older namer took from a prompt hook's prose becomes
// prompt# and a hash salted with its row, once; every name the current namer
// can emit stays. Invented names only.
func TestRedactRewritesProseHookNames(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDB(ctx, filepath.Join(t.TempDir(), "callmeter.db"))
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	kept := []string{"callmeter", "notify.sh", "guard-stamp.sh", "codex-sync.sh", "#0123abcd", "prompt#89abcdef"}
	for i, name := range append([]string{"I"}, kept...) {
		if _, err := store.DB().Exec(`INSERT INTO stop_hook_runs (entry_id, seq, name, command_bytes) VALUES ('e1', ?, ?, 327)`, i, name); err != nil {
			t.Fatal(err)
		}
	}
	names := func() []string {
		rows, err := store.DB().Query(`SELECT name FROM stop_hook_runs ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			got = append(got, name)
		}
		return got
	}
	for pass, want := range []int64{1, 0} {
		counts, err := (&Backfiller{Store: store}).Redact(ctx)
		if err != nil {
			t.Fatalf("Redact pass %d: %v", pass+1, err)
		}
		var got int64 = -1
		for _, c := range counts {
			if c.Column == "stop_hook_runs.name" {
				got = c.Rows
			}
		}
		if got != want {
			t.Errorf("pass %d: stop_hook_runs.name rewritten = %d, want %d (%v)", pass+1, got, want, counts)
		}
		after := names()
		if len(after) != 7 || !strings.HasPrefix(after[0], "prompt#") || len(after[0]) != len("prompt#")+8 || after[0] == "prompt#a83dd0cc" {
			t.Errorf("pass %d: the prose name became %q, want prompt# and a salted 8-hex hash", pass+1, after[0])
		}
		if !reflect.DeepEqual(after[1:], kept) {
			t.Errorf("pass %d: kept names = %v, want %v", pass+1, after[1:], kept)
		}
	}
}

// seedOlderCalls stores n calls under an older rule, each with one part, in
// rowid order toolu_1..toolu_n.
func seedOlderCalls(t *testing.T, n int) *Store {
	t.Helper()
	store := openTestStore(t)
	for _, statement := range []string{
		`INSERT INTO calls (tool_use_id, tool, ts, input) SELECT 'toolu_' || i, 'Bash', i,
			'{"command":"ls","description":"private-description"}' FROM n`,
		`INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status, parser)
			SELECT 'toolu_' || i, 0, 'sh', 'ls', '[]', '[]', 'ok', 1 FROM n`,
	} {
		if _, err := store.DB().Exec(fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) ", n) + statement); err != nil {
			t.Fatalf("seed calls: %v", err)
		}
	}
	return store
}

// olderLeft is the calls still under the older rule, the parts stored, and the
// calls under the older rule that lost their part.
func olderLeft(t *testing.T, store *Store) [3]int {
	t.Helper()
	var left [3]int
	if err := store.DB().QueryRow(`SELECT
		(SELECT count(*) FROM calls WHERE input LIKE '%private-description%'),
		(SELECT count(*) FROM command_parts),
		(SELECT count(*) FROM calls c WHERE input LIKE '%private-description%'
			AND NOT EXISTS (SELECT 1 FROM command_parts p WHERE p.tool_use_id = c.tool_use_id))`).Scan(&left[0], &left[1], &left[2]); err != nil {
		t.Fatal(err)
	}
	return left
}

func redacted(input int64) []RedactCount {
	return []RedactCount{{"calls.input", input, nil}, {"calls.error", 0, nil}, {"events.detail", 0, nil},
		{"faults.error", 0, nil}, {"stop_hook_runs.name", 0, nil}, {"command_parts", 0, nil}}
}

// 1,100 rows are three writes, and another connection takes the write lock and
// commits between any two of them.
func TestRedactLetsAnotherWriterInBetweenBatches(t *testing.T) {
	store := seedOlderCalls(t, 1100)
	probe, err := sqlitedb.OpenReadWrite(store.path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	writes := 0
	b := &Backfiller{Store: store, Pause: func() {
		writes++
		if _, err := probe.Exec("INSERT INTO faults (ts, stage, error) VALUES (1, 'binary', 'probe')"); err != nil {
			t.Errorf("a second connection's write after batch %d: %v, want it to succeed", writes, err)
		}
	}}
	counts, err := b.Redact(context.Background())
	if err != nil || !reflect.DeepEqual(counts, redacted(1100)) {
		t.Fatalf("Redact = %v, %v; want %v", counts, err, redacted(1100))
	}
	if probes := count(t, store, "faults"); writes != 3 || probes != 3 {
		t.Fatalf("%d writes and %d rows of the second connection, want 3 and 3", writes, probes)
	}
}

// A hook rewriting a row between the pass's read and its write leaves no old
// text behind: the row is read again.
func TestRedactReadsAgainARowChangedUnderIt(t *testing.T) {
	store := seedOlderCalls(t, 1100)
	writes := 0
	b := &Backfiller{Store: store, Pause: func() {
		if writes++; writes == 1 {
			if _, err := store.DB().Exec("UPDATE calls SET input = input || ' ' WHERE rowid = (SELECT MAX(rowid) FROM calls)"); err != nil {
				t.Errorf("rewrite the last call: %v", err)
			}
		}
	}}
	counts, err := b.Redact(context.Background())
	if err != nil || !reflect.DeepEqual(counts, redacted(1100)) {
		t.Fatalf("Redact = %v, %v; want %v", counts, err, redacted(1100))
	}
}

// A run stopped after its first write leaves every row whole, its parts beside
// it, and the next run finishes the rest.
func TestRedactStoppedIsFinishedByTheNextRun(t *testing.T) {
	store := seedOlderCalls(t, 1100)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	counts, err := (&Backfiller{Store: store, Pause: stop}).Redact(ctx)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(counts, []RedactCount{{"calls.input", 500, nil}, {"command_parts", 0, nil}}) {
		t.Fatalf("stopped Redact = %v, %v; want 500 inputs and context.Canceled", counts, err)
	}
	if got := olderLeft(t, store); got != [3]int{600, 1100, 0} {
		t.Fatalf("after the stop: older calls, parts, older calls without parts = %v, want [600 1100 0]", got)
	}
	counts, err = (&Backfiller{Store: store}).Redact(context.Background())
	if err != nil || !reflect.DeepEqual(counts, redacted(600)) {
		t.Fatalf("next Redact = %v, %v; want %v", counts, err, redacted(600))
	}
	if got := olderLeft(t, store); got != [3]int{0, 1100, 0} {
		t.Fatalf("after the next run: %v, want no older call left and every part", got)
	}
}

// A row another writer changes after it was read keeps that writer's value and
// its parts.
func TestRedactDoesNotOverwriteARowChangedSinceItWasRead(t *testing.T) {
	store := seedOlderCalls(t, 1100)
	changed := false
	b := &Backfiller{Store: store, Pause: func() {
		if changed {
			return
		}
		changed = true
		if _, err := store.DB().Exec(`UPDATE calls SET input = '{"command":"pwd"}' WHERE tool_use_id = 'toolu_1100'`); err != nil {
			t.Error(err)
		}
	}}
	counts, err := b.Redact(context.Background())
	if err != nil || !reflect.DeepEqual(counts, redacted(1099)) {
		t.Fatalf("Redact = %v, %v; want %v", counts, err, redacted(1099))
	}
	var input string
	var parts int
	if err := store.DB().QueryRow(`SELECT input, (SELECT count(*) FROM command_parts WHERE tool_use_id = 'toolu_1100')
		FROM calls WHERE tool_use_id = 'toolu_1100'`).Scan(&input, &parts); err != nil {
		t.Fatal(err)
	}
	if input != `{"command":"pwd"}` || parts != 1 {
		t.Fatalf("the changed row = %s with %d parts, want the other writer's value and 1 part", input, parts)
	}
}

// Text a rewrite removes is zeroed where it was and dropped from the
// write-ahead log: a long value fills pages of its own, which the rewrite
// frees.
func TestRedactZeroesRemovedTextAndEmptiesTheLog(t *testing.T) {
	store := openTestStore(t)
	if _, err := store.DB().Exec(`INSERT INTO calls (tool_use_id, tool, ts, input) VALUES ('toolu_long', 'Bash', 1,
		'{"command":"ls","description":"' || replace(hex(zeroblob(1000)), '00', 'private-description ') || '"}')`); err != nil {
		t.Fatal(err)
	}
	held := func() (n int) {
		for _, name := range []string{store.path, store.path + "-wal"} {
			content, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			n += bytes.Count(content, []byte("private-description"))
		}
		return n
	}
	if held() < 900 {
		t.Fatalf("the seeded files hold the text %d times, want 900 or more", held())
	}
	b := &Backfiller{Store: store}
	if _, err := b.Redact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if emptied, err := b.TruncateWAL(context.Background()); err != nil || !emptied {
		t.Fatalf("TruncateWAL = %v, %v; want the log emptied", emptied, err)
	}
	if n := held(); n != 0 {
		t.Fatalf("%s and its log hold the removed text %d times, want 0", store.path, n)
	}
}

// A rewritten call keeps what was found when it was parsed, the files since
// deleted and those only its cut heredoc named, and loses the cut text from its
// args; parts that are not the command's are deleted, to be parsed again.
func TestRedactKeepsTheFilesOfARewrittenCall(t *testing.T) {
	store := openTestStore(t)
	for _, stmt := range []string{
		`INSERT INTO calls (tool_use_id, tool, ts, cwd, input) VALUES
			('toolu_1', 'Bash', 1, '/tmp/demo-proj', '{"command":"git commit -m private-message && python3 - <<EOF\nopen(1)\nEOF\nmytool gone.txt"}'),
			('toolu_2', 'Bash', 2, '/tmp/demo-proj', '{"command":"git commit -m private-message"}'),
			('toolu_3', 'Bash', 3, '/tmp/demo-proj', '{"command":"F=~/notes; { echo private-message ~/a; } >> $F/run.md"}')`,
		`INSERT INTO command_parts (tool_use_id, seq, lang, program, args, files, parse_status, parser) VALUES
			('toolu_1', 0, 'sh', 'git', '["commit","-m","private-message"]', '[]', 'ok', 9),
			('toolu_1', 1, 'python', 'python3', '["-"]', '["in-the-script"]', 'ok', 9),
			('toolu_1', 2, 'sh', 'mytool', '["gone.txt"]', '["gone"]', 'ok', 9),
			('toolu_2', 0, 'sh', 'git', '["commit","-m","private-message"]', '[]', 'ok', 9),
			('toolu_2', 1, 'sh', 'other', '["private-message"]', '[]', 'ok', 9),
			('toolu_3', 0, 'sh', '', '[]', '["run.md"]', 'ok', 9),
			('toolu_3', 1, 'sh', 'echo', '["private-message","/tmp/demo-home/a"]', '[]', 'ok', 9)`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&Backfiller{Store: store, Home: "/tmp/demo-home"}).Redact(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := store.DB().QueryRow(`SELECT group_concat(tool_use_id || args || files, ' ') FROM (SELECT * FROM command_parts ORDER BY tool_use_id, seq)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `toolu_1["commit","-m","[cut]"][] toolu_1["-"]["in-the-script"] toolu_1["gone.txt"]["gone"] toolu_3[]["run.md"] toolu_3["[cut]","[cut]"][]`; got != want {
		t.Errorf("parts = %s, want %s", got, want)
	}
}

// Whatever Check finds, Redact clears, in any text column, but for a value it
// cannot read, which stays named; a key is cut the same in every table.
func TestRedactClearsWhatCheckFinds(t *testing.T) {
	store, ctx := openTestStore(t), context.Background()
	const address, key = "demo@" + "example.test", "sk-" + "inventedinventedinvented"
	columns, err := textColumns(ctx, store.DB())
	if err != nil {
		t.Fatal(err)
	}
	filled := map[string]bool{}
	for table, names := range columns {
		if _, err := store.DB().Exec(fmt.Sprintf("INSERT INTO %s DEFAULT VALUES", table)); err != nil {
			continue // a table with a column that must be given
		}
		filled[table] = true
		for _, name := range names {
			if name == "input" || name == "detail" { // those two hold JSON, below
				continue
			}
			if _, err := store.DB().Exec(fmt.Sprintf("UPDATE %s SET %s = ?", table, name), "to "+address+" with "+key); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, stmt := range []string{
		`INSERT INTO sessions (session_id, model) VALUES ('s-` + address + `', 'm')`,
		`INSERT INTO turns (event_id, event, session_id) VALUES ('of-the-session', 'Stop', 's-` + address + `')`,
		`INSERT INTO calls (tool_use_id, tool, input, file_path) VALUES ('t1', 'Grep', '{"pattern":"` + key + `","path":"/tmp/` + address + `"}', '/tmp/a ` + key + `')`,
		`INSERT INTO calls (tool_use_id, tool, input) VALUES ('t2', 'Bash', '{"command":"echo ` + key + `')`,
		`INSERT INTO events (event_id, event, detail) VALUES ('e1', 'InstructionsLoaded', '{"model":"\n` + address + `","trigger_file_path":"/tmp/` + address + `"}')`,
		`INSERT INTO command_parts (tool_use_id, seq, args, parser) VALUES ('t3', 0, '["\n` + address + `","` + key + `"]', 9)`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if len(filled) < 5 {
		t.Fatalf("only %v took a value: the case proves little", filled)
	}
	if _, err := (&Backfiller{Store: store}).Redact(ctx); err != nil {
		t.Fatal(err)
	}
	left, err := Check(ctx, store.DB())
	want := []Finding{
		{Column: "calls.input", What: "a value that could not be read, so is unchecked", N: 1},
	}
	if err != nil || !reflect.DeepEqual(left, want) {
		t.Errorf("left = %+v, %v; want %+v", left, err, want)
	}
	var got string
	if err := store.DB().QueryRow(`SELECT session_id FROM turns JOIN sessions USING (session_id) WHERE event_id = 'of-the-session'`).Scan(&got); err != nil || !strings.HasPrefix(got, "[cut-") {
		t.Errorf("the turn's session = %q, %v; want it joined by its cut key", got, err)
	}
	if err := store.DB().QueryRow(`SELECT (SELECT input || file_path FROM calls WHERE tool_use_id = 't1') || (SELECT input FROM calls WHERE tool_use_id = 't2')
		|| (SELECT detail FROM events WHERE event_id = 'e1') || (SELECT args FROM command_parts WHERE tool_use_id = 't3')`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `{"path":"/tmp/` + address + `","pattern":"[cut]"}/tmp/a [cut]{"command":"echo [cut]{"model":"\n[cut]","trigger_file_path":"/tmp/` + address + `"}["\n` + address + `","[cut]"]`; got != want {
		t.Errorf("rows = %s\nwant   %s", got, want)
	}
}
