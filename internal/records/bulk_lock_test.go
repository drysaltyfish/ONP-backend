package records_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
)

// TestBulkCreateBoundsTheWaitForTheTableLock pins the import half of ticket 26
// item 1: a bulk write takes the table row lock and holds it until commit, so a
// second import of the same table must give up with a typed 409/503 instead of
// waiting for the first one to finish.
func TestBulkCreateBoundsTheWaitForTheTableLock(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")

	// Hold the row lock the bulk write needs, exactly like a concurrent import
	// would: LockTable is a SELECT … FOR UPDATE on the table row.
	holder, err := h.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin holder transaction: %v", err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(context.Background(),
		"SELECT id FROM tables WHERE id=$1 AND tenant_id=$2 FOR UPDATE", tableID, tenant); err != nil {
		t.Fatalf("lock the table row: %v", err)
	}

	row := map[string]any{title.ID: "imported"}
	done := make(chan error, 1)
	go func() {
		_, err := h.records.BulkCreate(h.ctx(tenant, owner), tableID, records.BulkCreateInput{
			Rows: func() (map[string]any, bool, error) {
				return row, true, nil
			},
			LockTimeout: 200 * time.Millisecond,
		})
		done <- err
	}()

	started := time.Now()
	select {
	case err := <-done:
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("a bulk write past the table lock was accepted")
		}
		typed, ok := errs.As(err)
		if !ok {
			t.Fatalf("lock wait failure is %T, want a typed 409/503: %v", err, err)
		}
		if typed.Status != 409 && typed.Status != 503 {
			t.Fatalf("lock wait failure = %d %s, want 409 or 503", typed.Status, typed.Code)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("lock wait took %s, want the short lock timeout", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a bulk write waited for the table lock without a bound")
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("a refused bulk write left %d records behind", got)
	}

	// Releasing the lock lets the same write succeed: the bound is a wait
	// bound, not a permanent refusal.
	if err := holder.Rollback(context.Background()); err != nil {
		t.Fatalf("release the table lock: %v", err)
	}
	served := false
	if _, err := h.records.BulkCreate(h.ctx(tenant, owner), tableID, records.BulkCreateInput{
		Rows: func() (map[string]any, bool, error) {
			if served {
				return nil, false, nil
			}
			served = true
			return row, true, nil
		},
		LockTimeout: 2 * time.Second,
	}); err != nil {
		t.Fatalf("bulk write after the lock was released: %v", err)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("records = %d, want the one row of the retried write", got)
	}
}
