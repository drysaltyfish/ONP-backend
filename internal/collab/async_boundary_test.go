package collab_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

// TestRevocationDoesNotBlockTheCallerOnTheDatabase pins the async boundary of
// the revocation handler. authz.changed reaches OnEvent on the single event
// dispatch goroutine; revalidating a session costs two queries, so a tenant
// with many connections used to hold the whole event stream (revocations,
// configuration hot reloads, link repairs) for O(connections) round trips.
//
// The test suspends the first query of a revalidation with a table lock: the
// handler must still return, mark the sessions and hand the check to the
// revalidation pool, and the deferred check must still close the session once
// the database answers again.
func TestRevocationDoesNotBlockTheCallerOnTheDatabase(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	member := h.user(tenantID, "member")
	_, bindingID := h.bindTableRole(tenantID, ownerID, h.appOfTable(tableID), tableID, member, readerRole())

	c := h.dial(tableID, h.token(tenantID, member))
	c.hello(wait)

	h.unbind(tenantID, ownerID, h.appOfTable(tableID), bindingID)

	// Hold every read of the tenants row: it is the first query of one session
	// revalidation, so a synchronous revalidation cannot return while it is
	// held.
	ctx := context.Background()
	lock, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock: %v", err)
	}
	locked := true
	defer func() {
		if locked {
			_ = lock.Rollback(ctx)
		}
	}()
	if _, err := lock.Exec(ctx, "LOCK TABLE tenants IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock tenants: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.collab.OnEvent(ctx, ports.Event{
			Kind: "authz.changed", TenantID: tenantID,
			Subjects: []ports.Subject{{Type: "user", ID: member}},
		})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("OnEvent waited for the revocation queries; the event goroutine must only mark and enqueue")
	}

	// Release the database: the deferred revalidation still closes the session.
	if err := lock.Rollback(ctx); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	locked = false
	if code := c.waitClose(wait); code != collab.CloseForbidden {
		t.Fatalf("close code = %d, want 4403: the deferred revalidation must still revoke", code)
	}
}
