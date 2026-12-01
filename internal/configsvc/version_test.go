package configsvc_test

import (
	"context"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

func (h *harness) maxVersion(scope, tenantID string) int64 {
	h.t.Helper()
	var v int64
	if err := h.pool.QueryRow(context.Background(),
		"SELECT COALESCE(MAX(version),0) FROM config_versions WHERE scope=$1 AND tenant_id=$2", scope, tenantID).Scan(&v); err != nil {
		h.t.Fatalf("max version: %v", err)
	}
	return v
}

// Acceptance: version history is queryable and rolling back restores the old
// snapshot as a new version without deleting history.
func TestVersionHistoryAndRollback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	platform := platformActor()

	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("write v1: %v", err)
	}
	v1 := h.maxVersion(configsvc.ScopeGlobal, "")
	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 120, configsvc.KeyTableCount: 41})); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	v2 := h.maxVersion(configsvc.ScopeGlobal, "")
	if v2 <= v1 {
		t.Fatalf("versions must strictly increase, got v1=%d v2=%d", v1, v2)
	}

	history, err := h.svc.Versions(ctx, platform, configsvc.ScopeGlobal, "", 10)
	if err != nil {
		t.Fatalf("versions: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history = %d, want 2", len(history))
	}
	if history[0].Version != v2 || history[1].Version != v1 {
		t.Fatalf("history order = %d,%d, want %d,%d", history[0].Version, history[1].Version, v2, v1)
	}
	if history[0].ActorID != platform.UserID {
		t.Fatalf("actor = %q", history[0].ActorID)
	}
	if len(history[0].Changes) != 2 {
		t.Fatalf("changes = %#v", history[0].Changes)
	}

	entries, newVersion, err := h.svc.Rollback(ctx, platform, configsvc.ScopeGlobal, "", v1)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if newVersion <= v2 {
		t.Fatalf("rollback version = %d, want > %d", newVersion, v2)
	}
	byKey := index(entries)
	assertEntry(t, byKey, configsvc.KeyAppCount, int64(150), configsvc.SourceGlobal)
	assertEntry(t, byKey, configsvc.KeyTableCount, int64(50), configsvc.SourceDefault)
	if got := h.countVersions(configsvc.ScopeGlobal, ""); got != 3 {
		t.Fatalf("versions after rollback = %d, want 3", got)
	}
	if got := h.auditCount(configsvc.ActionConfigRollback); got != 1 {
		t.Fatalf("rollback audits = %d, want 1", got)
	}
}

func TestRollbackRejectsUnknownOrForeignVersion(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	platform := platformActor()

	if _, err := h.svc.SetGlobal(ctx, platform, items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("seed global: %v", err)
	}
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{configsvc.KeyAppCount: 20})); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	tenantVersion := h.maxVersion(configsvc.ScopeTenant, h.tenant)

	if _, _, err := h.svc.Rollback(ctx, platform, configsvc.ScopeGlobal, "", 999_999); err == nil {
		t.Fatal("rollback to a missing version succeeded")
	} else if e, ok := errs.As(err); !ok || e.Status != 404 || e.Code != "resource.not_found" {
		t.Fatalf("missing version error = %v", err)
	}

	if _, _, err := h.svc.Rollback(ctx, platform, configsvc.ScopeGlobal, "", tenantVersion); err == nil {
		t.Fatal("rollback accepted a tenant version in the global scope")
	}

	if _, _, err := h.svc.Rollback(ctx, tenantAdminActor(h.tenant), configsvc.ScopeGlobal, "", 1); err == nil {
		t.Fatal("tenant administrator rolled back global configuration")
	} else if e, ok := errs.As(err); !ok || e.Status != 403 {
		t.Fatalf("scope error = %v", err)
	}

	// Tenant rollback restores its own snapshot and keeps global values.
	if _, _, err := h.svc.Rollback(ctx, tenantAdminActor(h.tenant), configsvc.ScopeTenant, h.tenant, tenantVersion); err != nil {
		t.Fatalf("tenant rollback: %v", err)
	}
	assertEntry(t, h.tenantEntries(tenantAdminActor(h.tenant), h.tenant), configsvc.KeyAppCount, int64(20), configsvc.SourceTenantOverride)
}

// Concurrent writes to the same tenant never expose a half-applied batch and
// produce strictly increasing versions. Two service instances share the same
// database, so the guarantee comes from the database lock, not a process mutex.
func TestConcurrentConfigWritesStayAtomic(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	second := newConfig(h.pool)

	// The writers below reach 803; a tenant may only lower a limit, so the
	// platform ceiling is raised first (ticket 16).
	if _, err := h.svc.SetGlobal(ctx, platformActor(), items(t, map[string]any{
		configsvc.KeyAppCount:   1_000,
		configsvc.KeyTableCount: 1_000,
		configsvc.KeyFieldCount: 1_000,
	})); err != nil {
		t.Fatalf("raise global limits: %v", err)
	}

	const writers = 8
	const rounds = 3
	batches := make([][][]configsvc.Item, writers)
	for i := range batches {
		batches[i] = make([][]configsvc.Item, rounds)
		for r := range batches[i] {
			value := i*100 + r + 1
			batches[i][r] = items(t, map[string]any{
				configsvc.KeyAppCount:   value,
				configsvc.KeyTableCount: value,
				configsvc.KeyFieldCount: value,
			})
		}
	}
	var wg sync.WaitGroup
	errsCh := make(chan error, writers*rounds)
	for i := 0; i < writers; i++ {
		svc := h.svc
		if i%2 == 1 {
			svc = second
		}
		wg.Add(1)
		go func(idx int, svc *configsvc.Service) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				if _, err := svc.SetTenant(ctx, platformActor(), h.tenant, batches[idx][r]); err != nil {
					errsCh <- err
					return
				}
			}
		}(i, svc)
	}
	wg.Wait()
	close(errsCh)
	for err := range errsCh {
		t.Fatalf("concurrent write: %v", err)
	}

	snap := h.svc.Snapshot(h.tenant)
	a, b, c := snap.Int(configsvc.KeyAppCount), snap.Int(configsvc.KeyTableCount), snap.Int(configsvc.KeyFieldCount)
	if a != b || b != c {
		t.Fatalf("half-applied batch observed: app=%d table=%d field=%d", a, b, c)
	}
	if got, want := h.countVersions(configsvc.ScopeTenant, h.tenant), writers*rounds; got != want {
		t.Fatalf("versions = %d, want %d", got, want)
	}
}
