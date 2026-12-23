package callmeter

import (
	"os"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
	"github.com/rezzminator/callmeter/internal/clock"

	"github.com/rezzminator/callmeter/internal/testjail"
)

// TestMain gives this package a short, canonical TMPDIR before any test builds
// a path from it. See internal/testjail for why both properties matter.
func TestMain(m *testing.M) {
	// A loaded machine must drop no parsed file: no call spends its glob time
	// unless a test says so.
	cmdparse.GlobClock = clock.NewFake(time.Now())
	// No test waits out the pause between two write batches.
	pauseClock = steppedPause{Clock: clock.Real, onSleep: func(time.Duration) {}}
	ShortWrite = time.Hour // a write ends by its rows, however slow the machine; a test of its time sets it
	os.Exit(testjail.Run(m))
}
