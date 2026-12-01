package configsvc_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Acceptance: with no write at all every key reports its built-in default and
// source default; global writes win over defaults; tenant overrides win over
// globals only for the writing tenant.
func TestEffectiveValuePriority(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	assertEntry(t, h.globalEntries(), configsvc.KeyAppCount, int64(200), configsvc.SourceDefault)
	assertEntry(t, h.tenantEntries(tenantAdminActor(h.tenant), h.tenant), configsvc.KeyRateUser, int64(20), configsvc.SourceDefault)

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("set global: %v", err)
	}
	assertEntry(t, h.globalEntries(), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)
	assertEntry(t, h.tenantEntries(tenantAdminActor(h.tenant), h.tenant), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)

	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyAppCount: 10})); err != nil {
		t.Fatalf("set tenant override: %v", err)
	}
	assertEntry(t, h.tenantEntries(tenantAdminActor(h.tenant), h.tenant), configsvc.KeyAppCount, int64(10), configsvc.SourceTenantOverride)
	assertEntry(t, h.globalEntries(), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)

	other := h.createTenant("other")
	assertEntry(t, h.tenantEntries(platformActor(), other), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)

	// A null tenant value clears the override and falls back to the global value.
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, []configsvc.Item{{Key: configsvc.KeyAppCount, Value: json.RawMessage("null")}}); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	assertEntry(t, h.tenantEntries(tenantAdminActor(h.tenant), h.tenant), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)

	// The hot read path resolves from the same snapshot.
	if got := h.svc.Snapshot(h.tenant).Int(configsvc.KeyAppCount); got != 150 {
		t.Fatalf("snapshot value = %d, want 150", got)
	}
}

func TestFeatureSwitchDefaultsAndToggle(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	features := h.svc.Features(h.tenant)
	if len(features) != 5 {
		t.Fatalf("features = %d, want 5", len(features))
	}
	for _, f := range features {
		if f.Enabled {
			t.Fatalf("feature %s should default to disabled", f.Feature)
		}
	}
	if err := h.svc.SetFeature(ctx, platformActor(), "ai", true); err != nil {
		t.Fatalf("enable feature: %v", err)
	}
	if !h.svc.Enabled(h.tenant, "ai") {
		t.Fatal("feature ai should be enabled for the tenant")
	}
	if err := h.svc.SetFeature(ctx, tenantAdminActor(h.tenant), "ai", false); err == nil {
		t.Fatal("tenant administrator must not write global feature switches")
	}
	if err := h.svc.SetFeature(ctx, platformActor(), "nope", true); err == nil {
		t.Fatal("unknown feature accepted")
	}
}

// A tenant administrator cannot write global configuration, and cannot write
// a key that is not tenant overridable.
func TestWriteAuthorization(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin := tenantAdminActor(h.tenant)

	if _, err := h.svc.SetGlobal(ctx, admin, items(t, map[string]any{configsvc.KeyAppCount: 5})); err == nil {
		t.Fatal("tenant administrator wrote global configuration")
	} else if e, ok := errs.As(err); !ok || e.Status != 403 || e.Code != "scope.insufficient" {
		t.Fatalf("global write error = %v", err)
	}

	if _, err := h.svc.SetTenant(ctx, admin, h.tenant, items(t, map[string]any{configsvc.KeyAuditRetentionDays: 60})); err == nil {
		t.Fatal("non-overridable key accepted for a tenant")
	} else if e, ok := errs.As(err); !ok || e.Status != 422 {
		t.Fatalf("non-overridable key error = %v", err)
	}

	other := h.createTenant("other")
	if _, err := h.svc.SetTenant(ctx, admin, other, items(t, map[string]any{configsvc.KeyAppCount: 5})); err == nil {
		t.Fatal("tenant administrator wrote another tenant")
	}
	if _, err := h.svc.ReadTenant(ctx, memberActor(h.tenant), h.tenant); err == nil {
		t.Fatal("member read tenant configuration")
	}
}

// An invalid item rejects the whole batch and leaves the previous value and
// the version history untouched.
func TestBatchWriteIsAtomic(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 120, configsvc.KeyTableCount: 40})); err != nil {
		t.Fatalf("seed: %v", err)
	}
	versions := h.countVersions(configsvc.ScopeGlobal, "")

	_, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{
		configsvc.KeyAppCount:   130,
		configsvc.KeyTableCount: 41,
		"unknown.key":           1,
	}))
	if err == nil {
		t.Fatal("batch with an unknown key was accepted")
	}
	e, ok := errs.As(err)
	if !ok || e.Status != 422 || e.Code != "validation.invalid" {
		t.Fatalf("error = %v", err)
	}
	fields, _ := e.Details["fields"].([]map[string]any)
	if len(fields) != 1 || fields[0]["field"] != "unknown.key" {
		t.Fatalf("diagnostics = %#v", e.Details)
	}
	assertEntry(t, h.globalEntries(), configsvc.KeyAppCount, int64(120), configsvc.SourceGlobal)
	assertEntry(t, h.globalEntries(), configsvc.KeyTableCount, int64(40), configsvc.SourceGlobal)
	if got := h.countVersions(configsvc.ScopeGlobal, ""); got != versions {
		t.Fatalf("versions after rejected batch = %d, want %d", got, versions)
	}
	if got := h.auditCount(configsvc.ActionConfigWrite); got != 1 {
		t.Fatalf("audit writes = %d, want 1", got)
	}
}

func TestBatchValidationReportsEveryBadItem(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	_, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{
		configsvc.KeyAppCount:        "many",
		configsvc.KeyTableCount:      100_000,
		configsvc.KeyAppCreatePolicy: "everyone",
	}))
	e, ok := errs.As(err)
	if !ok || e.Status != 422 {
		t.Fatalf("error = %v", err)
	}
	fields, _ := e.Details["fields"].([]map[string]any)
	if len(fields) != 3 {
		t.Fatalf("diagnostics = %#v", fields)
	}
}

func TestBatchSizeIsCapped(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	batch := make([]configsvc.Item, 0, 101)
	for i := 0; i < 101; i++ {
		batch = append(batch, configsvc.Item{Key: configsvc.KeyAppCount, Value: json.RawMessage("1")})
	}
	_, err := h.svc.SetGlobal(ctx, platformActor(), batch)
	e, ok := errs.As(err)
	if !ok || e.Status != 422 {
		t.Fatalf("oversized batch error = %v", err)
	}
	fields, _ := e.Details["fields"].([]map[string]any)
	if len(fields) != 1 || fields[0]["field"] != "items" {
		t.Fatalf("diagnostics = %#v", fields)
	}
}

// TestGlobalWriteIsAudited pins the regression that a platform-scoped global
// write carries no tenant and still passes the real audit sink: the write must
// commit and leave exactly one config.write row with a NULL tenant.
func TestGlobalWriteIsAudited(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if got := h.auditCount(configsvc.ActionConfigWrite); got != 0 {
		t.Fatalf("config.write rows before the write = %d, want 0", got)
	}
	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("global write: %v", err)
	}
	if got := h.auditCount(configsvc.ActionConfigWrite); got != 1 {
		t.Fatalf("config.write rows = %d, want 1", got)
	}
	var tenantID *string
	if err := h.pool.QueryRow(ctx, "SELECT tenant_id FROM audit_logs WHERE action=$1", configsvc.ActionConfigWrite).Scan(&tenantID); err != nil {
		t.Fatalf("load config.write audit row: %v", err)
	}
	if tenantID != nil {
		t.Fatalf("global config audit tenant = %v, want NULL", *tenantID)
	}
	assertEntry(t, h.globalEntries(), configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)
}
