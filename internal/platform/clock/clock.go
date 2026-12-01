package clock

import "time"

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
type Fixed struct {
	T time.Time
}

func (f *Fixed) Now() time.Time { return f.T.UTC() }

func (f *Fixed) Set(t time.Time) { f.T = t.UTC() }
