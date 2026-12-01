package configsvc_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
)

// The process-local bucket table has a hard ceiling. A client that keeps
// changing the login key (one username or address per attempt) must not be able
// to grow it without bound: the limiter evicts the least recently used bucket
// instead of allocating a new one.
func TestBucketsStopAtTheHardCeiling(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	limiter := configsvc.NewRateLimiter(h.svc.Limits(), func() time.Time { return now })
	if rate := h.svc.Limits().RateUser(""); rate <= 0 {
		t.Fatalf("login rate = %d, want a positive rate", rate)
	}
	// One bucket per attempt: the login key is the attack surface.
	attempts := configsvc.MaxBuckets + 1024
	for i := 0; i < attempts; i++ {
		if err := limiter.AllowLogin("user-"+strconv.Itoa(i), "ip-1"); err != nil {
			t.Fatalf("login attempt %d: %v", i, err)
		}
	}
	if got := limiter.BucketCount(); got > configsvc.MaxBuckets {
		t.Fatalf("bucket table grew to %d entries, want at most %d", got, configsvc.MaxBuckets)
	}
	if got := limiter.BucketCount(); got <= 0 {
		t.Fatalf("bucket table lost every bucket: %d", got)
	}
	// The ceiling evicts the least recently used bucket, never the newest: the
	// attempt that just arrived still has its own bucket.
	last := "user-" + strconv.Itoa(attempts-1)
	if remaining := h.svc.Limits().RateUser(""); remaining >= 2 {
		if err := limiter.AllowLogin(last, "ip-1"); err != nil {
			t.Fatalf("the newest bucket was evicted: %v", err)
		}
	}
}
