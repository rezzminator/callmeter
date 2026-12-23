package hookentry

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/paths"
)

func TestSessionStartShowsTheAlarmAndStopStartsTheSelfCheck(t *testing.T) {
	root, userHome := t.TempDir(), t.TempDir()
	var person bytes.Buffer
	var started []string
	Person = &person
	StartSelfCheck = func(home string, _ time.Time) error { started = append(started, home); return nil }
	t.Cleanup(func() { Person, StartSelfCheck = nil, nil })

	env := map[string]string{paths.EnvHome: root, "HOME": userHome, "PLUGIN_LOG_DIR": t.TempDir(), "CALLMETER_ALARM_DISK_BYTES": "1"}
	run := func(event string) string {
		t.Helper()
		person.Reset()
		var stderr bytes.Buffer
		payload := `{"hook_event_name":"` + event + `","session_id":"11111111-aaaa-4bbb-8ccc-000000000001","source":"startup"}`
		if code := Callmeter(strings.NewReader(payload), &stderr, mapEnv(env)); code != 0 {
			t.Fatalf("%s: exit %d, stderr %q", event, code, stderr.String())
		}
		return person.String()
	}
	store := filepath.Join(root, "callmeter.db")
	if err := os.WriteFile(store, []byte("not a database, long enough to be read as one and refused"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := `{"systemMessage":"callmeter records nothing on this machine: the store is corrupt — run ` + "`callmeter doctor`" + `"}` + "\n"
	if got := run("SessionStart"); got != want {
		t.Fatalf("broken store: %q, want %q", got, want)
	}
	if err := os.Remove(store); err != nil {
		t.Fatal(err)
	}
	if got, want := run("SessionStart"), `{"systemMessage":"callmeter records again"}`+"\n"; got != want {
		t.Fatalf("repaired: %q, want %q", got, want)
	}
	if got := run("SessionStart"); got != "" || len(started) != 0 {
		t.Fatalf("quiet start: %q, self checks started %v", got, started)
	}
	if got := run("Stop"); got != "" || len(started) != 1 || started[0] != root {
		t.Fatalf("Stop: %q, self checks started %v, want one for %s", got, started, root)
	}
	env["CALLMETER_SELF_CHECK"] = "off"
	if run("Stop"); len(started) != 1 {
		t.Fatalf("switched off: self checks started %v", started)
	}
}
