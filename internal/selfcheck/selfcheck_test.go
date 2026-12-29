package selfcheck

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/testjail"
)

// envStart makes the test binary one chat's hook: Start over that home.
const envStart = "SELFCHECK_TEST_START"

func TestMain(m *testing.M) {
	if home := os.Getenv(envStart); home != "" {
		if _, err := Start(home, os.Getenv(envStart+"_EXE"), time.Now()); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(testjail.Run(m))
}

// waitFor polls until ok, bounded.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Minute); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func lines(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

// script is a stand-in binary: it says it ran, then holds on until released,
// its folder is gone or this test run is. The test ends only after it has.
func script(t *testing.T, home string) (exe, ran, release string) {
	t.Helper()
	exe, ran, release = filepath.Join(home, "exe"), filepath.Join(home, "ran"), filepath.Join(home, "release")
	body := "#!/bin/sh\necho \"$1\" >>" + ran + "\nwhile [ ! -e " + release + " ] && [ -d " + home + " ] && kill -0 " + strconv.Itoa(os.Getpid()) +
		" 2>/dev/null; do sleep 0.05; done\n"
	if err := testjail.WriteExecutable(exe, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Errorf("release the stand-in: %v", err)
		}
		waitFor(t, "the stand-in to end", func() bool { return unclaimed(t, home) })
	})
	return exe, ran, release
}

// unclaimed reports that no process holds home's claim: the stand-in and what
// it runs inherit it, so then all of them have ended.
func unclaimed(t *testing.T, home string) bool {
	t.Helper()
	file, err := os.Open(filepath.Join(dir(home), "claim"))
	if errors.Is(err, fs.ErrNotExist) {
		return true // nothing was ever started
	}
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err == nil
}

func TestTwoProcessesStartOneSelfCheck(t *testing.T) {
	home := t.TempDir()
	exe, ran, release := script(t, home)
	var hooks []*exec.Cmd
	for range 2 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), envStart+"="+home, envStart+"_EXE="+exe)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		hooks = append(hooks, cmd)
	}
	for _, cmd := range hooks {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the check to run", func() bool { return lines(ran) != "" })
	// The claim is held while the check runs, however old the last one is.
	if started, err := Start(home, exe, time.Now().Add(48*time.Hour)); started || err != nil {
		t.Errorf("Start during a run = %t, %v; want false", started, err)
	}
	if got := lines(ran); got != "selfcheck\n" {
		t.Errorf("runs = %q, want one", got)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStartAfterTheClaimAndTheResults(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		claimed, result time.Duration // ages; 0: none
		want            bool
	}{
		{"never ran", 0, 0, true},
		{"the claimant died an hour ago", time.Hour, 0, false},
		{"the claim of a dead process expires", retryAfter, 0, true},
		{"results fresh", 0, Every, false},
		{"results over 7 days", 0, Every + time.Millisecond, true},
	} {
		home := t.TempDir()
		exe, _, release := script(t, home)
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.claimed != 0 {
			file, err := claim(home, now.Add(-tc.claimed))
			if err != nil || file == nil {
				t.Fatalf("%s: claim = %v, %v", tc.name, file, err)
			}
			if err := file.Close(); err != nil { // the claimant is gone
				t.Fatal(err)
			}
		}
		if tc.result != 0 {
			for _, path := range []string{ReconcilePath(home), RedactPath(home)} {
				if err := Write(path, Redact{TS: now.Add(-tc.result).UnixMilli()}); err != nil {
					t.Fatal(err)
				}
			}
		}
		started, err := Start(home, exe, now)
		if err != nil || started != tc.want {
			t.Errorf("%s: Start = %t, %v; want %t", tc.name, started, err, tc.want)
		}
		if started {
			waitFor(t, tc.name, func() bool { return lines(filepath.Join(home, "ran")) != "" })
		}
	}
}

func TestRunRunsEveryStepInOrderPastAFailedOne(t *testing.T) {
	home := t.TempDir()
	ran, exe := filepath.Join(home, "ran"), filepath.Join(home, "exe")
	if err := testjail.WriteExecutable(exe, []byte("#!/bin/sh\necho \"$*\" >>"+ran+"\n[ \"$1\" != backfill ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code := Run(context.Background(), exe); code != 1 {
		t.Errorf("Run = %d, want 1 for the failed step", code)
	}
	if got, want := lines(ran), "backfill\nreconcile --sample 20\nredact --check\n"; got != want {
		t.Errorf("steps = %q, want %q", got, want)
	}
}
