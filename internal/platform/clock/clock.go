package clock

import (
	"sync"
	"time"
)

// Clock is injectable so tests can replay time.
type Clock interface {
	Now() time.Time
}

// Or returns c, or System when c is nil.
func Or(c Clock) Clock {
	if c == nil {
		return System{}
	}
	return c
}

type System struct{}

func (System) Now() time.Time { return time.Now().UTC() }

// Fixed returns a clock pinned at T; advance with Set.
//
// The pinned time is read by the goroutines a test starts (workers, sweeps) and
// moved by the test itself, so the field is guarded: a race detector run of the
// jobs package reported the unsynchronised read/write pair.
type Fixed struct {
	mu sync.RWMutex
	T  time.Time
}

func (f *Fixed) Now() time.Time {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.T.UTC()
}

func (f *Fixed) Set(t time.Time) {
	f.mu.Lock()
	f.T = t.UTC()
	f.mu.Unlock()
}
