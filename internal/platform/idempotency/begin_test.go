package idempotency_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestBeginReclaimsExpiredReservation pins the two lease branches of Begin: a
// live reservation answers in-progress, and an expired one is reclaimed and
// reserved again. The expiry is a fixture written straight to the row because
// the store reads the wall clock.
func TestBeginReclaimsExpiredReservation(t *testing.T) {
	pool := testutil.Pool(t)
	store := idempotency.NewStore(pool)
	ctx := context.Background()
	reserve := func() idempotency.Outcome {
		t.Helper()
		_, outcome, err := store.Begin(ctx, "tenant-1", "key-1", "POST", "/v1/apps", "fp-1")
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		return outcome
	}

	if outcome := reserve(); outcome != idempotency.Proceed {
		t.Fatalf("first reservation: %v", outcome)
	}
	if outcome := reserve(); outcome != idempotency.InProgress {
		t.Fatalf("live reservation: %v", outcome)
	}
	if _, err := pool.Exec(ctx, "UPDATE idempotency_keys SET expires_at = now() - interval '1 second' "+
		"WHERE tenant_id = 'tenant-1' AND key = 'key-1'"); err != nil {
		t.Fatalf("expire reservation: %v", err)
	}
	if outcome := reserve(); outcome != idempotency.Proceed {
		t.Fatalf("expired reservation should be reclaimed: %v", outcome)
	}
	if outcome := reserve(); outcome != idempotency.InProgress {
		t.Fatalf("reclaimed reservation should be live: %v", outcome)
	}
}
