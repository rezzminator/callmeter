package pluginlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const demoHome = "/srv/demo-user"

// openIn is Open with the plugin log directory dir and the level given.
func openIn(t *testing.T, dir, level string, screen *bytes.Buffer) Bound {
	t.Helper()
	env := map[string]string{EnvDir: dir, EnvLevel: level, "HOME": demoHome}
	return Open("1.2.3", func(name string) string { return env[name] }, screen).Bind("s-1")
}

// rows are the rows of every level file under dir, in the order of files.
func rows(t *testing.T, dir string) (all []map[string]any) {
	t.Helper()
	for _, name := range []string{"debug", "info", "warnings", "errors"} {
		raw, err := os.ReadFile(filepath.Join(dir, plugin, name+".jsonl"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var row map[string]any
			if err := json.Unmarshal([]byte(text), &row); err != nil {
				t.Fatalf("row %q: %v", text, err)
			}
			all = append(all, row)
		}
	}
	return all
}

// TestLogLevel: the level is the lowest one written; one the door does not know
// is said once and changes nothing.
func TestLogLevel(t *testing.T) {
	for _, tc := range []struct {
		level string
		want  []string
	}{
		{"debug", []string{"debug-row", "info-row", "warning-row", "error-row"}},
		{"info", []string{"info-row", "warning-row", "error-row"}},
		{"warning", []string{"warning-row", "error-row"}},
		{"error", []string{"error-row"}},
		{"", []string{"debug-row", "info-row", "warning-row", "error-row"}}, // a test's own default
		{"loud", []string{"debug-row", "info-row", "log-level-invalid", "warning-row", "error-row"}},
		{"loud", []string{"debug-row", "info-row", "warning-row", "error-row"}},
	} {
		dir := t.TempDir()
		var screen bytes.Buffer
		log := openIn(t, dir, tc.level, &screen)
		for _, level := range []string{"debug", "info", "warning", "error"} {
			log.Record(Row{Level: level, Event: level + "-row", Msg: "m", Where: "w"})
		}
		var got []string
		for _, row := range rows(t, dir) {
			got = append(got, row["event"].(string))
		}
		if !slices.Equal(got, tc.want) || screen.Len() != 0 {
			t.Errorf("%s=%q writes %q, screen %q; want %q and an empty screen", EnvLevel, tc.level, got, screen.String(), tc.want)
		}
	}
}

// TestNoRowHoldsWhatIdentifies: what the door cuts out of a msg and of a
// declared field's value, and what it leaves.
func TestNoRowHoldsWhatIdentifies(t *testing.T) {
	body := strings.Repeat("b", 65)
	for _, tc := range []struct {
		name  string
		field Field
		given any
		want  any
	}{
		{"the home", FieldPath, "open " + demoHome + "/a.jsonl: denied", "open ~/a.jsonl: denied"},
		{"the encoded home", FieldPath, "projects/-srv-demo-user-app/x", "projects/-~-app/x"},
		{"an address", FieldError, "for demo.user@example.com now", "for [email] now"},
		{"a secret", FieldError, "key sk-abcdefgh12345678 refused", "key [secret] refused"},
		{"a quoted body", FieldError, `bad value "` + body + `"`, `bad value "[body]"`},
		{"a quoted name", FieldError, `bad value "` + body[1:] + `"`, `bad value "` + body[1:] + `"`},
		{"a long value", FieldError, strings.Repeat("ab ", 200), strings.Repeat("ab ", 200)[:512] + "… [600 bytes]"},
		{"an undeclared field", Field("prompt"), "write me a poem", "[undeclared]"},
		{"a number", FieldRows, 7, 7.0},
		{"nothing", FieldError, "", ""},
	} {
		dir := t.TempDir()
		var screen bytes.Buffer
		log := openIn(t, dir, "", &screen)
		log.Record(Row{Level: "info", Event: "e", Msg: "m", Where: "w", Detail: Fields{tc.field: tc.given}})
		if text, ok := tc.given.(string); ok && tc.field != "prompt" {
			log.Failed(Row{Event: "f", Where: "w"}, errors.New(text), nil)
		}
		written := rows(t, dir)
		detail := written[0]["detail"].(map[string]any)
		if detail[string(tc.field)] != tc.want || detail["run"] == "" || written[0]["session"] != "s-1" {
			t.Errorf("%s: row = %v, want %s %q, the run's id and the chat", tc.name, written[0], tc.field, tc.want)
		}
		if len(written) == 2 && tc.name != "a long value" { // its msg is cut at its own length
			if msg := written[1]["msg"]; msg != "f: "+tc.want.(string) {
				t.Errorf("%s: msg = %q, want %q", tc.name, msg, "f: "+tc.want.(string))
			}
		}
	}
}

// TestFacadeLogGuard drives scripts/facade-log.sh over a repository of its own:
// a new call round the door fails, and what it could not check is an error.
func TestFacadeLogGuard(t *testing.T) {
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "facade-log.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		quiet = "package demo\n"
		loud  = quiet + "\nfunc f() { fmt.Fprintf(stderr, \"x\") }\n"
	)
	for _, tc := range []struct {
		name   string
		files  map[string]string
		code   int
		answer string // the whole output, or its start where the script goes on to advise
	}{
		{"none above the baseline", map[string]string{"internal/demo/a.go": loud, "scripts/facade-log.baseline": "internal/demo/a.go 1\n"}, 0,
			"CHECK facade-log PASS 1 calls in 1 files, none above the baseline\n"},
		{"the door itself is free", map[string]string{"internal/demo/a.go": quiet, "internal/pluginlog/a.go": loud, "scripts/facade-log.baseline": ""}, 0,
			"CHECK facade-log PASS 0 calls in 0 files, none above the baseline\n"},
		{"one more call", map[string]string{"internal/demo/a.go": loud, "scripts/facade-log.baseline": ""}, 1,
			"CHECK facade-log FAIL internal/demo/a.go has 1, baseline 0; "},
		{"no baseline", map[string]string{"internal/demo/a.go": loud}, 2,
			"CHECK facade-log ERROR no scripts/facade-log.baseline: write it with scripts/facade-log.sh --measure\n"},
		{"no Go file", map[string]string{"scripts/facade-log.baseline": ""}, 2,
			"CHECK facade-log ERROR git listed no Go file under cmd/ and internal/\n"},
	} {
		dir := t.TempDir()
		tc.files["scripts/facade-log.sh"] = string(script)
		for name, content := range tc.files {
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, out)
		}
		cmd := exec.Command("bash", "scripts/facade-log.sh")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		got := string(out)
		if tc.code == 1 && len(got) > len(tc.answer) {
			got = got[:len(tc.answer)]
		}
		if cmd.ProcessState.ExitCode() != tc.code || got != tc.answer {
			t.Errorf("%s: exit %d, %q; want exit %d, %q", tc.name, cmd.ProcessState.ExitCode(), out, tc.code, tc.answer)
		}
	}
}
