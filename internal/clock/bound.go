package clock

import (
	"sync/atomic"
	"time"
)

// boundFloor is the least a Bound may be; zero, the shipped binary's value, leaves every bound as written.
var boundFloor atomic.Int64

// boundFloorText is set only by a test's `go build -ldflags -X`: the floor of a built binary under test.
var boundFloorText string

func init() {
	if boundFloorText == "" {
		return
	}
	floor, err := time.ParseDuration(boundFloorText)
	if err != nil {
		panic("clock: the test floor of Bound: " + err.Error())
	}
	SetBoundFloor(floor)
}

// Bound is how long production code gives something outside it (a lock, a transcript budget, an interpreter)
// before giving up: d, or longer where a test raised the floor, so no test fails because a slow machine outran a
// product bound. A d that is not positive, "no bound" or "already past", is returned as it is.
func Bound(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return max(d, time.Duration(boundFloor.Load()))
}

// SetBoundFloor sets Bound's floor and returns the one it replaced. Its callers are test support alone:
// internal/testjail raises it in every test binary, and a test whose subject is a bound lifts it.
func SetBoundFloor(floor time.Duration) time.Duration {
	return time.Duration(boundFloor.Swap(int64(floor)))
}
