package command

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/callmeter"
)

// writeTranscript writes {seat}/projects/{project}/{session}.jsonl with lines
// and returns its path.
func writeTranscript(t *testing.T, seat, project, session string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(seat, "projects", project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, session+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// namesLab is a transcriptNames over an empty store and a scratch user home.
type namesLab struct {
	names *transcriptNames
	seat  string // the report's own seat, $HOME/.claude
	db    *sql.DB
}

func newNamesLab(t *testing.T) namesLab {
	t.Helper()
	root := t.TempDir()
	store, err := callmeter.OpenDB(context.Background(), filepath.Join(root, "state", "callmeter.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	userHome := filepath.Join(root, "user")
	return namesLab{
		names: &transcriptNames{
			ctx: context.Background(), db: store.DB(), getenv: mapEnv(map[string]string{"HOME": userHome}),
		},
		seat: filepath.Join(userHome, ".claude"),
		db:   store.DB(),
	}
}

func TestTranscriptNamesTitledChatNamesTheLastCustomTitle(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "0a1b2c3d-sess",
		`{"type":"user","message":{"content":"hello"}}`,
		`{"type":"custom-title","customTitle":"first name","sessionId":"0a1b2c3d-sess"}`,
		`{"type":"ai-title","aiTitle":"generated name","sessionId":"0a1b2c3d-sess"}`,
		`this line is not JSON and holds no title marker`,
		`{"type":"custom-title","customTitle":"final name","sessionId":"0a1b2c3d-sess"}`,
		`{"type":"ai-title","aiTitle":"later generated name","sessionId":"0a1b2c3d-sess"}`)
	name, err := fixture.names.nameOf("0a1b2c3d-sess")
	if name != "final name" || err != nil {
		t.Fatalf("nameOf = %q, %v; want the last customTitle and no error", name, err)
	}
}

func TestTranscriptNamesAIOnlyChatNamesTheLastAITitle(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "sess-ai",
		`{"type":"ai-title","aiTitle":"first generated","sessionId":"sess-ai"}`,
		`{"type":"ai-title","aiTitle":"last generated","sessionId":"sess-ai"}`)
	name, err := fixture.names.nameOf("sess-ai")
	if name != "last generated" || err != nil {
		t.Fatalf("nameOf = %q, %v; want the last aiTitle and no error", name, err)
	}
}

func TestTranscriptNamesSummaryNamesAChatWithNoOtherTitle(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "sess-sum",
		`{"type":"summary","summary":"older summary","leafUuid":"a"}`,
		`{"type":"summary","summary":"newer summary","leafUuid":"b"}`)
	name, err := fixture.names.nameOf("sess-sum")
	if name != "newer summary" || err != nil {
		t.Fatalf("nameOf = %q, %v; want the last summary and no error", name, err)
	}
}

func TestTranscriptNamesUntitledOrMissingTranscriptNamesTheSessionIDStart(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "0123456789-untitled",
		`{"type":"user","message":{"content":"hello"}}`)
	for session, want := range map[string]string{
		"0123456789-untitled": "01234567", // a transcript with no title entry
		"fedcba9876-missing":  "fedcba98", // no transcript anywhere
		"short":               "short",    // under 8 characters
	} {
		name, err := fixture.names.nameOf(session)
		if name != want || err != nil {
			t.Errorf("nameOf(%q) = %q, %v; want %q and no error", session, name, err, want)
		}
	}
}

// TestTranscriptNamesLooksUnderTheSeatsTheStoreRecorded: a session run from a
// CLAUDE_CONFIG_DIR other than the report's own is found under that seat; the
// report's own seat is searched too.
func TestTranscriptNamesLooksUnderTheSeatsTheStoreRecorded(t *testing.T) {
	fixture := newNamesLab(t)
	storedSeat := filepath.Join(t.TempDir(), "seat-elsewhere")
	if _, err := fixture.db.Exec(
		`INSERT INTO calls (tool_use_id, session_id, seat_dir) VALUES ('toolu_1', 'sess-far', ?)`, storedSeat); err != nil {
		t.Fatalf("seed call: %v", err)
	}
	writeTranscript(t, storedSeat, "-work", "sess-far", `{"type":"custom-title","customTitle":"far chat"}`)
	writeTranscript(t, fixture.seat, "-work", "sess-near", `{"type":"custom-title","customTitle":"near chat"}`)
	for session, want := range map[string]string{"sess-far": "far chat", "sess-near": "near chat"} {
		name, err := fixture.names.nameOf(session)
		if name != want || err != nil {
			t.Errorf("nameOf(%q) = %q, %v; want %q and no error", session, name, err, want)
		}
	}
}

// TestTranscriptNamesUnreadableTranscriptReturnsItsError: a transcript that
// exists but cannot be read is an error, never the session id start.
func TestTranscriptNamesUnreadableTranscriptReturnsItsError(t *testing.T) {
	fixture := newNamesLab(t)
	unreadable := filepath.Join(fixture.seat, "projects", "-work", "sess-bad.jsonl")
	if err := os.MkdirAll(unreadable, 0o700); err != nil { // opens, but reading it fails
		t.Fatal(err)
	}
	name, err := fixture.names.nameOf("sess-bad")
	if name != "" || err == nil || !strings.Contains(err.Error(), "read transcript "+unreadable) {
		t.Fatalf("nameOf = %q, %v; want blank and the read error naming %s", name, err, unreadable)
	}
	// A readable copy under a later project names the chat all the same.
	writeTranscript(t, fixture.seat, "-work2", "sess-bad", `{"type":"custom-title","customTitle":"later copy"}`)
	if name, err := fixture.names.nameOf("sess-bad"); name != "later copy" || err != nil {
		t.Errorf("nameOf with a later readable copy = %q, %v; want its title and no error", name, err)
	}
}

// TestTranscriptNamesUnreadableSeatsStillSearchTheOwnSeat: the store's seats
// that cannot be read leave the report's own seat to search.
func TestTranscriptNamesUnreadableSeatsStillSearchTheOwnSeat(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "sess-own", `{"type":"custom-title","customTitle":"own seat"}`)
	if _, err := fixture.db.Exec(`DROP TABLE calls`); err != nil {
		t.Fatal(err)
	}
	if name, err := fixture.names.nameOf("sess-own"); name != "own seat" || err != nil {
		t.Errorf("nameOf with the stored seats unreadable = %q, %v; want the own seat's title and no error", name, err)
	}
	if name, err := fixture.names.nameOf("sess-nowhere"); name != "" || err == nil || !strings.Contains(err.Error(), "read the seats of session sess-nowhere") {
		t.Errorf("nameOf found nowhere with the stored seats unreadable = %q, %v; want blank and the seats error", name, err)
	}
}

func TestTranscriptNamesTellsStderrOncePerSession(t *testing.T) {
	fixture := newNamesLab(t)
	levels := t.TempDir()
	getenv := fixture.names.getenv
	fixture.names.getenv = func(key string) string {
		if key == "PLUGIN_LOG_DIR" {
			return levels
		}
		return getenv(key)
	}
	unreadable := filepath.Join(fixture.seat, "projects", "-work", "sess-bad.jsonl")
	if err := os.MkdirAll(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	fixture.names.stderr = &stderr
	var firstErr string
	for i := 0; i < 2; i++ {
		_, err := fixture.names.nameOf("sess-bad")
		if err == nil {
			t.Fatal("nameOf returned no error for the unreadable transcript")
		}
		if i == 0 {
			firstErr = err.Error()
		} else if err.Error() != firstErr {
			t.Errorf("second nameOf error = %q, want %q", err, firstErr)
		}
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "callmeter: chat name: session sess-bad: ") ||
		!strings.Contains(lines[0], unreadable) {
		t.Errorf("stderr = %q, want one session error line naming the transcript", stderr.String())
	}

	raw, err := os.ReadFile(filepath.Join(levels, "callmeter", "warnings.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &row); err != nil {
		t.Fatal(err)
	}
	if row["session"] != "sess-bad" || row["event"] != "transcript-unreadable" {
		t.Fatalf("chat warning = %v, want known session", row)
	}
}

// TestTranscriptNamesMalformedTitleEntryCostsOnlyItsLine: a title line that
// does not decode (a writer mid-append) is skipped and the titles that decode
// name the chat; with none decoded the name is unknown, an error naming the
// transcript, never the id start.
func TestTranscriptNamesMalformedTitleEntryCostsOnlyItsLine(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "sess-torn",
		`{"type":"custom-title","customTitle":"fine"}`, `{"type":"ai-title","aiTitle":"torn`)
	if name, err := fixture.names.nameOf("sess-torn"); name != "fine" || err != nil {
		t.Errorf("nameOf beside a torn title entry = %q, %v; want the title that decoded and no error", name, err)
	}
	path := writeTranscript(t, fixture.seat, "-work", "sess-alltorn", `{"type":"ai-title","aiTitle":"torn`)
	name, err := fixture.names.nameOf("sess-alltorn")
	want := "decode 1 title entries in transcript " + path + ", none of them read: invalid character '\\n' in string"
	if name != "" || err == nil || err.Error() != want {
		t.Errorf("nameOf over only a torn title entry = %q, %v; want blank and %q", name, err, want)
	}
}

// TestTranscriptNamesTitleStaysOnOneLine: control characters and runs of
// whitespace in a title never reach the table.
func TestTranscriptNamesTitleStaysOnOneLine(t *testing.T) {
	fixture := newNamesLab(t)
	writeTranscript(t, fixture.seat, "-work", "sess-wild",
		`{"type":"custom-title","customTitle":"a\tb\n\u001b[31mc\u001b[0m   d"}`)
	name, err := fixture.names.nameOf("sess-wild")
	if name != "a b [31mc [0m d" || err != nil {
		t.Fatalf("nameOf = %q, %v; want the title on one line without control characters", name, err)
	}
}

// TestTranscriptNamesSessionIDIsOneFileName: an id that is a path never reads
// outside the projects directories.
func TestTranscriptNamesSessionIDIsOneFileName(t *testing.T) {
	fixture := newNamesLab(t)
	outside := filepath.Join(fixture.seat, "escape.jsonl")
	if err := os.MkdirAll(filepath.Join(fixture.seat, "projects", "-work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte(`{"type":"custom-title","customTitle":"escaped"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, err := fixture.names.nameOf("../../escape")
	if name != "../../es" || err != nil {
		t.Fatalf("nameOf of a path-like id = %q, %v; want its first 8 characters and no error", name, err)
	}
}

func TestTranscriptNamesUnresolvableSeatIsAnError(t *testing.T) {
	fixture := newNamesLab(t)
	fixture.names.getenv = mapEnv(nil)
	if name, err := fixture.names.nameOf("sess-1"); name != "" || err == nil || !strings.Contains(err.Error(), "HOME") {
		t.Fatalf("nameOf with no HOME and no stored seat = %q, %v; want blank and an error naming HOME", name, err)
	}
}

// storeSession records a sessions row whose transcript_path is path.
func storeSession(t *testing.T, fixture namesLab, session, path string) {
	t.Helper()
	if _, err := fixture.db.Exec(
		`INSERT INTO sessions (session_id, transcript_path) VALUES (?, ?)`, session, path); err != nil {
		t.Fatalf("seed session %s: %v", session, err)
	}
}

// TestTranscriptNamesReadsTheStoredTranscriptPathFirst: the title of the file
// sessions.transcript_path names wins over a transcript of the same session
// found by the seat search, and needs no seat at all.
func TestTranscriptNamesReadsTheStoredTranscriptPathFirst(t *testing.T) {
	fixture := newNamesLab(t)
	elsewhere := filepath.Join(t.TempDir(), "moved", "sess-path.jsonl")
	if err := os.MkdirAll(filepath.Dir(elsewhere), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(elsewhere, []byte(`{"type":"custom-title","customTitle":"stored name"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, fixture.seat, "-work", "sess-path", `{"type":"custom-title","customTitle":"searched name"}`)
	storeSession(t, fixture, "sess-path", elsewhere)
	name, err := fixture.names.nameOf("sess-path")
	if name != "stored name" || err != nil {
		t.Fatalf("nameOf = %q, %v; want the title of the stored transcript path and no error", name, err)
	}
	fixture.names.getenv = mapEnv(nil)
	if name, err := fixture.names.nameOf("sess-path"); name != "stored name" || err != nil {
		t.Fatalf("nameOf with no seat = %q, %v; want the stored path to need none", name, err)
	}
}

// TestTranscriptNamesStoredPathThatIsGoneOrUntitledFallsToTheSearch: a path
// with no file, or a file with no title, leaves the name to the seat search.
func TestTranscriptNamesStoredPathThatIsGoneOrUntitledFallsToTheSearch(t *testing.T) {
	fixture := newNamesLab(t)
	untitled := filepath.Join(t.TempDir(), "untitled.jsonl")
	if err := os.WriteFile(untitled, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for session, path := range map[string]string{
		"sess-gone": filepath.Join(t.TempDir(), "gone.jsonl"), "sess-untitled": untitled, "sess-relative": "relative.jsonl",
	} {
		storeSession(t, fixture, session, path)
		writeTranscript(t, fixture.seat, "-work", session, `{"type":"custom-title","customTitle":"searched `+session+`"}`)
		name, err := fixture.names.nameOf(session)
		if want := "searched " + session; name != want || err != nil {
			t.Errorf("nameOf(%q) = %q, %v; want %q from the seat search", session, name, err, want)
		}
	}
}

// TestTranscriptNamesStoredPathThatCannotBeReadIsAnError: a directory where
// the transcript should be is an error, never the session id start.
func TestTranscriptNamesStoredPathThatCannotBeReadIsAnError(t *testing.T) {
	fixture := newNamesLab(t)
	dir := filepath.Join(t.TempDir(), "sess-dir.jsonl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	storeSession(t, fixture, "sess-dir", dir)
	name, err := fixture.names.nameOf("sess-dir")
	if name != "" || err == nil || !strings.Contains(err.Error(), "transcript "+dir+" is not a regular file") {
		t.Fatalf("nameOf = %q, %v; want blank and the error naming %s", name, err, dir)
	}
	// A copy the seat search finds names the chat all the same.
	writeTranscript(t, fixture.seat, "-work", "sess-dir", `{"type":"custom-title","customTitle":"searched copy"}`)
	if name, err := fixture.names.nameOf("sess-dir"); name != "searched copy" || err != nil {
		t.Errorf("nameOf with a searchable copy = %q, %v; want its title and no error", name, err)
	}
}

// TestTranscriptNamesOmpChat: an omp chat is named by its file's first line,
// however often it was renamed since, and by its last title_change where that
// line holds none; its file is found under the home when no path is stored.
func TestTranscriptNamesOmpChat(t *testing.T) {
	const header = `{"type":"session","version":3,"id":"o1","timestamp":"2026-09-01T10:00:00.000Z","title":"at first"}`
	const renamed = `{"type":"title_change","id":"a","title":"given once","source":"user"}`
	for name, test := range map[string]struct{ first, want string }{
		"the first line":  {`{"type":"title","v":1,"title":"now\nthis","source":"user","pad":""}`, "now this"},
		"no current name": {`{"type":"title","v":1,"title":"","pad":""}`, "given once"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newNamesLab(t)
			home := filepath.Join(t.TempDir(), ".omp", "agent")
			path := filepath.Join(home, "sessions", "-w", "2026-09-01T10-00-00-000Z_o1.jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Join([]string{test.first, header, renamed}, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.db.Exec("INSERT INTO requests (request_id, session_id, seat_dir) VALUES ('r', 'o1', ?)", home); err != nil {
				t.Fatal(err)
			}
			if got, err := fixture.names.nameOf("o1"); err != nil || got != test.want {
				t.Errorf("found under the home = %q, %v; want %q", got, err, test.want)
			}
			storeSession(t, fixture, "o1", path)
			if got, err := fixture.names.nameOf("o1"); err != nil || got != test.want {
				t.Errorf("by its stored path = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}
