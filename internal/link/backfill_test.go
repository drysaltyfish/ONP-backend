package link_test

import (
	"context"
	"testing"
)

// backfill runs the idempotent backfill of the migration. It is a plain SQL
// function so the same statement serves the migration, the reentrancy case and
// an operator re-running it after a restore.
func (h *harness) backfill() int64 {
	h.t.Helper()
	var inserted int64
	if err := h.Pool.QueryRow(context.Background(), "SELECT link_backfill_record_links()").Scan(&inserted); err != nil {
		h.t.Fatalf("backfill record_links: %v", err)
	}
	return inserted
}

// relationEdges counts the active edges of one table.
func (h *harness) relationEdges(tableID string) int {
	h.t.Helper()
	return h.countRows("SELECT count(*) FROM record_links WHERE table_id=$1 AND deleted_at IS NULL", tableID)
}

// TestBackfillTurnsStoredLinkValuesIntoEdges covers the migration: every M1
// single-value link cell becomes one edge of the target table, and the cells
// themselves are not rewritten.
func TestBackfillTurnsStoredLinkValuesIntoEdges(t *testing.T) {
	h, f := newLinkFixture(t)
	// The stored link value is written straight into jsonb, exactly like an M1
	// database that predates the edge table.
	h.seedLinkedRecords(f, 2)
	if got := h.relationEdges(f.sourceTable); got != 0 {
		t.Fatalf("the fixture must start without edges, got %d", got)
	}

	if inserted := h.backfill(); inserted != 2 {
		t.Fatalf("backfill inserted %d edges, want 2", inserted)
	}
	if got := h.relationEdges(f.sourceTable); got != 2 {
		t.Fatalf("edge count = %d, want 2", got)
	}
	rows, err := h.Pool.Query(context.Background(),
		"SELECT field_id, target_table_id, target_record_id FROM record_links WHERE table_id=$1 ORDER BY record_id", f.sourceTable)
	if err != nil {
		h.t.Fatalf("read edges: %v", err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var field, targetTable, targetRecord string
		if err := rows.Scan(&field, &targetTable, &targetRecord); err != nil {
			h.t.Fatalf("scan edge: %v", err)
		}
		if field != f.linkField || targetTable != f.targetTable || targetRecord != f.targetRecord {
			h.t.Fatalf("edge = (%s, %s, %s)", field, targetTable, targetRecord)
		}
		seen++
	}
	if seen != 2 {
		t.Fatalf("read %d edges, want 2", seen)
	}
	// The derived snapshot is untouched by the backfill.
	res := h.get("/v1/tables/"+f.sourceTable+"/records?limit=10", f.tenant, f.admin)
	if res.status != 200 || len(res.items()) != 2 {
		t.Fatalf("list after backfill: %d %s", res.status, res.raw)
	}
	for index := 0; index < 2; index++ {
		if summary, ok := linkValue(dataOf(res.item(index)), f.linkField); !ok || summary["id"] != f.targetRecord {
			t.Fatalf("stored value changed: %v", res.item(index))
		}
	}
}

// TestBackfillIsReentrant covers the "run it twice" requirement: the second run
// inserts nothing and neither the edge count nor a stored value moves.
func TestBackfillIsReentrant(t *testing.T) {
	h, f := newLinkFixture(t)
	h.seedLinkedRecords(f, 3)
	if inserted := h.backfill(); inserted != 3 {
		t.Fatalf("first backfill inserted %d edges, want 3", inserted)
	}
	edges := h.relationEdges(f.sourceTable)
	snapshot := h.snapshotRelationData(f.sourceTable)

	if inserted := h.backfill(); inserted != 0 {
		t.Fatalf("second backfill inserted %d edges, want 0", inserted)
	}
	if got := h.relationEdges(f.sourceTable); got != edges || got != 3 {
		t.Fatalf("edge count moved to %d, want %d", got, edges)
	}
	if got := h.snapshotRelationData(f.sourceTable); got != snapshot {
		t.Fatalf("stored values moved:\n first: %s\nsecond: %s", snapshot, got)
	}
}

// snapshotRelationData renders the stored data of one table in a stable order,
// so a test can prove a re-run changed nothing.
func (h *harness) snapshotRelationData(tableID string) string {
	h.t.Helper()
	var rendered string
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT COALESCE(string_agg(id || '=' || data::text, '|' ORDER BY id), '') FROM records WHERE table_id=$1",
		tableID).Scan(&rendered); err != nil {
		h.t.Fatalf("snapshot data: %v", err)
	}
	return rendered
}
