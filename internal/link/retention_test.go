package link_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// TestDuplexFieldRejectsACrossTenantTarget covers the other half of acceptance
// G: a table of another tenant is refused exactly like a table of another
// application, so the error cannot be used to probe for foreign tables.
func TestDuplexFieldRejectsACrossTenantTarget(t *testing.T) {
	h := newHarness(t)
	first := h.tenant()
	second := h.tenant()
	_, sourceTable := h.newApp(first.TenantID, first.UserID, "duplex-tenant-a")
	_, foreignTable := h.newApp(second.TenantID, second.UserID, "duplex-tenant-b")
	res := h.post("/v1/tables/"+sourceTable+"/fields", map[string]any{
		"name": "related", "type": string(fieldtype.DuplexLink),
		"property": map[string]any{link.PropertyTargetTableID: foreignTable},
	}, first.TenantID, first.UserID)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("cross-tenant target = %d %s", res.status, res.raw)
	}
	if fields := res.fields(); len(fields) != 1 {
		t.Fatalf("details.fields = %v", fields)
	}
}

// TestPurgeRemovesEdgesOfAPurgedTable covers the retention half of the edge
// table: a physically removed target table takes the edges that point at it.
func TestPurgeRemovesEdgesOfAPurgedTable(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA},
	})["id"].(string)
	if got := h.edgeCount(f.sourceTable, source, forward.ID); got != 1 {
		t.Fatalf("forward edges = %d, want 1", got)
	}
	// Age the target table past the restore window, then run the retention task.
	if _, err := h.Pool.Exec(context.Background(),
		"UPDATE tables SET deleted_at = now() - interval '40 days' WHERE id=$1", f.targetTable); err != nil {
		t.Fatalf("age target table: %v", err)
	}
	if _, err := h.Runtime.Data.PurgeExpired(context.Background()); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if got := h.countRows("SELECT count(*) FROM record_links WHERE target_table_id=$1", f.targetTable); got != 0 {
		t.Fatalf("edges of a purged table = %d, want 0", got)
	}
}
