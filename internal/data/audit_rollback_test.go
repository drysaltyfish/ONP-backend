package data_test

import (
	"net/http"
	"testing"
)

// A committed schema change must always have its audit row, so an audit failure
// aborts the business transaction (the project-wide rule established by the
// audit slice).
func TestAuditFailureRollsBackAppCreation(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	// The audit store is unhealthy from here on: hiding the append-only table
	// makes every audit write fail exactly like an unavailable store.
	h.failAudit(true)

	res := h.post("/v1/apps", map[string]any{"name": "Alpha"}, tenantID, alice)
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("app creation with a failing audit sink = %d %s", res.status, res.raw)
	}
	for _, table := range []string{"apps", "tables", "fields", "roles", "role_bindings"} {
		if got := h.countRows(t, "SELECT count(*) FROM "+table); got != 0 {
			t.Fatalf("%s rows after rollback = %d, want 0", table, got)
		}
	}
}

func TestAuditFailureRollsBackFieldChanges(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	// Turn audit failures on only after the fixtures were created.
	h.failAudit(true)

	res := h.createField(tableID, tenantID, alice, map[string]any{"name": "boom", "type": "text"})
	if res.status != http.StatusInternalServerError {
		t.Fatalf("field creation with a failing audit sink = %d %s", res.status, res.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM fields WHERE table_id=$1", tableID); got != 5 {
		t.Fatalf("fields after rollback = %d, want 5", got)
	}
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("field_count after rollback = %d, want 1", got)
	}
	h.failAudit(false)
	if got := h.countRows(t, "SELECT count(*) FROM audit_logs WHERE action='field.create'"); got != 5 {
		t.Fatalf("field.create audit rows = %d, want the 5 fixture rows only", got)
	}
}
