package audit_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

func TestRecordCommitsWithCallerTransaction(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = h.svc.Record(ctx, tx, ports.AuditEvent{
		TenantID: "tenant-a", ActorID: "user-a", Action: "tenant.update", ResourceType: "tenant",
		ResourceID: "tenant-a", RequestID: "req-1",
		Before: map[string]any{"name": "Old"}, After: map[string]any{"name": "New", "status": "active"},
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	page, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 10, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("entries = %d, want 1", len(page.Items))
	}
	entry := page.Items[0]
	if entry.TenantID != "tenant-a" || entry.ActorID != "user-a" || entry.Action != "tenant.update" {
		t.Fatalf("entry = %+v", entry)
	}
	if entry.RequestID != "req-1" {
		t.Fatalf("request_id = %q, want req-1", entry.RequestID)
	}
	if !entry.At.Equal(h.clock.Now()) {
		t.Fatalf("at = %v, want %v", entry.At, h.clock.Now())
	}
	if got := decode(t, entry.Before); got["name"] != "Old" || len(got) != 1 {
		t.Fatalf("before = %#v", got)
	}
	if got := decode(t, entry.After); got["name"] != "New" || got["status"] != "active" || len(got) != 2 {
		t.Fatalf("after = %#v", got)
	}
}

func TestRecordRollsBackWithCallerTransaction(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := h.svc.Record(ctx, tx, ports.AuditEvent{
		TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1",
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if n := h.count("SELECT count(*) FROM audit_logs"); n != 0 {
		t.Fatalf("audit rows after rollback = %d, want 0", n)
	}
}

func TestRecordRejectsUnregisteredAction(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = h.svc.Record(ctx, tx, ports.AuditEvent{
		TenantID: "tenant-a", Action: "invented.action", ResourceType: "user", ResourceID: "u1",
	})
	if err == nil {
		t.Fatal("unregistered action must be rejected")
	}
	_ = tx.Rollback(ctx)
	if n := h.count("SELECT count(*) FROM audit_logs"); n != 0 {
		t.Fatalf("audit rows = %d, want 0", n)
	}
}

func TestAuditLogsAreAppendOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "g1", After: map[string]any{"name": "ops"}})

	if _, err := h.pool.Exec(ctx, "UPDATE audit_logs SET actor_id = 'forged'"); err == nil {
		t.Fatal("UPDATE audit_logs must fail")
	}
	if _, err := h.pool.Exec(ctx, "DELETE FROM audit_logs"); err == nil {
		t.Fatal("DELETE audit_logs must fail")
	}
	if _, err := h.pool.Exec(ctx, "TRUNCATE audit_logs"); err == nil {
		t.Fatal("TRUNCATE audit_logs must fail")
	}
	if n := h.count("SELECT count(*) FROM audit_logs"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}

func TestPurgeFunctionDeletesExpiredRowsOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	old := h.clock.Now().AddDate(0, 0, -200)
	fresh := h.clock.Now().AddDate(0, 0, -10)
	h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "old", At: old})
	h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "fresh", At: fresh})

	var deleted int
	cutoff := h.clock.Now().AddDate(0, 0, -180)
	if err := h.pool.QueryRow(ctx, "SELECT audit_purge_before($1, $2)", cutoff, 100).Scan(&deleted); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if n := h.count("SELECT count(*) FROM audit_logs"); n != 1 {
		t.Fatalf("remaining = %d, want 1", n)
	}
}

func TestCleanupDeletesExpiredRowsInBatches(t *testing.T) {
	h := newHarness(t)
	// seam: audit 变体实例：保留期与清理批量是构造期选项
	svc, err := audit.New(audit.Deps{Pool: h.pool, Clock: h.clock, Retention: audit.StaticRetention(180), PurgeBatch: 2})
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	h.svc = svc
	t.Cleanup(h.svc.Close)
	ctx := context.Background()
	old := h.clock.Now().AddDate(0, 0, -200)
	for i := 0; i < 5; i++ {
		h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "old", At: old})
	}
	h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "fresh", At: h.clock.Now().AddDate(0, 0, -10)})

	result, err := h.svc.CleanupAudit(ctx)
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if result.Deleted != 5 {
		t.Fatalf("deleted = %d, want 5", result.Deleted)
	}
	if result.Batches < 3 {
		t.Fatalf("batches = %d, want at least 3", result.Batches)
	}
	if result.RetentionDays != 180 {
		t.Fatalf("retention days = %d, want 180", result.RetentionDays)
	}
	if n := h.count("SELECT count(*) FROM audit_logs"); n != 1 {
		t.Fatalf("remaining = %d, want 1", n)
	}
}

func TestCleanupFailureEmitsAlert(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, "ALTER TABLE audit_logs RENAME TO audit_logs_hidden"); err != nil {
		t.Fatalf("hide audit table: %v", err)
	}
	if _, err := h.svc.CleanupAudit(ctx); err == nil {
		t.Fatal("cleanup must fail when the table is missing")
	}
	h.svc.FlushAlerts(ctx)
	if n := h.count("SELECT count(*) FROM alerts WHERE source = 'audit.cleanup_failed'"); n != 1 {
		t.Fatalf("cleanup alerts = %d, want 1", n)
	}
}

func TestRecordFailureEmitsAlertAndRollsBackBusinessWrite(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, "CREATE TABLE business_rows (id text PRIMARY KEY)"); err != nil {
		t.Fatalf("create business table: %v", err)
	}
	if _, err := h.pool.Exec(ctx, "ALTER TABLE audit_logs RENAME TO audit_logs_hidden"); err != nil {
		t.Fatalf("hide audit table: %v", err)
	}

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO business_rows (id) VALUES ('row-1')"); err != nil {
		t.Fatalf("business insert: %v", err)
	}
	recordErr := h.svc.Record(ctx, tx, ports.AuditEvent{
		TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1",
	})
	if recordErr == nil {
		t.Fatal("record must fail when the audit table is missing")
	}
	var recordErrAs interface{ Error() string }
	if !errors.As(recordErr, &recordErrAs) {
		t.Fatalf("record error should be an error, got %T", recordErr)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if n := h.count("SELECT count(*) FROM business_rows"); n != 0 {
		t.Fatalf("business rows = %d, want 0 after rollback", n)
	}
	h.svc.FlushAlerts(ctx)
	if n := h.count("SELECT count(*) FROM alerts WHERE source = 'audit.write_failed'"); n != 1 {
		t.Fatalf("audit write alerts = %d, want 1", n)
	}
}

func TestRecordRequiresTenantUnlessActionAllowsSystem(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = h.svc.Record(ctx, tx, ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "g1"})
	if err == nil || !strings.Contains(err.Error(), "tenant") {
		t.Fatalf("err = %v, want tenant requirement", err)
	}
	_ = tx.Rollback(ctx)
}

func TestSystemActionsAllowEmptyTenant(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := h.svc.Record(ctx, tx, ports.AuditEvent{
		ActorID: "platform-admin", Action: "auth.logout", ResourceType: "user", ResourceID: "platform-admin",
	}); err != nil {
		t.Fatalf("platform-level logout must be auditable: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	page, err := h.svc.ListAudit(ctx, audit.Filter{}, pagination.Form{Limit: 10, Offset: new(int)})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].TenantID != "" {
		t.Fatalf("items = %+v", page.Items)
	}
}

func TestAuditAtFallsBackToInjectedClock(t *testing.T) {
	h := newHarness(t)
	h.clock.Set(time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC))
	entry := h.record(ports.AuditEvent{Action: "group.create", ResourceType: "group", ResourceID: "g1"})
	if !entry.At.Equal(time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("at = %v", entry.At)
	}
}
