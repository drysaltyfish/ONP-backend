package collab_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/configsvc"
)

// TestResumeKeepsTheRetainedLog pins the retention split: the catch-up window is
// the operation log that is still retained plus collab.resume_max_ops, and
// collab.retention_hours no longer decides it. A log written long ago but never
// purged is still replayable.
func TestResumeKeepsTheRetainedLog(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 5)

	// Age the whole log past the legacy 168h retention window. Nothing purged it,
	// so the operations are still the authoritative catch-up source.
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE operations SET created_at = created_at - interval '10 years' WHERE table_id=$1", tableID); err != nil {
		t.Fatalf("age the operation log: %v", err)
	}

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": 0})
	ops := c.waitFor(collab.FrameOps, wait)
	if len(ops.list("ops")) != 5 {
		t.Fatalf("resumed %d ops, want 5: %v", len(ops.list("ops")), ops.body)
	}
}

// TestResumeStopsAtTheCleanupBoundary pins the other half: once the retention
// purge removed the oldest operations, a cursor below the first retained
// sequence needs a snapshot, and a cursor at the boundary still catches up.
func TestResumeStopsAtTheCleanupBoundary(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 5)

	// Simulate the daily purge: the first three operations are gone.
	if _, err := h.pool.Exec(context.Background(),
		"DELETE FROM operations WHERE table_id=$1 AND seq <= 3", tableID); err != nil {
		t.Fatalf("purge the oldest operations: %v", err)
	}

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": 0})
	required := c.waitFor(collab.FrameSnapshotRequired, wait)
	if required.number("oldest_seq") != 4 {
		t.Fatalf("oldest_seq = %d, want 4", required.number("oldest_seq"))
	}

	// The boundary cursor is inside the window: everything after it is retained.
	ahead := h.dial(tableID, token)
	ahead.hello(wait)
	ahead.send(map[string]any{"type": "resume", "since": 3})
	ops := ahead.waitFor(collab.FrameOps, wait)
	if got := len(ops.list("ops")); got != 2 {
		t.Fatalf("boundary resume returned %d ops, want 2: %v", got, ops.body)
	}
}

// TestResumeMaxOpsDefaultIsTenThousand pins the documented default of the
// catch-up window in both the registry and the channel fallback.
func TestResumeMaxOpsDefaultIsTenThousand(t *testing.T) {
	spec, ok := configsvc.DefaultRegistry().Spec(configsvc.KeyResumeMaxOps)
	if !ok {
		t.Fatalf("%s is not registered", configsvc.KeyResumeMaxOps)
	}
	if spec.Default != int64(10_000) {
		t.Fatalf("%s default = %v, want 10000", configsvc.KeyResumeMaxOps, spec.Default)
	}
	if collab.DefaultResumeMaxOps != 10_000 {
		t.Fatalf("collab.DefaultResumeMaxOps = %d, want 10000", collab.DefaultResumeMaxOps)
	}
}

// TestResumeWindowCountBoundary checks the count half of the window with an
// explicit cap: a cursor exactly at the boundary still catches up, one below it
// does not.
func TestResumeWindowCountBoundary(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 5)

	h.setLimits(collab.Limits{ResumeMaxOps: 2, SnapshotChunkRecords: 10})
	t.Cleanup(h.clearLimits)
	current := h.tableSeq(tableID)
	if current != 5 {
		t.Fatalf("table seq = %d, want 5", current)
	}

	atBoundary := h.dial(tableID, token)
	atBoundary.hello(wait)
	atBoundary.send(map[string]any{"type": "resume", "since": current - 2})
	ops := atBoundary.waitFor(collab.FrameOps, wait)
	if got := len(ops.list("ops")); got != 2 {
		t.Fatalf("boundary resume returned %d ops, want 2", got)
	}

	below := h.dial(tableID, token)
	below.hello(wait)
	below.send(map[string]any{"type": "resume", "since": current - 3})
	required := below.waitFor(collab.FrameSnapshotRequired, wait)
	if required.number("oldest_seq") != current-1 {
		t.Fatalf("oldest_seq = %d, want %d", required.number("oldest_seq"), current-1)
	}
}

// restStatus is a compile-time guard that the harness request helper is still
// the one the tests use.
var _ = http.MethodGet
