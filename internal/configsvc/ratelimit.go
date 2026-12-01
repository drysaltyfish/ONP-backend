package configsvc

import (
	"container/list"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// MaxBuckets is the hard ceiling of the process-local bucket table.
//
// The login dimension keys a bucket by (username, client address), so an
// unauthenticated caller can mint one bucket per attempt; without a ceiling the
// table grows with the number of attempts and never shrinks while the keys stay
// active. The limiter evicts the least recently used bucket instead, which keeps
// the token-bucket semantics of every key that is still in use.
const MaxBuckets = 65536

// bucket is one token bucket. Capacity equals the configured rate and tokens
// refill once per second, so a client may burst up to rate and then sustains
// exactly rate requests per second.
type bucket struct {
	tokens float64
	last   time.Time
	rate   int
}

// bucketEntry is one bucket and the key it is filed under, so eviction can
// remove the map entry it belongs to.
type bucketEntry struct {
	key string
	b   bucket
}

// RateLimiter is the process-local tenant-and-user token bucket. A single
// instance is exact; with N instances the effective ceiling is N times the
// configured rate (documented deployment assumption).
//
// The bucket table is bounded by MaxBuckets: at the ceiling the least recently
// used bucket is dropped, and a bucket dropped that way restarts full — the same
// state an idle bucket reaches by refilling, so eviction never hands a blocked
// client more than one extra burst.
type RateLimiter struct {
	limits *Limits
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]*list.Element // key -> element whose Value is *bucketEntry
	order   *list.List               // most recently used first
}

// NewRateLimiter builds a limiter over the shared limit snapshots.
func NewRateLimiter(limits *Limits, now func() time.Time) *RateLimiter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &RateLimiter{
		limits: limits, now: now,
		buckets: map[string]*list.Element{}, order: list.New(),
	}
}

// Check consumes one token for the tenant and one for the user. It returns the
// canonical 429 error when either bucket is empty.
func (r *RateLimiter) Check(tenantID, userID string) *errs.Error {
	if tenantID != "" {
		if e := r.consume("tenant", "t:"+tenantID, r.limits.RateTenant(tenantID)); e != nil {
			return e
		}
	}
	if tenantID != "" && userID != "" {
		if e := r.consume("user", "u:"+tenantID+":"+userID, r.limits.RateUser(tenantID)); e != nil {
			return e
		}
	}
	return nil
}

// AllowLogin is the optional hook for the login endpoint: an extra bucket
// keyed by username and client IP, using the smaller user rate so password
// guessing cannot bypass the account lockout.
func (r *RateLimiter) AllowLogin(username, ipHash string) *errs.Error {
	rate := r.limits.RateUser("")
	if rate <= 0 {
		return nil
	}
	key := "login:" + strings.ToLower(username) + "|" + ipHash
	return r.consume("login", key, rate)
}

// BucketCount reports how many buckets the table currently holds. It is the
// observability surface of the hard ceiling: it never exceeds MaxBuckets.
func (r *RateLimiter) BucketCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.buckets)
}

// consume takes one token from a bucket and reports retry_after seconds when
// empty.
func (r *RateLimiter) consume(dimension, key string, rate int) *errs.Error {
	if rate <= 0 {
		return nil
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	el, ok := r.buckets[key]
	if !ok {
		el = r.order.PushFront(&bucketEntry{
			key: key,
			b:   bucket{tokens: float64(rate), last: now, rate: rate},
		})
		r.buckets[key] = el
		r.evictLocked()
	} else {
		r.order.MoveToFront(el)
	}
	b := &el.Value.(*bucketEntry).b
	// Adopt a raised or lowered rate immediately; refill is capped by capacity.
	if b.rate != rate {
		b.rate = rate
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(float64(b.rate), b.tokens+elapsed*float64(b.rate))
		b.last = now
	}
	if b.tokens < 1 {
		retry := int(math.Ceil((1 - b.tokens) / float64(b.rate)))
		if retry < 1 {
			retry = 1
		}
		e := errs.New("limit.rate_exceeded", http.StatusTooManyRequests, "request rate limit exceeded")
		e.Details = map[string]any{
			"bucket": dimension, "rate": b.rate, "current": b.rate, "retry_after": retry,
		}
		return e
	}
	b.tokens--
	return nil
}

// evictLocked drops the least recently used buckets until the table is back at
// or under MaxBuckets. A regular consume only ever pushes one bucket, so the
// loop removes at most one entry.
func (r *RateLimiter) evictLocked() {
	for len(r.buckets) > MaxBuckets {
		back := r.order.Back()
		if back == nil {
			return
		}
		entry := back.Value.(*bucketEntry)
		r.order.Remove(back)
		delete(r.buckets, entry.key)
	}
}

// Middleware enforces both buckets. Health and readiness checks never count.
func (r *RateLimiter) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if exemptFromRateLimit(req.URL.Path) {
				next.ServeHTTP(w, req)
				return
			}
			if e := r.Check(reqctx.TenantID(req.Context()), reqctx.UserID(req.Context())); e != nil {
				if retry, ok := e.Details["retry_after"].(int); ok {
					w.Header().Set("Retry-After", strconv.Itoa(retry))
				}
				errs.Write(w, req, e)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

func exemptFromRateLimit(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/livez":
		return true
	}
	return false
}

// RateLimit exposes the middleware for the request pipeline.
func (s *Service) RateLimit() func(http.Handler) http.Handler { return s.limiter.Middleware() }

// RateLimiter exposes the limiter for the login hook and tests.
func (s *Service) RateLimiter() *RateLimiter { return s.limiter }
