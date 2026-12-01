package clock_test

import (
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
)

func TestOrDefaultsToSystem(t *testing.T) {
	c := clock.Or(nil)
	if _, ok := c.(clock.System); !ok {
		t.Fatalf("Or(nil) = %T, want clock.System", c)
	}
}

func TestOrKeepsProvidedClock(t *testing.T) {
	f := &clock.Fixed{T: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	if got := clock.Or(f); got != f {
		t.Fatalf("Or(f) = %v, want the provided instance", got)
	}
}
