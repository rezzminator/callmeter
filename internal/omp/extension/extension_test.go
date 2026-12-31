package extension

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rezzminator/callmeter/internal/testjail"
)

func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

// TestExtension runs callmeter.test.ts, by bun or by omp, which is one.
func TestExtension(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		if bun, err = exec.LookPath("omp"); err != nil {
			t.Skip("neither bun nor omp is on PATH")
		}
	}
	test := exec.Command(bun, "test", "./callmeter.test.ts")
	test.Env = append(os.Environ(), "BUN_BE_BUN=1")
	if out, err := test.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func current(t *testing.T, home string) bool {
	t.Helper()
	is, err := Current(home)
	if err != nil {
		t.Fatal(err)
	}
	return is
}

func TestInstallReplacesAnOlderCopyAndUninstallTakesOnlyIt(t *testing.T) {
	home := t.TempDir()
	if current(t, home) {
		t.Fatal("an empty home has the extension")
	}
	if err := Uninstall(home); err != nil {
		t.Fatalf("uninstall from an empty home: %v", err)
	}
	if err := Install(home); err != nil {
		t.Fatal(err)
	}
	if !current(t, home) {
		t.Fatal("installed and not current")
	}
	first, err := os.Stat(Path(home))
	if err != nil {
		t.Fatal(err)
	}
	if err := Install(home); err != nil {
		t.Fatal(err)
	}
	if second, err := os.Stat(Path(home)); err != nil || !os.SameFile(first, second) {
		t.Fatalf("a reinstall that changes nothing replaced the file (%v)", err)
	}

	if err := os.WriteFile(Path(home), []byte(string(mark)+"(an older version)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current(t, home) {
		t.Fatal("an older copy is current")
	}
	if err := Install(home); err != nil || !current(t, home) {
		t.Fatalf("the older copy was not replaced (%v)", err)
	}

	other := filepath.Join(home, "extensions", "other.ts")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(home); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(filepath.Join(home, "extensions"))
	if err != nil || len(left) != 1 || left[0].Name() != "other.ts" {
		t.Fatalf("left after uninstall: %v (%v), want other.ts alone", left, err)
	}
}

func TestAnotherAuthorsFileStays(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(Path(home)), 0o700); err != nil {
		t.Fatal(err)
	}
	const theirs = "export default () => {};\n"
	if err := os.WriteFile(Path(home), []byte(theirs), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Install(home); !errors.Is(err, ErrForeign) {
		t.Fatalf("install = %v, want ErrForeign", err)
	}
	if err := Uninstall(home); !errors.Is(err, ErrForeign) {
		t.Fatalf("uninstall = %v, want ErrForeign", err)
	}
	if got, err := os.ReadFile(Path(home)); err != nil || string(got) != theirs {
		t.Fatalf("the file is now %q (%v)", got, err)
	}
	if current(t, home) {
		t.Fatal("another author's file is current")
	}
}

func TestInstallKeepsTheSettingsItRanWith(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PLUGIN_LOG_DIR", `/logs/with "quotes"`)
	t.Setenv("CALLMETER_HOME", "/store")
	t.Setenv("CALLMETER_BIN", "/one/run")
	if err := Install(home); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(Path(home))
	if err != nil {
		t.Fatal(err)
	}
	if want := envLine + `{"CALLMETER_HOME":"/store","PLUGIN_LOG_DIR":"/logs/with \"quotes\""};`; !strings.Contains(string(text), want) {
		t.Fatalf("the extension lacks the line %s", want)
	}
	t.Setenv("CALLMETER_HOME", "/moved")
	if !current(t, home) {
		t.Fatal("other settings make the extension another version")
	}
	if err := Install(home); err != nil {
		t.Fatal(err)
	}
	if text, err = os.ReadFile(Path(home)); err != nil || !strings.Contains(string(text), `"/moved"`) {
		t.Fatalf("a reinstall kept the old settings (%v)", err)
	}
}
