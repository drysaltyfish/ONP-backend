package configsvc

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// bucket is one token bucket. Capacity equals the configured rate and tokens
// refill once per second, so a client may burst up to rate and then sustains
// exactly rate requests per second.
type bucket struct {
	tokens float64
	last   time.Time
	rate   int
}

// RateLimiter is the process-local tenant-and-user token bucket. A single
// instance is exact; with N instances the effective ceiling is N times the
// configured rate (documented deployment assumption).
type RateLimiter struct {
	limits *Limits
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

// NewRateLimiter builds a limiter over the shared limit snapshots.
func NewRateLimiter(limits *Limits, now func() time.Time) *RateLimiter {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &RateLimiter{limits: limits, now: now, buckets: map[string]*bucket{}}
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

// consume takes one token from a bucket and reports retry_after seconds when
// empty.
func (r *RateLimiter) consume(dimension, key string, rate int) *errs.Error {
	if rate <= 0 {
		return nil
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	b, ok := r.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(rate), last: now, rate: rate}
		r.buckets[key] = b
	}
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

// pruneLocked drops buckets that have been idle long enough to be full again.
func (r *RateLimiter) pruneLocked(now time.Time) {
	if len(r.buckets) < 4096 {
		return
	}
	for key, b := range r.buckets {
		if now.Sub(b.last) > 10*time.Minute {
			delete(r.buckets, key)
		}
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
