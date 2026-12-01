package audit_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

func seedAudit(t *testing.T, h *harness) {
	t.Helper()
	base := h.clock.Now()
	h.record(ports.AuditEvent{
		TenantID: "tenant-a", ActorID: "u1", Action: "tenant.update", ResourceType: "tenant",
		ResourceID: "tenant-a", At: base.Add(-2 * time.Hour),
	})
	h.record(ports.AuditEvent{
		TenantID: "tenant-a", ActorID: "u2", Action: "group.create", ResourceType: "group",
		ResourceID: "g1", At: base.Add(-90 * time.Minute),
	})
	h.record(ports.AuditEvent{
		TenantID: "tenant-a", ActorID: "u1", Action: "group.create", ResourceType: "group",
		ResourceID: "g2", At: base.Add(-30 * time.Minute),
	})
	h.record(ports.AuditEvent{
		TenantID: "tenant-b", ActorID: "u1", Action: "tenant.update", ResourceType: "tenant",
		ResourceID: "tenant-b", At: base.Add(-time.Hour),
	})
	h.record(ports.AuditEvent{
		TenantID: "tenant-a", ActorID: "u3", Action: "user.update", ResourceType: "user",
		ResourceID: "u3", At: base.AddDate(0, 0, -40),
	})
}

func TestListAuditFiltersCombine(t *testing.T) {
	h := newHarness(t)
	seedAudit(t, h)
	ctx := context.Background()

	offset := 0
	page, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 100, Offset: &offset})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 4 || page.Total == nil || *page.Total != 4 {
		t.Fatalf("tenant-a items=%d total=%v, want 4", len(page.Items), page.Total)
	}

	page, err = h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a", ActorID: "u1"}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("actor filter items = %d, want 2", len(page.Items))
	}

	page, err = h.svc.ListAudit(ctx, audit.Filter{ResourceType: "group", Action: "group.create"}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("resource+action items = %d, want 2", len(page.Items))
	}

	from := h.clock.Now().Add(-2 * time.Hour)
	to := h.clock.Now().Add(-time.Hour)
	page, err = h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a", From: from, To: to}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("time range items = %d, want 2", len(page.Items))
	}
	for _, item := range page.Items {
		if item.At.Before(from) || item.At.After(to) {
			t.Fatalf("entry at %v is outside [%v, %v]", item.At, from, to)
		}
	}
}

func TestListAuditTenantIsolation(t *testing.T) {
	h := newHarness(t)
	seedAudit(t, h)
	ctx := context.Background()
	page, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, item := range page.Items {
		if item.TenantID != "tenant-a" {
			t.Fatalf("tenant-a query leaked %q", item.TenantID)
		}
	}
	all, err := h.svc.ListAudit(ctx, audit.Filter{}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all.Items) != 5 {
		t.Fatalf("platform query items = %d, want 5", len(all.Items))
	}
}

func TestListAuditOffsetPagination(t *testing.T) {
	h := newHarness(t)
	seedAudit(t, h)
	ctx := context.Background()
	offset := 0
	page, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 2, Offset: &offset})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 2 || page.Total == nil || *page.Total != 4 {
		t.Fatalf("items=%d total=%v", len(page.Items), page.Total)
	}
	offset = 3
	page, err = h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 2, Offset: &offset})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 1 || *page.Total != 4 {
		t.Fatalf("items=%d total=%v, want 1 of 4", len(page.Items), page.Total)
	}
}

func TestListAuditCursorPagination(t *testing.T) {
	h := newHarness(t)
	seedAudit(t, h)
	ctx := context.Background()
	filter := audit.Filter{TenantID: "tenant-a"}
	first, err := h.svc.ListAudit(ctx, filter, pagination.Form{Limit: 2, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(first.Items) != 2 || first.NextCursor == "" || first.Total != nil {
		t.Fatalf("first page = %+v", first)
	}
	second, err := h.svc.ListAudit(ctx, filter, pagination.Form{Limit: 2, Cursor: first.NextCursor, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(second.Items) != 2 {
		t.Fatalf("second page items = %d, want 2", len(second.Items))
	}
	seen := map[string]bool{}
	for _, item := range append(first.Items, second.Items...) {
		if seen[item.ID] {
			t.Fatalf("duplicate item %s across cursor pages", item.ID)
		}
		seen[item.ID] = true
	}
	if second.NextCursor != "" {
		t.Fatalf("4 rows with limit 2 must exhaust after two pages, got cursor %q", second.NextCursor)
	}
	// An empty cursor restarts at the first keyset page.
	firstAgain, err := h.svc.ListAudit(ctx, filter, pagination.Form{Limit: 2, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(firstAgain.Items) != 2 || firstAgain.Items[0].ID != first.Items[0].ID {
		t.Fatalf("restart page = %+v", firstAgain.Items)
	}
}

func TestListAuditRejectsTamperedCursor(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	_, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: "tenant-a"}, pagination.Form{Limit: 2, Cursor: "not-a-cursor", Keyset: true})
	if err == nil {
		t.Fatal("tampered cursor must be rejected")
	}
	typed, ok := errs.As(err)
	if !ok || typed.Code != "validation.invalid" || typed.Status != 422 {
		t.Fatalf("err = %v, want 422 validation.invalid", err)
	}
}
