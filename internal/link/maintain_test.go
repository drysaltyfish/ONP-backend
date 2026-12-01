package link_test

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/records"
)

// edgeCount counts the live edges of one record field.
func (h *harness) edgeCount(tableID, recordID, fieldID string) int {
	h.t.Helper()
	return h.countRows("SELECT count(*) FROM record_links WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND deleted_at IS NULL",
		tableID, recordID, fieldID)
}

// TestDuplexWriteKeepsBothSidesInSync covers acceptance B for the forward side:
// one write stores the edges of both directions and the derived snapshot of both
// records in the same transaction.
func TestDuplexWriteKeepsBothSidesInSync(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA},
	})["id"].(string)

	if got := h.storedDuplex(source, forward.ID); !reflect.DeepEqual(got, []string{f.targetA}) {
		t.Fatalf("forward snapshot = %v", got)
	}
	if got := h.storedDuplex(f.targetA, mirror.ID); !reflect.DeepEqual(got, []string{source}) {
		t.Fatalf("mirror snapshot = %v, want [%s]", got, source)
	}
	if got := h.edgeCount(f.sourceTable, source, forward.ID); got != 1 {
		t.Fatalf("forward edges = %d, want 1", got)
	}
	if got := h.edgeCount(f.targetTable, f.targetA, mirror.ID); got != 1 {
		t.Fatalf("mirror edges = %d, want 1", got)
	}
}

// TestDuplexWriteOnTheMirrorSideReachesTheForwardSide covers acceptance B from
// the other direction: writing the reverse field of B makes the relation visible
// on A immediately.
func TestDuplexWriteOnTheMirrorSideReachesTheForwardSide(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{})["id"].(string)

	res := h.patch("/v1/tables/"+f.targetTable+"/records/"+f.targetA, map[string]any{
		"version": 1, "data": map[string]any{mirror.ID: []any{source}},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("patch mirror: %d %s", res.status, res.raw)
	}
	if got := h.storedDuplex(source, forward.ID); !reflect.DeepEqual(got, []string{f.targetA}) {
		t.Fatalf("forward snapshot = %v, want [%s]", got, f.targetA)
	}
	if got := h.storedDuplex(f.targetA, mirror.ID); !reflect.DeepEqual(got, []string{source}) {
		t.Fatalf("mirror snapshot = %v", got)
	}
	if got := h.edgeCount(f.sourceTable, source, forward.ID); got != 1 {
		t.Fatalf("forward edges = %d, want 1", got)
	}
	summaries := h.duplexSummaries(dataOf(h.getRecord(f.sourceTable, source, f.tenant, f.admin).body), forward.ID)
	if len(summaries) != 1 || summaries[0]["id"] != f.targetA {
		t.Fatalf("forward summaries = %v", summaries)
	}
}

// TestDuplexWritePrunesRemovedTargets covers the delete half of the write path:
// dropping a target removes both edges and the reverse snapshot.
func TestDuplexWritePrunesRemovedTargets(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	mirror := h.fieldNamed(f.tenant, f.admin, f.targetTable, "orders")
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA, f.targetB},
	})
	source, _ := created["id"].(string)
	version, _ := created["version"].(float64)

	res := h.patch("/v1/tables/"+f.sourceTable+"/records/"+source, map[string]any{
		"version": version, "data": map[string]any{forward.ID: []any{f.targetB}},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("patch: %d %s", res.status, res.raw)
	}
	if got := h.storedDuplex(source, forward.ID); !reflect.DeepEqual(got, []string{f.targetB}) {
		t.Fatalf("forward snapshot = %v", got)
	}
	if got := h.storedDuplex(f.targetA, mirror.ID); got != nil {
		t.Fatalf("removed target keeps a reverse snapshot: %v", got)
	}
	if got := h.edgeCount(f.targetTable, f.targetA, mirror.ID); got != 0 {
		t.Fatalf("removed target edges = %d, want 0", got)
	}
	if got := h.storedDuplex(f.targetB, mirror.ID); !reflect.DeepEqual(got, []string{source}) {
		t.Fatalf("kept target snapshot = %v", got)
	}
}

// TestDuplexCellWriteKeepsTheEdgesInSync covers the collaboration cell write,
// which is the third entry of the single write path.
func TestDuplexCellWriteKeepsTheEdgesInSync(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{})["id"].(string)
	result, err := h.Runtime.Records.ApplyCell(h.ctx(f.tenant, f.admin), records.ApplyCellRequest{
		TableID: f.sourceTable, RecordID: source, FieldID: forward.ID,
		BaseVersion: 1, Value: []any{f.targetA}, Mode: records.CellStrict,
	})
	if err != nil {
		t.Fatalf("apply cell: %v", err)
	}
	if result.Version != 2 {
		t.Fatalf("version = %d, want 2", result.Version)
	}
	if got := h.edgeCount(f.sourceTable, source, forward.ID); got != 1 {
		t.Fatalf("forward edges = %d, want 1", got)
	}
	if got := h.storedDuplex(source, forward.ID); !reflect.DeepEqual(got, []string{f.targetA}) {
		t.Fatalf("snapshot = %v", got)
	}
}

// TestLinkWriteMaintainsEdges covers the M1 single-value type on the same write
// path: the edge table is the source of truth for every relation, so a link
// write and its clear move the edge too.
func TestLinkWriteMaintainsEdges(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	record, _ := created["id"].(string)
	if got := h.edgeCount(f.sourceTable, record, f.linkField); got != 1 {
		t.Fatalf("edges = %d, want 1", got)
	}
	res := h.patch("/v1/tables/"+f.sourceTable+"/records/"+record, map[string]any{
		"version": 1, "data": map[string]any{f.linkField: nil},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("clear: %d %s", res.status, res.raw)
	}
	if got := h.edgeCount(f.sourceTable, record, f.linkField); got != 0 {
		t.Fatalf("edges after clear = %d, want 0", got)
	}
}

// TestDuplexTargetLifecycleKeepsTheEdge covers acceptance F: the edge survives a
// soft-deleted target (the summary says dangling) and the reference comes back
// when the target does.
func TestDuplexTargetLifecycleKeepsTheEdge(t *testing.T) {
	h, f := newDuplexFixture(t)
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA},
	})["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable+"/records/"+f.targetA, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target: %d %s", res.status, res.raw)
	}
	summaries := h.duplexSummaries(dataOf(h.getRecord(f.sourceTable, source, f.tenant, f.admin).body), forward.ID)
	if len(summaries) != 1 || !linkDangling(summaries[0]) || summaries[0]["label"] != nil {
		t.Fatalf("summary of a deleted target = %v", summaries)
	}
	if got := h.edgeCount(f.sourceTable, source, forward.ID); got != 1 {
		t.Fatalf("edges = %d, want the edge to survive", got)
	}

	if res := h.post("/v1/tables/"+f.targetTable+"/records/"+f.targetA+"/restore", nil, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("restore target: %d %s", res.status, res.raw)
	}
	summaries = h.duplexSummaries(dataOf(h.getRecord(f.sourceTable, source, f.tenant, f.admin).body), forward.ID)
	if len(summaries) != 1 || linkDangling(summaries[0]) || summaries[0]["label"] != "Acme" {
		t.Fatalf("summary of a restored target = %v", summaries)
	}
}

// TestDuplexWriteRejectsAnUnknownTargetID keeps the edge table consistent with
// the value check: a rejected write leaves no edge behind.
func TestDuplexFailedWriteLeavesNoEdge(t *testing.T) {
	h, f := newDuplexFixture(t)
	res := h.createRecord(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{"01ARZ3NDEKTSV4RRFFQ69G5FAV"},
	})
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown target = %d %s", res.status, res.raw)
	}
	if got := h.relationEdges(f.sourceTable); got != 0 {
		t.Fatalf("a rejected write left %d edges", got)
	}
}

var _ = context.Background
