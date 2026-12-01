package link_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/testutil"
)

// corrupt replaces one stored cell with a wrong derived value.
func (h *harness) corrupt(tableID, recordID, fieldID, value string) {
	h.t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"UPDATE records SET data = jsonb_set(data, ARRAY[$1], $2::jsonb, true) WHERE table_id=$3 AND id=$4",
		fieldID, value, tableID, recordID); err != nil {
		h.t.Fatalf("corrupt %s/%s: %v", recordID, fieldID, err)
	}
}

// TestRepairRestoresACorruptedSnapshot covers acceptance E: the daily task
// compares the edge table with the derived snapshot, repairs the difference and
// records an alert with the number of fixed cells. A second run finds nothing.
func TestRepairRestoresACorruptedSnapshot(t *testing.T) {
	// The alert assertion owns the alert queue, so the run is deterministic.
	h, f := newDuplexFixtureOn(t, newHarnessWith(t, testutil.StackOptions{KeepAuditIdle: true}))
	forward := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	source, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA},
	})["id"].(string)
	h.corrupt(f.sourceTable, source, forward.ID, "[]")
	if got := h.storedDuplex(source, forward.ID); len(got) != 0 {
		t.Fatalf("the fixture must start corrupted, got %v", got)
	}

	stats, err := h.Runtime.Link.Run(context.Background())
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if stats.Repaired != 1 {
		t.Fatalf("repaired = %d, want 1 (%+v)", stats.Repaired, stats)
	}
	if got := h.storedDuplex(source, forward.ID); !reflect.DeepEqual(got, []string{f.targetA}) {
		t.Fatalf("repaired snapshot = %v, want [%s]", got, f.targetA)
	}
	h.Runtime.Audit.FlushAlerts(context.Background())
	if got := h.countRows("SELECT count(*) FROM alerts WHERE source=$1", "link.repair"); got != 1 {
		t.Fatalf("repair alerts = %d, want 1", got)
	}

	again, err := h.Runtime.Link.Run(context.Background())
	if err != nil {
		t.Fatalf("second repair: %v", err)
	}
	if again.Repaired != 0 {
		t.Fatalf("a consistent table repaired %d cells", again.Repaired)
	}
}

// TestRepairRestoresASingleValueSnapshot covers the M1 link type on the same
// task: the scalar cell is derived from its edge too.
func TestRepairRestoresASingleValueSnapshot(t *testing.T) {
	h, f := newLinkFixture(t)
	record, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})["id"].(string)
	if _, err := h.Pool.Exec(context.Background(),
		"UPDATE records SET data = data - $1 WHERE table_id=$2 AND id=$3", f.linkField, f.sourceTable, record); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := h.Runtime.Link.Run(context.Background()); err != nil {
		t.Fatalf("repair: %v", err)
	}
	if got := h.recordData(record)[f.linkField]; got != f.targetRecord {
		t.Fatalf("repaired value = %v, want %q", got, f.targetRecord)
	}
}
