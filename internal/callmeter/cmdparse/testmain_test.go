package cmdparse

import (
	"os"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"

	"github.com/rezzminator/callmeter/internal/testjail"
)

// TestMain jails HOME, TMPDIR and CALLMETER_HOME before any test runs. See
// internal/testjail.
func TestMain(m *testing.M) {
	// A loaded machine must drop no parsed file: no call spends its glob time
	// unless a test says so.
	GlobClock = clock.NewFake(time.Now())
	os.Exit(testjail.Run(m))
}
