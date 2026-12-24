package outcome

import (
	"sync"
	"time"

	"github.com/rezzminator/callmeter/internal/clock"
)

// hold is how long this process has held a store's write lock: one process is
// one run, so its End takes the longest there was.
var hold struct {
	sync.Mutex
	since   time.Time // zero while no lock is held
	longest time.Duration
}

// Locked says a transaction took the write lock; released says it is given
// back, committed or not.
func Locked() (released func()) {
	hold.Lock()
	defer hold.Unlock()
	hold.since = clock.Real.Now()
	return func() {
		hold.Lock()
		defer hold.Unlock()
		if !hold.since.IsZero() {
			hold.longest = max(hold.longest, clock.Real.Now().Sub(hold.since))
			hold.since = time.Time{}
		}
	}
}

// LongestHold counts the lock still held: End runs inside its transaction.
func LongestHold() time.Duration {
	hold.Lock()
	defer hold.Unlock()
	if hold.since.IsZero() {
		return hold.longest
	}
	return max(hold.longest, clock.Real.Now().Sub(hold.since))
}

func resetHold() {
	hold.Lock()
	defer hold.Unlock()
	hold.since, hold.longest = time.Time{}, 0
}
