package audit_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

func emit(t *testing.T, h *harness, ev ports.AlertEvent) {
	t.Helper()
	h.svc.Emit(context.Background(), ev)
}

func alertsOf(t *testing.T, h *harness, filter audit.AlertFilter) []audit.AlertEntry {
	t.Helper()
	page, err := h.svc.ListAlerts(context.Background(), filter, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		t.Fatalf("list alerts: %v", err)
	}
	return page.Items
}

func TestAlertAggregationMergesConcurrentEvents(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.svc.Emit(ctx, ports.AlertEvent{
				TenantID: "tenant-a", Level: "error", Source: audit.SourceDBWrite,
				Summary: "database write failed", Context: map[string]any{"table": "records"},
			})
		}()
	}
	wg.Wait()
	h.svc.FlushAlerts(ctx)

	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 1 {
		t.Fatalf("alerts = %d, want 1 aggregated row", len(items))
	}
	if items[0].Count != 20 {
		t.Fatalf("count = %d, want 20", items[0].Count)
	}
	if items[0].Level != "error" || items[0].Source != audit.SourceDBWrite {
		t.Fatalf("alert = %+v", items[0])
	}
	if items[0].Acknowledged {
		t.Fatal("new alert must not be acknowledged")
	}
}

func TestAlertWindowRolloverCreatesNewRow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	start := h.clock.Now()
	for i := 0; i < 3; i++ {
		emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "critical", Source: audit.SourceMigration, Summary: "migration failed"})
	}
	h.svc.FlushAlerts(ctx)

	h.clock.Set(start.Add(6 * time.Minute))
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "critical", Source: audit.SourceMigration, Summary: "migration failed"})
	h.svc.FlushAlerts(ctx)

	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 2 {
		t.Fatalf("alerts = %d, want 2 windows", len(items))
	}
	if items[0].LastSeenAt.Before(items[1].LastSeenAt) {
		t.Fatalf("alerts are not ordered by last_seen_at: %+v", items)
	}
}

func TestAlertFirstAndLastSeenSpanWindow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	start := h.clock.Now()
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceConfigNotify, Summary: "notify failed"})
	h.svc.FlushAlerts(ctx)
	h.clock.Set(start.Add(90 * time.Second))
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceConfigNotify, Summary: "notify failed"})
	h.svc.FlushAlerts(ctx)

	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 1 {
		t.Fatalf("alerts = %d, want 1", len(items))
	}
	if items[0].Count != 2 {
		t.Fatalf("count = %d, want 2", items[0].Count)
	}
	if !items[0].FirstSeenAt.Equal(start) || !items[0].LastSeenAt.Equal(start.Add(90*time.Second)) {
		t.Fatalf("first/last = %v/%v, want %v/%v", items[0].FirstSeenAt, items[0].LastSeenAt, start, start.Add(90*time.Second))
	}
}

func TestAlertLevelAndSourceAreNormalized(t *testing.T) {
	h := newHarness(t)
	h.svc.Emit(context.Background(), ports.AlertEvent{TenantID: "tenant-a", Level: "bogus", Source: "made.up", Summary: "custom"})
	h.svc.FlushAlerts(context.Background())
	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 1 {
		t.Fatalf("alerts = %d, want 1", len(items))
	}
	if items[0].Level != "error" {
		t.Fatalf("level = %q, want error", items[0].Level)
	}
	if items[0].Source != audit.SourceUnclassified {
		t.Fatalf("source = %q, want %q", items[0].Source, audit.SourceUnclassified)
	}
}

func TestKnownAlertSourcesCoversM1Sources(t *testing.T) {
	want := []string{
		audit.SourceUnclassified, audit.SourceInternal500, audit.SourceDBWrite,
		audit.SourceMigration, audit.SourceConfigNotify, audit.SourceAuthzCache,
		audit.SourceCollabQueue, audit.SourceAuditCleanup, audit.SourceAuditWrite,
	}
	known := map[string]bool{}
	for _, source := range audit.KnownAlertSources() {
		known[source] = true
	}
	for _, source := range want {
		if !known[source] {
			t.Fatalf("source %q is not registered", source)
		}
	}
}

func TestAlertAckIsIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "warning", Source: audit.SourceAuthzCache, Summary: "cache rebuild failed"})
	h.svc.FlushAlerts(ctx)
	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 1 {
		t.Fatalf("alerts = %d, want 1", len(items))
	}
	id := items[0].ID
	actor := audit.AckActor{UserID: "admin-1", TenantID: "tenant-a"}
	if err := h.svc.AckAlert(ctx, id, actor); err != nil {
		t.Fatalf("ack: %v", err)
	}
	firstAck := h.clock.Now()
	h.clock.Set(h.clock.Now().Add(time.Hour))
	if err := h.svc.AckAlert(ctx, id, audit.AckActor{UserID: "admin-2", TenantID: "tenant-a"}); err != nil {
		t.Fatalf("second ack: %v", err)
	}

	acked := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})[0]
	if !acked.Acknowledged {
		t.Fatal("alert should be acknowledged")
	}
	if acked.AcknowledgedBy != "admin-1" {
		t.Fatalf("acknowledged_by = %q, want admin-1", acked.AcknowledgedBy)
	}
	if acked.AcknowledgedAt == nil || !acked.AcknowledgedAt.Equal(firstAck) {
		t.Fatalf("acknowledged_at = %v, want %v", acked.AcknowledgedAt, firstAck)
	}
}

func TestAckAlertRejectsOtherTenantAndMissing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceAuditWrite, Summary: "audit failed"})
	h.svc.FlushAlerts(ctx)
	id := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})[0].ID

	err := h.svc.AckAlert(ctx, id, audit.AckActor{UserID: "admin-b", TenantID: "tenant-b"})
	if err == nil {
		t.Fatal("cross-tenant ack must fail")
	}
	typed, ok := errs.As(err)
	if !ok || typed.Code != "resource.not_found" {
		t.Fatalf("err = %v, want resource.not_found", err)
	}

	err = h.svc.AckAlert(ctx, "missing", audit.AckActor{UserID: "admin-1", Platform: true})
	if typed, ok := errs.As(err); !ok || typed.Code != "resource.not_found" {
		t.Fatalf("missing ack err = %v", err)
	}
}

func TestAlertListFilters(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "warning", Source: audit.SourceCollabQueue, Summary: "overflow"})
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceDBWrite, Summary: "db"})
	emit(t, h, ports.AlertEvent{TenantID: "tenant-b", Level: "error", Source: audit.SourceDBWrite, Summary: "db"})
	h.svc.FlushAlerts(ctx)

	if got := len(alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})); got != 2 {
		t.Fatalf("tenant-a alerts = %d, want 2", got)
	}
	if got := len(alertsOf(t, h, audit.AlertFilter{Level: "warning"})); got != 1 {
		t.Fatalf("warning alerts = %d, want 1", got)
	}
	if got := len(alertsOf(t, h, audit.AlertFilter{Source: audit.SourceDBWrite})); got != 2 {
		t.Fatalf("db alerts = %d, want 2", got)
	}
	failed := false
	if got := len(alertsOf(t, h, audit.AlertFilter{Acknowledged: &failed})); got != 3 {
		t.Fatalf("unacknowledged alerts = %d, want 3", got)
	}
}

func TestAlertQueueFullDropsWithoutBlocking(t *testing.T) {
	h := newHarness(t)
	// seam: audit 变体实例：告警队列容量是构造期选项（app.Build 不暴露）
	svc, err := audit.New(audit.Deps{Pool: h.pool, Clock: h.clock, AlertQueueSize: 1,
		Log: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))})
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	t.Cleanup(svc.Close)
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 1000; i++ {
		svc.Emit(ctx, ports.AlertEvent{Level: "error", Source: audit.SourceDBWrite, Summary: "storm"})
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Emit blocked for %v; the queue must never block the caller", elapsed)
	}
	if svc.DroppedAlerts() == 0 {
		t.Fatal("a full queue must count dropped alerts")
	}
	svc.FlushAlerts(ctx)
	if got := len(alertsOf(t, h, audit.AlertFilter{Source: audit.SourceDBWrite})); got != 1 {
		t.Fatalf("alerts = %d, want the single queued event", got)
	}
}

func TestAlertQueueDrainOnClose(t *testing.T) {
	h := newHarness(t)
	// seam: audit 变体实例：关闭时排空队列需要独立实例
	svc, err := audit.New(audit.Deps{Pool: h.pool, Clock: h.clock})
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceAuditCleanup, Summary: "cleanup failed"})
	cancel()
	svc.Close()
	page, err := h.svc.ListAlerts(context.Background(), audit.AlertFilter{TenantID: "tenant-a"}, pagination.Form{Limit: 10, Keyset: true})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("alerts = %d, want 1 flushed on shutdown", len(page.Items))
	}
}

func TestAlertContextIsStoredAsJSON(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	emit(t, h, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceInternal500,
		Summary: "panic recovered", Context: map[string]any{"route": "/v1/users", "status": 500}})
	h.svc.FlushAlerts(ctx)
	items := alertsOf(t, h, audit.AlertFilter{TenantID: "tenant-a"})
	if len(items) != 1 {
		t.Fatalf("alerts = %d, want 1", len(items))
	}
	got := decode(t, items[0].Context)
	if got["route"] != "/v1/users" || got["status"] != float64(500) {
		t.Fatalf("context = %#v", got)
	}
}

func TestClosedServiceDropsAlerts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	// seam: audit 变体实例：关闭后事件的丢弃语义需要独立实例
	svc, err := audit.New(audit.Deps{Pool: h.pool, Clock: h.clock})
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	svc.Close()
	svc.Emit(ctx, ports.AlertEvent{Level: "error", Source: audit.SourceDBWrite, Summary: "after close"})
	if svc.DroppedAlerts() != 1 {
		t.Fatalf("dropped = %d, want 1", svc.DroppedAlerts())
	}
	svc.FlushAlerts(ctx)
	if got := len(alertsOf(t, h, audit.AlertFilter{Source: audit.SourceDBWrite})); got != 0 {
		t.Fatalf("alerts = %d, want 0 after close", got)
	}
}

func TestErrorsAreTyped(t *testing.T) {
	// Guard against accidental plain-error 500s for client mistakes.
	if _, ok := errs.As(errs.Invalid("invalid cursor")); !ok {
		t.Fatal("errs.Invalid must stay typed")
	}
	if !errors.Is(context.Canceled, context.Canceled) {
		t.Fatal("sanity")
	}
}
