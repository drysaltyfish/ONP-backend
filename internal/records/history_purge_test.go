package records_test

import (
	"context"
	"net/http"
	"testing"
)

// TestPurgeOperationsOnlyDeletesExpiredRows pins the cleanup job: it removes the
// operations outside the retention window, keeps the recent ones, and never
// touches the audit log, which has its own retention.
func TestPurgeOperationsOnlyDeletesExpiredRows(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")

	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)
	id := record.str("id")
	updated := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": 1}, tenant, owner)
	if updated.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", updated.status, updated.raw)
	}
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE operations SET created_at = created_at - interval '200 days' "+
			"WHERE table_id=$1 AND seq = (SELECT min(seq) FROM operations WHERE table_id=$1)", tableID); err != nil {
		t.Fatalf("age the first operation: %v", err)
	}
	before := h.countRows("SELECT count(*) FROM audit_logs")
	if before == 0 {
		t.Fatal("expected audit rows from the record writes")
	}

	stats, err := h.records.PurgeOperations(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if stats.Deleted != 1 {
		t.Fatalf("purged %d operations, want 1", stats.Deleted)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("operations left = %d, want the retained one", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs"); got != before {
		t.Fatalf("audit rows = %d, want %d: the purge must not delete audit", got, before)
	}
	// The retained operation still answers, and the window now starts at it.
	history := h.get("/v1/records/"+id+"/history", tenant, owner)
	if got := len(history.list("items")); got != 1 {
		t.Fatalf("history items = %d, want 1: %s", got, history.raw)
	}
	window, err := h.records.HistoryWindow(h.ctx(tenant, owner), tableID)
	if err != nil {
		t.Fatalf("history window: %v", err)
	}
	if window.EarliestSeq != 2 {
		t.Fatalf("earliest restorable seq = %d, want 2", window.EarliestSeq)
	}
	// A second run is a no-op.
	again, err := h.records.PurgeOperations(context.Background())
	if err != nil {
		t.Fatalf("second purge: %v", err)
	}
	if again.Deleted != 0 {
		t.Fatalf("second purge deleted %d operations, want 0", again.Deleted)
	}
}
