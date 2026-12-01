package query_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/jackc/pgx/v5"
)

// A snapshot read runs inside the caller's REPEATABLE READ transaction. It may
// not take a second pool connection: a collaboration resume holds one connection
// for the whole catch-up, and a second acquire per page is exactly how the pool
// runs out at a reconnect spike.
func TestSnapshotPageTakesNoSecondPoolConnection(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 3)
	ctx := h.ctx(f.tenant, f.owner)

	// The scope is the caller's preparation step and runs outside the
	// transaction; everything the page read needs afterwards comes from tx.
	scope, err := h.query.PrepareSnapshot(ctx, data.Table{ID: f.table, TenantID: f.tenant})
	if err != nil {
		t.Fatalf("prepare snapshot scope: %v", err)
	}

	err = db.InTx(ctx, h.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		held := h.pool.Stat().AcquireCount()
		if _, err := h.query.SnapshotPage(ctx, tx, scope, query.Request{Limit: 100}); err != nil {
			return err
		}
		if extra := h.pool.Stat().AcquireCount() - held; extra != 0 {
			t.Fatalf("snapshot read took %d extra pool connections, want 0", extra)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
}
