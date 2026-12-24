package hookentry

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/rezzminator/callmeter/internal/callmeter/cmdparse"
	"github.com/rezzminator/callmeter/internal/clock"

	"github.com/rezzminator/callmeter/internal/testjail"
)

// TestMain gives this package a short, canonical TMPDIR before any test builds
// a path from it. See internal/testjail for why both properties matter.
func TestMain(m *testing.M) {
	// A replay must store the same rows on a loaded machine: a wait for a line
	// no one is writing steps its own clock instead of reading the wall.
	settleClock = &stepClock{at: time.Now()}
	// A loaded machine must drop no parsed file: no call spends its glob time.
	cmdparse.GlobClock = clock.NewFake(time.Now())
	os.Exit(testjail.Run(m))
}

// stepClock is a settle wait's clock that never waits: each Sleep runs onSleep,
// steps the clock by its duration and returns, so a wait ends at its bound, or
// at what onSleep wrote, however slow the machine.
type stepClock struct {
	mu      sync.Mutex
	at      time.Time
	slept   time.Duration
	sleeps  int
	onSleep func()
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *stepClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.at, c.slept, c.sleeps = c.at.Add(d), c.slept+d, c.sleeps+1
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return ctx.Err()
}

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	_ = c.Sleep(context.Background(), d)
	fired := make(chan time.Time, 1)
	fired <- c.Now()
	return fired
}

// stepSettle gives one test its own settle clock: onSleep, when not nil, runs
// at each wait, as the writer the hook waits for.
func stepSettle(t *testing.T, onSleep func()) *stepClock {
	t.Helper()
	orig := settleClock
	t.Cleanup(func() { settleClock = orig })
	stepped := &stepClock{at: time.Now(), onSleep: onSleep}
	settleClock = stepped
	return stepped
}
