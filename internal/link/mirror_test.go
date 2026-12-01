package link_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// seedEdge writes one relation and its mirror edge, which is what the write path
// of ticket 02 does for every stored target. The record ids are fictional: the
// edge table references no records row.
func (h *harness) seedEdge(sourceTable, targetTable, fieldID, mirrorID, targetRecord string) {
	h.t.Helper()
	const sourceRecord = "01SEEDRECORD0000000000001"
	const mirrorRecord = "01SEEDRECORD0000000000002"
	_, err := h.Pool.Exec(context.Background(),
		`INSERT INTO record_links (id, tenant_id, app_id, table_id, record_id, field_id, target_table_id, target_record_id, created_at, updated_at)
		 SELECT v.id, t.tenant_id, t.app_id, v.table_id, v.record_id, v.field_id, v.target_table_id, v.target_record_id, now(), now()
		 FROM (VALUES ($1, $2, $3, $4, $5, $6), ($7, $8, $9, $10, $11, $12))
		   AS v(id, table_id, record_id, field_id, target_table_id, target_record_id)
		 JOIN tables t ON t.id = v.table_id`,
		"edge-forward", sourceTable, sourceRecord, fieldID, targetTable, targetRecord,
		"edge-mirror", targetTable, mirrorRecord, mirrorID, sourceTable, sourceRecord)
	if err != nil {
		h.t.Fatalf("seed relation edges: %v", err)
	}
}

// TestDuplexFieldCreatesTheMirrorField covers acceptance A: creating a
// bidirectional relation on A pointing at B creates the reverse field on B and
// the two fields name each other through symmetry_of.
func TestDuplexFieldCreatesTheMirrorField(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	if mirror.Type != fieldtype.DuplexLink {
		t.Fatalf("mirror type = %q", mirror.Type)
	}
	if got := mirror.Property[link.PropertyTargetTableID]; got != f.sourceTable {
		t.Fatalf("mirror target_table_id = %v, want %q", got, f.sourceTable)
	}
	if got := mirror.Property[link.PropertySymmetryOf]; got != forward.ID {
		t.Fatalf("mirror symmetry_of = %v, want %q", got, forward.ID)
	}
	if got := forward.Property[link.PropertySymmetryOf]; got != mirror.ID {
		t.Fatalf("forward symmetry_of = %v, want %q", got, mirror.ID)
	}
	if mirror.IsPrimary || mirror.Unique || mirror.System {
		t.Fatalf("mirror flags = primary:%v unique:%v system:%v", mirror.IsPrimary, mirror.Unique, mirror.System)
	}
}

// TestDuplexMirrorNameAvoidsACollision covers the naming rule: the mirror is
// named after the source table and never collides with an existing field.
func TestDuplexMirrorNameAvoidsACollision(t *testing.T) {
	h, f := newDuplexFixture(t)
	h.addDuplexField(f.tenant, f.admin, f.sourceTable, "second", f.targetTable)
	names := make(map[string]int)
	for _, field := range h.fields(f.tenant, f.admin, f.targetTable) {
		names[field.Name]++
	}
	if names["orders"] != 1 || names["orders 2"] != 1 {
		t.Fatalf("mirror names = %v", names)
	}
}

// TestDeletingADuplexFieldRemovesTheMirrorAndItsEdges covers acceptance C: the
// mirror field and the stored edges of both sides go away in the same
// transaction.
func TestDeletingADuplexFieldRemovesTheMirrorAndItsEdges(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	h.seedEdge(f.sourceTable, f.targetTable, forward.ID, mirror.ID, f.targetA)
	if got := h.relationEdges(f.sourceTable); got != 1 {
		t.Fatalf("forward edges = %d, want 1", got)
	}
	if got := h.relationEdges(f.targetTable); got != 1 {
		t.Fatalf("mirror edges = %d, want 1", got)
	}

	if res := h.delete("/v1/tables/"+f.sourceTable+"/fields/"+forward.ID, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete field: %d %s", res.status, res.raw)
	}
	if got := h.relationEdges(f.sourceTable); got != 0 {
		t.Fatalf("forward edges after delete = %d, want 0", got)
	}
	if got := h.relationEdges(f.targetTable); got != 0 {
		t.Fatalf("mirror edges after delete = %d, want 0", got)
	}
	for _, field := range h.fields(f.tenant, f.admin, f.targetTable) {
		if field.ID == mirror.ID {
			t.Fatal("the mirror field must be deleted with the forward field")
		}
	}
}

// TestDeletingTheMirrorFieldRemovesTheForwardField covers the other direction:
// the two fields are peers, so deleting either one deletes both.
func TestDeletingTheMirrorFieldRemovesTheForwardField(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	if res := h.delete("/v1/tables/"+f.targetTable+"/fields/"+mirror.ID, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete mirror: %d %s", res.status, res.raw)
	}
	for _, field := range h.fields(f.tenant, f.admin, f.sourceTable) {
		if field.ID == forward.ID {
			t.Fatal("the forward field must be deleted with its mirror")
		}
	}
}

// TestRenamingADuplexFieldLeavesTheMirrorAlone covers acceptance C: a rename or
// a description edit is local to one side.
func TestRenamingADuplexFieldLeavesTheMirrorAlone(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	if res := h.patch("/v1/tables/"+f.sourceTable+"/fields/"+forward.ID, map[string]any{
		"name": "renamed", "description": "the forward side",
	}, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("rename: %d %s", res.status, res.raw)
	}
	forward = h.fieldNamed(f.tenant, f.admin, f.sourceTable, "renamed")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	if mirror.Name != "orders" {
		t.Fatalf("the mirror was renamed to %q", mirror.Name)
	}
	if mirror.Description != nil {
		t.Fatalf("the mirror description was mirrored: %v", *mirror.Description)
	}
	if got := mirror.Property[link.PropertySymmetryOf]; got != forward.ID {
		t.Fatalf("mirror symmetry_of = %v, want %q", got, forward.ID)
	}
}

// TestDuplexFieldDefinitionIsImmutable covers the definition seam: the target
// table and the mirror pointer of an existing bidirectional relation cannot be
// changed, because the stored edges and the peer field are bound to them.
func TestDuplexFieldDefinitionIsImmutable(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	otherTable := h.createTable(f.tenant, f.admin, f.appID, "suppliers")
	res := h.patch("/v1/tables/"+f.sourceTable+"/fields/"+forward.ID, map[string]any{
		"property": map[string]any{link.PropertyTargetTableID: otherTable},
	}, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("retarget = %d %s", res.status, res.raw)
	}
}
