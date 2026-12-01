package configsvc_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// storedTenantValue reads one tenant override straight from the configuration
// row, bypassing the resolved snapshot.
func (h *harness) storedTenantValue(key string) int64 {
	h.t.Helper()
	var raw []byte
	err := h.pool.QueryRow(context.Background(),
		"SELECT value FROM configs WHERE scope = 'tenant' AND tenant_id = $1 AND key = $2",
		h.tenant, key).Scan(&raw)
	if err != nil {
		h.t.Fatalf("load stored tenant value %s: %v", key, err)
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		h.t.Fatalf("decode stored tenant value %s: %v", key, err)
	}
	return value
}

// A tenant override may only lower a limit: a value above the effective
// global value is rejected at write time with the global value in
// details.global (FEATURES §5.4 / F-PLT-004, spec D9).
func TestTenantLimitCannotExceedGlobalCeiling(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 200})); err != nil {
		t.Fatalf("lower global batch size: %v", err)
	}
	_, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 800}))
	e, ok := errs.As(err)
	if !ok || e.Status != http.StatusUnprocessableEntity || e.Code != "validation.invalid" {
		t.Fatalf("tenant value above the global ceiling = %v, want 422 validation.invalid", err)
	}
	fields, _ := e.Details["fields"].([]map[string]any)
	if len(fields) != 1 || fields[0]["field"] != configsvc.KeyBatchSize {
		t.Fatalf("field diagnostics = %#v", e.Details)
	}
	ceilings, _ := e.Details["global"].(map[string]any)
	if ceilings[configsvc.KeyBatchSize] != int64(200) {
		t.Fatalf("details.global = %#v, want %s=200", e.Details["global"], configsvc.KeyBatchSize)
	}
	// A rejected write leaves the tenant on the global value.
	if got := h.svc.Snapshot(h.tenant).Int(configsvc.KeyBatchSize); got != 200 {
		t.Fatalf("tenant limit after rejected write = %d, want 200", got)
	}
}

// Equality with the global value stays legal, and a lower value still wins.
func TestTenantLimitAtOrBelowGlobalCeilingIsAccepted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 200})); err != nil {
		t.Fatalf("lower global batch size: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 200})); err != nil {
		t.Fatalf("tenant value equal to the global ceiling: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 40})); err != nil {
		t.Fatalf("tenant value below the global ceiling: %v", err)
	}
	if got := h.svc.Snapshot(h.tenant).Int(configsvc.KeyBatchSize); got != 40 {
		t.Fatalf("tenant limit = %d, want 40", got)
	}
	// The default of a capped key is itself the ceiling.
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyTableCount: 1_000})); err == nil {
		t.Fatal("tenant table count above the unmodified global default accepted")
	}
}

// The ceiling is read at write time, in either order: a tenant value that was
// legal is rejected as soon as the platform lowers the global value, and the
// GET limits view keeps reporting the effective value.
func TestTenantLimitCeilingTracksGlobalLowering(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 800})); err != nil {
		t.Fatalf("raise global batch size: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 700})); err != nil {
		t.Fatalf("tenant value legal at the old global value: %v", err)
	}
	res := c.do(http.MethodGet, "/v1/admin/limits", nil, adminHeaders(h.tenant))
	if res.body[configsvc.KeyBatchSize] != float64(700) {
		t.Fatalf("tenant limits view = %#v, want the tenant value 700", res.body[configsvc.KeyBatchSize])
	}

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyBatchSize: 200})); err != nil {
		t.Fatalf("lower global batch size: %v", err)
	}
	_, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 700}))
	if _, ok := errs.As(err); !ok {
		t.Fatalf("tenant value above the lowered ceiling = %v, want 422", err)
	}
	// The effective value is min(stored override, global value): the platform
	// lowering takes effect at once, without rewriting the stored row.
	res = c.do(http.MethodGet, "/v1/admin/limits?tenant_id="+h.tenant, nil, platformHeaders())
	if res.body[configsvc.KeyBatchSize] != float64(200) {
		t.Fatalf("tenant effective limit after the lowering = %#v, want min(700, 200) = 200", res.body[configsvc.KeyBatchSize])
	}
	if got := h.svc.Limits().Limit(h.tenant, configsvc.KeyBatchSize); got != 200 {
		t.Fatalf("enforced batch size after the lowering = %d, want 200", got)
	}
	if stored := h.storedTenantValue(configsvc.KeyBatchSize); stored != int64(700) {
		t.Fatalf("stored tenant override = %d, want 700 (the lowering must not rewrite it)", stored)
	}
	if entry := h.tenantEntries(platformActor(), h.tenant)[configsvc.KeyBatchSize]; entry.Value != int64(200) || entry.Source != configsvc.SourceGlobal {
		t.Fatalf("tenant entry = %#v, want value 200 from the global scope", entry)
	}
	// The next tenant write is judged against the lowered ceiling, so it cannot
	// restore the value it used to hold.
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyBatchSize: 700})); err == nil {
		t.Fatal("tenant wrote above the lowered ceiling")
	}
	res = c.do(http.MethodGet, "/v1/admin/limits", nil, platformHeaders())
	if res.body[configsvc.KeyBatchSize] != float64(200) {
		t.Fatalf("global limits view = %#v, want 200", res.body[configsvc.KeyBatchSize])
	}
}

// The ceiling only constrains keys that are limits; a tenant keeps full
// freedom on the other overridable keys.
func TestTenantCeilingSkipsNonLimitKeys(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyHistoryRetentionDays: 30})); err != nil {
		t.Fatalf("lower global history retention: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyHistoryRetentionDays: 90})); err != nil {
		t.Fatalf("tenant history retention above the global value: %v", err)
	}
	// A null value clears the override and must not be judged against the ceiling.
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, []configsvc.Item{{Key: configsvc.KeyBatchSize, Value: json.RawMessage("null")}}); err != nil {
		t.Fatalf("clearing a limit override: %v", err)
	}
}
