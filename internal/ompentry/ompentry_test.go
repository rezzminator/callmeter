package ompentry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/omp/extension"
	"github.com/rezzminator/callmeter/internal/paths"
	"github.com/rezzminator/callmeter/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

const chat = `{"type":"title","v":1,"title":"a chat"}
{"type":"session","version":3,"id":"01aaaaaa-0000-7000-8000-000000000001","timestamp":"2026-10-01T10:00:00.000Z","cwd":"/work"}
{"type":"message","id":"00000001","timestamp":"2026-10-01T10:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hi"}],"attribution":"user"}}
{"type":"message","id":"00000002","timestamp":"2026-10-01T10:00:02.000Z","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-5-6","responseId":"msg_1","stopReason":"stop","content":[],"usage":{"input":1,"output":2,"cacheRead":3,"cacheWrite":4,"cost":{"total":0.5}}}}
`

// scratch is a user with one omp home that holds chat.
func scratch(t *testing.T) (home, file string, getenv paths.Getenv) {
	t.Helper()
	user := t.TempDir()
	home = filepath.Join(user, ".omp", "agent")
	file = filepath.Join(home, "sessions", "-work-", "2026-10-01T10-00-00-000Z_01aaaaaa-0000-7000-8000-000000000001.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(chat), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, file, func(name string) string {
		return map[string]string{"HOME": user, "CALLMETER_HOME": filepath.Join(user, "store"), "PLUGIN_LOG_DIR": filepath.Join(user, "logs")}[name]
	}
}

func run(getenv paths.Getenv, stdin string, args ...string) (code int, stdout, stderr string) {
	var out, err strings.Builder
	code = CLI(append([]string{"omp"}, args...), strings.NewReader(stdin), &out, &err, getenv)
	return code, out.String(), err.String()
}

func TestIngestSaysWhatItRead(t *testing.T) {
	_, file, getenv := scratch(t)
	for _, step := range []struct{ args, says string }{
		{"ingest " + file, "1 chats read, 0 unchanged, 2 entries"},
		{"ingest " + file, "1 chats read, 0 unchanged, 0 entries"},
		{"ingest --all", "0 chats read, 1 unchanged, 0 entries"},
	} {
		code, stdout, stderr := run(getenv, "", strings.Fields(step.args)...)
		if code != 0 || !strings.Contains(stdout, step.says) {
			t.Errorf("omp %s = %d, %q, %q, want %q", step.args, code, stdout, stderr, step.says)
		}
	}
	code, _, stderr := run(getenv, "{\"type\":\n", "ingest", file)
	if code != 0 || !strings.Contains(stderr, "names no type or time") {
		t.Errorf("a torn event: %d, %q, want it named and the chat read", code, stderr)
	}
}

func TestWrongArgumentsAreRefused(t *testing.T) {
	_, file, getenv := scratch(t)
	for _, args := range []string{"", "read", "ingest --all " + file, "ingest " + file + " " + file, "install --all", "uninstall " + file, "ingest --no-such"} {
		if code, _, stderr := run(getenv, "", strings.Fields(args)...); code != 2 || !strings.HasPrefix(stderr, "usage: callmeter omp") {
			t.Errorf("omp %s = %d, %q, want the usage and 2", args, code, stderr)
		}
	}
}

func TestInstallWritesTheExtensionAndUninstallLeavesAStrangers(t *testing.T) {
	home, _, getenv := scratch(t)
	path := extension.Path(home)
	if code, _, stderr := run(getenv, "", "install"); code != 0 {
		t.Fatalf("install = %d, %s", code, stderr)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
	if code, _, stderr := run(getenv, "", "uninstall"); code != 0 {
		t.Fatalf("uninstall = %d, %s", code, stderr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the extension after uninstall: %v", err)
	}
	if err := os.WriteFile(path, []byte("// my own\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, _ := run(getenv, "", "uninstall", "--home", home); code != 0 || !strings.Contains(stdout, "left as it is") {
		t.Errorf("uninstall over another's file = %d, %q", code, stdout)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("another's extension is gone: %v", err)
	}
}

// At a terminal the command reads its file and ends: nobody types events.
func TestATerminalIsNotWaitedFor(t *testing.T) {
	_, file, getenv := scratch(t)
	terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no terminal to open here: %v", err)
	}
	defer func() { _ = terminal.Close() }()
	ended := make(chan int, 1)
	go func() {
		ended <- CLI([]string{"omp", "ingest", file}, terminal, &strings.Builder{}, &strings.Builder{}, getenv)
	}()
	select {
	case code := <-ended:
		if code != 0 {
			t.Errorf("ingest = %d", code)
		}
	case <-time.After(30 * time.Second):
		t.Error("ingest waits for a terminal")
	}
}
