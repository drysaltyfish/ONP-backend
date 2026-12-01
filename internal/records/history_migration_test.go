package records_test

import (
	"context"
	"testing"
)

// TestOperationsAcceptTheSuppressedBroadcastState pins migration 0013: the bulk
// write paths (import, table-level restore) insert their operations as
// suppressed so the per-operation broadcast can be replaced by one summary
// frame, and the state constraint has to accept them.
func TestOperationsAcceptTheSuppressedBroadcastState(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)

	_, err := h.pool.Exec(context.Background(),
		"INSERT INTO operations (tenant_id, table_id, seq, record_id, field_id, actor_id, base_version, "+
			"result_version, kind, before_value, after_value, request_id, broadcast_status, created_at) "+
			"VALUES ($1,$2,$3,$4,$5,$6,1,2,'cell_write','\"a\"','\"b\"','req-suppressed','suppressed',now())",
		tenant, tableID, int64(1_000), record.str("id"), title.ID, owner)
	if err != nil {
		t.Fatalf("insert a suppressed operation: %v", err)
	}
	// The unknown state is still rejected, so the constraint is the only gate.
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO operations (tenant_id, table_id, seq, record_id, actor_id, result_version, kind, "+
			"request_id, broadcast_status, created_at) VALUES ($1,$2,$3,$4,$5,2,'record_deleted','req-bad','bogus',now())",
		tenant, tableID, int64(1_001), record.str("id"), owner); err == nil {
		t.Fatal("an unregistered broadcast state must be rejected")
	}
}
