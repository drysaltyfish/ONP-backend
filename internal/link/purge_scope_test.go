package link_test

import (
	"context"
	"testing"
)

// seedOrphanEdge writes one relation edge whose field definition does not exist.
// The row is what a field delete interrupted before its transaction committed
// would leave behind: the edge is unreachable from any field, so only the
// retention sweep can remove it.
func (h *harness) seedOrphanEdge(tableID, edgeID string) {
	h.t.Helper()
	_, err := h.Pool.Exec(context.Background(),
		`INSERT INTO record_links (id, tenant_id, app_id, table_id, record_id, field_id, target_table_id, target_record_id, created_at, updated_at)
		 SELECT $1, t.tenant_id, t.app_id, t.id, $2, $3, t.id, $2, now(), now() FROM tables t WHERE t.id = $4`,
		edgeID, "01ORPHANRECORD00000000000"+edgeID[len(edgeID)-1:], "01ORPHANFIELD000000000000", tableID)
	if err != nil {
		h.t.Fatalf("seed orphan relation edge: %v", err)
	}
}

// TestPurgeScopesTheOrphanSweepToThePurgedTenant covers the cross-tenant half of
// the retention half of the edge table: the sweep for edges whose field
// definition is gone must never leave the tenant whose table expired, and it
// must still remove the orphan of that tenant.
func TestPurgeScopesTheOrphanSweepToThePurgedTenant(t *testing.T) {
	h := newHarness(t)
	first := h.tenant()
	second := h.tenant()
	_, agedTable := h.newApp(first.TenantID, first.UserID, "purge-scope-a-expired")
	_, liveTableA := h.newApp(first.TenantID, first.UserID, "purge-scope-a-live")
	_, liveTableB := h.newApp(second.TenantID, second.UserID, "purge-scope-b")
	h.seedOrphanEdge(liveTableA, "01ORPHANEDGE0000000000001")
	h.seedOrphanEdge(liveTableB, "01ORPHANEDGE0000000000002")

	if _, err := h.Pool.Exec(context.Background(),
		"UPDATE tables SET deleted_at = now() - interval '40 days' WHERE id=$1", agedTable); err != nil {
		t.Fatalf("age table: %v", err)
	}
	if _, err := h.Runtime.Data.PurgeExpired(context.Background()); err != nil {
		t.Fatalf("purge: %v", err)
	}

	if got := h.countRows("SELECT count(*) FROM record_links WHERE id=$1", "01ORPHANEDGE0000000000001"); got != 0 {
		t.Fatalf("orphan edge of the purged tenant = %d, want 0", got)
	}
	if got := h.countRows("SELECT count(*) FROM record_links WHERE id=$1", "01ORPHANEDGE0000000000002"); got != 1 {
		t.Fatalf("orphan edge of the untouched tenant = %d, want 1: a purge must not sweep every tenant", got)
	}
}
