package collab

import (
	"sync"
	"time"
)

// tokenBucket is the per-connection inbound rate limiter. The burst is twice
// the sustained rate (spec.md §9: "突发为两倍").
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newTokenBucket(ratePerSecond int, now func() time.Time) *tokenBucket {
	if ratePerSecond < 1 {
		ratePerSecond = 1
	}
	if now == nil {
		now = func() time.Time { return time.Now() }
	}
	return &tokenBucket{
		rate:   float64(ratePerSecond),
		burst:  float64(ratePerSecond * 2),
		tokens: float64(ratePerSecond * 2),
		last:   now(),
		now:    now,
	}
}

// allow consumes one token if one is available.
func (b *tokenBucket) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// cursorThrottle bounds cursor forwarding per connection: at most rate frames
// per second overall and at most one per cell per cellInterval.
type cursorThrottle struct {
	mu           sync.Mutex
	bucket       *tokenBucket
	lastByCell   map[string]time.Time
	cellInterval time.Duration
	now          func() time.Time
}

func newCursorThrottle(ratePerSecond int, cellInterval time.Duration, now func() time.Time) *cursorThrottle {
	if ratePerSecond < 1 {
		ratePerSecond = 1
	}
	if cellInterval <= 0 {
		cellInterval = DefaultCursorCellInterval
	}
	return &cursorThrottle{
		bucket:       newTokenBucket(ratePerSecond, now),
		lastByCell:   make(map[string]time.Time, 8),
		cellInterval: cellInterval,
		now:          now,
	}
}

// allow reports whether one cursor position for cell may be forwarded now.
func (c *cursorThrottle) allow(cell string) bool {
	now := c.now()
	c.mu.Lock()
	if last, ok := c.lastByCell[cell]; ok && now.Sub(last) < c.cellInterval {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()
	if !c.bucket.allow() {
		return false
	}
	c.mu.Lock()
	c.lastByCell[cell] = now
	c.mu.Unlock()
	return true
}
