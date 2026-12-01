package app_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestRuntimeCloseOwnsAudit pins the second half of the refactor: Build created
// the audit consumer, so Runtime.Close must stop it and drain what it queued.
// The composition root no longer defers a separate Audit.Close.
func TestRuntimeCloseOwnsAudit(t *testing.T) {
	// The consumer is paused (KeepAuditIdle): the alert stays in the queue
	// until Close drains it, which makes the assertion deterministic.
	stack := testutil.NewStackWith(t, testutil.StackOptions{KeepAuditIdle: true})
	ctx := context.Background()

	stack.Runtime.Audit.Emit(ctx, ports.AlertEvent{
		Level: "error", Source: audit.SourceAuditWrite, Summary: "runtime close probe",
	})
	stack.Runtime.Close()

	assertAlertRows(t, stack, "runtime close probe", 1)

	// A closed audit service refuses new alerts instead of queueing them into
	// a consumer that no longer exists.
	before := stack.Runtime.Audit.DroppedAlerts()
	stack.Runtime.Audit.Emit(ctx, ports.AlertEvent{
		Level: "error", Source: audit.SourceAuditWrite, Summary: "after close",
	})
	if got := stack.Runtime.Audit.DroppedAlerts(); got != before+1 {
		t.Fatalf("DroppedAlerts after Close = %d, want %d (Close must stop the audit consumer)", got, before+1)
	}
}

func assertAlertRows(t *testing.T, stack *testutil.Stack, summary string, want int) {
	t.Helper()
	var got int
	if err := stack.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM alerts WHERE summary = $1`, summary).Scan(&got); err != nil {
		t.Fatalf("count alerts: %v", err)
	}
	if got != want {
		t.Fatalf("alerts %q = %d, want %d (Runtime.Close must drain the audit queue)", summary, got, want)
	}
}
