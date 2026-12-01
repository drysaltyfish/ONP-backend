package records_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// TestHistoryHidesExpiredOperations pins the retention window: an operation
// older than history.retention_days is not returned by the history endpoints
// even before the daily cleanup deletes it, and the window reports the earliest
// point that can still be restored.
func TestHistoryHidesExpiredOperations(t *testing.T) {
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

	// Age the first operation past the default window; the second stays recent.
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, "UPDATE operations SET created_at = created_at - interval '200 days' "+
		"WHERE table_id=$1 AND seq = (SELECT min(seq) FROM operations WHERE table_id=$1)", tableID); err != nil {
		t.Fatalf("age the first operation: %v", err)
	}

	history := h.get("/v1/records/"+id+"/history", tenant, owner)
	if history.status != http.StatusOK {
		t.Fatalf("history status = %d body %s", history.status, history.raw)
	}
	if got := len(history.list("items")); got != 1 {
		t.Fatalf("history items = %d, want the one retained operation: %s", got, history.raw)
	}
	if entry, _ := history.list("items")[0].(map[string]any); entry["after"] != "b" {
		t.Fatalf("retained entry = %v, want the recent write: %s", entry["after"], history.raw)
	}

	// A from older than the window is clamped, not rejected.
	clamped := h.get("/v1/records/"+id+"/history?from="+
		h.clock.Now().AddDate(0, 0, -400).Format(time.RFC3339), tenant, owner)
	if clamped.status != http.StatusOK {
		t.Fatalf("clamped history status = %d body %s", clamped.status, clamped.raw)
	}
	if got := len(clamped.list("items")); got != 1 {
		t.Fatalf("clamped history items = %d, want 1: %s", got, clamped.raw)
	}
	table := h.get("/v1/tables/"+tableID+"/history", tenant, owner)
	if got := table.number("total"); got != 1 {
		t.Fatalf("table history total = %d, want 1: %s", got, table.raw)
	}

	// The window answers the earliest restorable point, and a restore target
	// before it is the 422 the restore endpoint will return.
	requestCtx := h.ctx(tenant, owner)
	window, err := h.records.HistoryWindow(requestCtx, tableID)
	if err != nil {
		t.Fatalf("history window: %v", err)
	}
	if window.RetentionDays != 180 {
		t.Fatalf("retention days = %d, want 180", window.RetentionDays)
	}
	if window.EarliestSeq != 2 {
		t.Fatalf("earliest restorable seq = %d, want 2", window.EarliestSeq)
	}
	if !window.EarliestAt.Equal(h.clock.Now()) {
		t.Fatalf("earliest restorable at = %s, want %s", window.EarliestAt, h.clock.Now())
	}

	if _, err := h.records.RestorableAt(requestCtx, tableID, h.clock.Now().AddDate(0, 0, -200)); err == nil {
		t.Fatal("restoring before the window must fail")
	} else {
		typed, ok := errs.As(err)
		if !ok || typed.Code != "validation.history_unavailable" || typed.Status != http.StatusUnprocessableEntity {
			t.Fatalf("restore error = %v, want 422 validation.history_unavailable", err)
		}
		if typed.Details["earliest_restorable_seq"] != window.EarliestSeq {
			t.Fatalf("details.earliest_restorable_seq = %v, want %d", typed.Details["earliest_restorable_seq"], window.EarliestSeq)
		}
		if typed.Details["retention_days"] != 180 {
			t.Fatalf("details.retention_days = %v, want 180", typed.Details["retention_days"])
		}
	}
	if _, err := h.records.RestorableAt(requestCtx, tableID, h.clock.Now()); err != nil {
		t.Fatalf("restoring inside the window: %v", err)
	}

	// The key is registered with the documented default.
	spec, ok := configsvc.DefaultRegistry().Spec(configsvc.KeyHistoryRetentionDays)
	if !ok || spec.Default != int64(180) {
		t.Fatalf("history.retention_days spec = %+v, ok = %v; want default 180", spec, ok)
	}
}
