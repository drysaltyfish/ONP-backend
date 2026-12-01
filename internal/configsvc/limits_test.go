package configsvc_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

type fakeUsage struct{ usage configsvc.Usage }

func (f fakeUsage) Usage(context.Context, string) (configsvc.Usage, error) { return f.usage, nil }

func TestLimitChecksMapStatusCodes(t *testing.T) {
	h := newHarness(t)
	limits := h.svc.Limits()

	// Resource-shaped limits are conflicts (409).
	resourceCases := []struct {
		kind configsvc.LimitKind
		code string
	}{
		{configsvc.KindApps, "limit.app_count_exceeded"},
		{configsvc.KindTables, "limit.table_count_exceeded"},
		{configsvc.KindFields, "limit.field_count_exceeded"},
		{configsvc.KindRecords, "limit.record_count_exceeded"},
		{configsvc.KindViews, "limit.view_count_exceeded"},
	}
	for _, c := range resourceCases {
		limit := limits.Limit(h.tenant, c.kind.Key)
		if err := limits.CheckAdd(h.tenant, c.kind, limit-1, 1); err != nil {
			t.Fatalf("%s at limit: %v", c.code, err)
		}
		err := limits.CheckAdd(h.tenant, c.kind, limit, 1)
		e, ok := errs.As(err)
		if !ok || e.Status != 409 || e.Code != c.code {
			t.Fatalf("%s = %v", c.code, err)
		}
		if e.Details["current"] != limit+1 || e.Details["limit"] != limit {
			t.Fatalf("%s details = %#v", c.code, e.Details)
		}
	}

	// Request-shaped limits are validation failures (422).
	shapeCases := []struct {
		kind configsvc.LimitKind
		code string
	}{
		{configsvc.KindBatch, "limit.batch_size_exceeded"},
		{configsvc.KindPage, "limit.page_size_exceeded"},
		{configsvc.KindMessageBytes, "limit.message_bytes_exceeded"},
	}
	for _, c := range shapeCases {
		limit := limits.Limit(h.tenant, c.kind.Key)
		err := limits.Check(h.tenant, c.kind, limit+1)
		e, ok := errs.As(err)
		if !ok || e.Status != 422 || e.Code != c.code {
			t.Fatalf("%s = %v", c.code, err)
		}
		if e.Details["current"] != limit+1 || e.Details["limit"] != limit {
			t.Fatalf("%s details = %#v", c.code, e.Details)
		}
	}
}

func TestLimitChangesApplyImmediately(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	limits := h.svc.Limits()

	if err := limits.CheckAdd(h.tenant, configsvc.KindTables, 40, 5); err != nil {
		t.Fatalf("default table limit: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyTableCount: 10})); err != nil {
		t.Fatalf("lower table limit: %v", err)
	}
	if err := limits.CheckAdd(h.tenant, configsvc.KindTables, 40, 5); err == nil {
		t.Fatal("new limit was not applied to the next check")
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, []configsvc.Item{{Key: configsvc.KeyTableCount, Value: []byte("null")}}); err != nil {
		t.Fatalf("clear limit override: %v", err)
	}
	if err := limits.CheckAdd(h.tenant, configsvc.KindTables, 40, 5); err != nil {
		t.Fatalf("limit not restored: %v", err)
	}
}

func TestConnectionLimitIsRateLimited(t *testing.T) {
	h := newHarness(t)
	limits := h.svc.Limits()

	limit := limits.Connections(h.tenant)
	if limit != 500 {
		t.Fatalf("connection limit = %d, want 500", limit)
	}
	if err := limits.CheckConnections(h.tenant, int64(limit-1)); err != nil {
		t.Fatalf("connection below limit: %v", err)
	}
	err := limits.CheckConnections(h.tenant, int64(limit))
	e, ok := errs.As(err)
	if !ok || e.Status != 429 || e.Code != "limit.rate_exceeded" {
		t.Fatalf("connection limit error = %v", err)
	}
	if e.Details["current"] != int64(limit) || e.Details["limit"] != int64(limit) {
		t.Fatalf("details = %#v", e.Details)
	}
}

// limit.page_size can only lower the protocol maximum.
func TestPageLimitProviderCapsProtocolMaximum(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	limits := h.svc.Limits()

	if got := limits.PageLimit(h.tenant); got != pagination.ProtocolMax {
		t.Fatalf("page limit = %d, want %d", got, pagination.ProtocolMax)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyPageSize: 25})); err != nil {
		t.Fatalf("lower page size: %v", err)
	}
	if got := limits.PageLimit(h.tenant); got != 25 {
		t.Fatalf("page limit = %d, want 25", got)
	}
	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyPageSize: 5000})); err == nil {
		t.Fatal("page size above the protocol maximum accepted")
	}
}

func TestUsageProviderIsInjected(t *testing.T) {
	pool := testDatabase(t)
	tenant := createTenantRow(t, pool, "acme")
	fake := fakeUsage{usage: configsvc.Usage{Apps: 3, Tables: 7, Records: 42, CollabConnections: 2}}
	// seam: configsvc 变体实例：注入 Usage provider
	svc := configsvc.New(configsvc.Deps{Pool: pool, Log: testLogger(), Usage: fake})
	got, err := svc.Limits().Usage(context.Background(), tenant)
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if got != fake.usage {
		t.Fatalf("usage = %#v, want %#v", got, fake.usage)
	}
	// seam: configsvc 变体实例：不注入 Usage provider 的对照
	plain := configsvc.New(configsvc.Deps{Pool: pool, Log: testLogger()})
	if got, err := plain.Limits().Usage(context.Background(), tenant); err != nil || got != (configsvc.Usage{}) {
		t.Fatalf("nil provider usage = %#v, %v", got, err)
	}
}

func TestLimitsReadNoDatabaseAfterWarmup(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.SetGlobal(context.Background(), platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 111})); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = h.svc.Snapshot(h.tenant) // warm
	// Prove the hot path stays cache-only by hiding the storage: a read would
	// find no row and degrade to the built-in default instead of 111.
	if _, err := h.pool.Exec(context.Background(), "ALTER TABLE configs RENAME TO configs_hidden"); err != nil {
		t.Fatalf("hide config storage: %v", err)
	}
	for i := 0; i < 1000; i++ {
		if got := h.svc.Limits().Limit(h.tenant, configsvc.KeyAppCount); got != 111 {
			t.Fatalf("limit after storage loss = %d, want 111", got)
		}
	}
}
