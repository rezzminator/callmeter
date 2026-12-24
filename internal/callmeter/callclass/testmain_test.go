package callclass

import (
	"os"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
	"github.com/rezzminator/callmeter/internal/clock"
	"github.com/rezzminator/callmeter/internal/testjail"
)

// TestMain jails the package's tests (internal/testjail).
func TestMain(m *testing.M) {
	// A loaded machine must drop no parsed file: no call spends its glob time
	// unless a test says so.
	cmdparse.GlobClock = clock.NewFake(time.Now())
	os.Exit(testjail.Run(m))
}
