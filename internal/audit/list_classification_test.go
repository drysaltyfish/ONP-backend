package audit_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// The audit and alert lists are admin surfaces: a database failure must come
// back through the single classification entry (db.One for the count, db.Collect
// for the scan), not as a raw driver error the caller has to interpret.
func TestListFailuresGoThroughTheClassificationEntry(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	offset := 0

	_, err := h.svc.ListAudit(ctx, audit.Filter{}, pagination.Form{Limit: 10, Offset: &offset})
	assertClassified(t, "audit", err)

	_, err = h.svc.ListAlerts(ctx, audit.AlertFilter{}, pagination.Form{Limit: 10, Offset: &offset})
	assertClassified(t, "alerts", err)
}

func assertClassified(t *testing.T, list string, err error) {
	t.Helper()
	typed, ok := errs.As(err)
	if !ok {
		t.Fatalf("%s list error is not classified: %v", list, err)
	}
	if typed.Code != "internal.error" {
		t.Fatalf("%s list error = %d %s, want internal.error", list, typed.Status, typed.Code)
	}
}
