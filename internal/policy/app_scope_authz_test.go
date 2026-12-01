package policy_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
)

// cleanupMigration is the forward migration of ticket 21 and the key it writes
// into app_scope_cleanups.
const cleanupMigration = "0019_app_scope_cleanup.sql"

// A tenant administrator's scope short-circuits the app permission decision, so
// it must not also grant naming rights over an application of another tenant.
// roles and role_bindings carry app_id as plain text without a foreign key: a
// row that names a foreign or invented application has no tenant owner and no
// cleanup path (ticket 21, spec decision D11).
func TestTenantAdminCannotWriteForeignAppScope(t *testing.T) {
	h := newHarness(t)
	tntA := h.tenant()
	appA := h.app(tntA.TenantID, tntA.UserID)

	tntB := h.tenant()
	tenantB, adminB := tntB.TenantID, tntB.UserID

	body := map[string]any{"name": "intruder", "permissions": map[string]any{"table": []string{"read"}}}
	res := h.do("POST", "/v1/apps/"+appA+"/roles", body, tenantB, adminB, "tenant_admin")
	if res.status != 404 || res.code() != "resource.not_found" {
		t.Fatalf("cross-tenant create role: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE tenant_id=$1 AND app_id=$2", tenantB, appA); n != 0 {
		t.Fatalf("role written for another tenant's app: %d row(s)", n)
	}

	// An identifier that never named an application is refused the same way, so
	// the guard does not depend on the id looking foreign.
	unknownApp := testIDs.New()
	res = h.do("POST", "/v1/apps/"+unknownApp+"/roles", body, tenantB, adminB, "tenant_admin")
	if res.status != 404 || res.code() != "resource.not_found" {
		t.Fatalf("unknown app create role: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1", unknownApp); n != 0 {
		t.Fatalf("role written for an application that does not exist: %d row(s)", n)
	}

	// The same rule covers the binding write. A role can outlive its
	// application (the cleanup migration below removes that class), and a write
	// must not adopt such a role into the app-scoped surface either.
	orphanRole := testIDs.New()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO roles (id, tenant_id, app_id, name, system, permissions, created_at, updated_at) "+
			"VALUES ($1,$2,$3,'orphan',false,'{}'::jsonb, now(), now())",
		orphanRole, tenantB, unknownApp); err != nil {
		t.Fatalf("insert orphan role: %v", err)
	}
	binding := map[string]any{
		"role_id": orphanRole, "principal_type": "user", "principal_id": adminB,
		"resource_type": "app", "resource_id": unknownApp,
	}
	res = h.do("POST", "/v1/apps/"+unknownApp+"/role-bindings", binding, tenantB, adminB, "tenant_admin")
	if res.status != 404 || res.code() != "resource.not_found" {
		t.Fatalf("binding on a missing app: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.count("SELECT count(*) FROM role_bindings WHERE app_id=$1", unknownApp); n != 0 {
		t.Fatalf("binding written for an application that does not exist: %d row(s)", n)
	}
}

// The upgrade reaps the rows the pre-fix write path could create and records
// how many it removed, so an operator can see the repair in the database itself
// (ticket 21, spec decision D11).
func TestAppScopeCleanupMigrationReapsOrphans(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tnt := h.tenant()
	appID := h.app(tnt.TenantID, tnt.UserID)
	seeded := h.count("SELECT count(*) FROM roles WHERE app_id=$1", appID)
	if seeded != 4 {
		t.Fatalf("seeded roles = %d, want 4", seeded)
	}

	orphanApp := testIDs.New()
	orphanRole := testIDs.New()
	orphanBinding := testIDs.New()
	if _, err := h.Pool.Exec(ctx,
		"INSERT INTO roles (id, tenant_id, app_id, name, system, permissions, created_at, updated_at) "+
			"VALUES ($1,$2,$3,'orphan',false,'{}'::jsonb, now(), now())",
		orphanRole, tnt.TenantID, orphanApp); err != nil {
		t.Fatalf("insert orphan role: %v", err)
	}
	if _, err := h.Pool.Exec(ctx,
		"INSERT INTO role_bindings (id, tenant_id, app_id, role_id, principal_type, principal_id, resource_type, resource_id, created_at) "+
			"VALUES ($1,$2,$3,$4,'user',$5,'app',$3, now())",
		orphanBinding, tnt.TenantID, orphanApp, orphanRole, tnt.UserID); err != nil {
		t.Fatalf("insert orphan binding: %v", err)
	}

	// Rows exist before the upgrade, so the migration is pending again: this is
	// the state of a deployment that ran the old write path.
	reapply := func() {
		t.Helper()
		if _, err := h.Pool.Exec(ctx, "DELETE FROM schema_migrations WHERE version=$1", cleanupMigration); err != nil {
			t.Fatalf("mark migration pending: %v", err)
		}
		if err := db.Migrate(ctx, h.Pool); err != nil {
			t.Fatalf("re-apply migration: %v", err)
		}
	}
	reapply()

	if n := h.count("SELECT count(*) FROM roles WHERE id=$1", orphanRole); n != 0 {
		t.Fatalf("orphan role survived the upgrade: %d row(s)", n)
	}
	if n := h.count("SELECT count(*) FROM role_bindings WHERE id=$1", orphanBinding); n != 0 {
		t.Fatalf("orphan binding survived the upgrade: %d row(s)", n)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1", appID); n != seeded {
		t.Fatalf("seeded roles after the upgrade = %d, want %d", n, seeded)
	}
	var removedRoles, removedBindings int64
	var cleanedAt any
	if err := h.Pool.QueryRow(ctx,
		"SELECT roles_removed, bindings_removed, cleaned_at FROM app_scope_cleanups WHERE version=$1",
		cleanupMigration).Scan(&removedRoles, &removedBindings, &cleanedAt); err != nil {
		t.Fatalf("read cleanup report: %v", err)
	}
	if removedRoles != 1 || removedBindings != 1 {
		t.Fatalf("cleanup report = %d roles / %d bindings, want 1 / 1", removedRoles, removedBindings)
	}
	if cleanedAt == nil {
		t.Fatal("cleanup report carries no timestamp")
	}

	// Re-running the migration on a repaired database removes nothing and adds
	// nothing: the report is cumulative, not per run.
	reapply()
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1", appID); n != seeded {
		t.Fatalf("seeded roles after the second upgrade = %d, want %d", n, seeded)
	}
	if err := h.Pool.QueryRow(ctx,
		"SELECT roles_removed, bindings_removed FROM app_scope_cleanups WHERE version=$1",
		cleanupMigration).Scan(&removedRoles, &removedBindings); err != nil {
		t.Fatalf("read cleanup report after the second upgrade: %v", err)
	}
	if removedRoles != 1 || removedBindings != 1 {
		t.Fatalf("cleanup report after the second upgrade = %d roles / %d bindings, want 1 / 1", removedRoles, removedBindings)
	}
}
