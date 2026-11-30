package policy_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// failingAudit is an AuditSink that always refuses its entry. It stands in for
// an audit outage during a business write.
type failingAudit struct{}

func (failingAudit) Record(context.Context, pgx.Tx, ports.AuditEvent) error {
	return errors.New("audit sink rejected the entry")
}

// A role create is refused and rolled back when its audit entry cannot be
// written.
func TestRoleCreateRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	app := h.app(tenant, owner)
	bad := h.withSink(failingAudit{})

	res := bad.do("POST", "/v1/apps/"+app+"/roles", map[string]any{
		"name":        "auditor",
		"permissions": map[string]any{"table": []string{"read"}},
	}, tenant, owner, "member")
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("create role under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1 AND lower(name)=lower($2)", app, "auditor"); n != 0 {
		t.Fatalf("role rows = %d, want 0: the write committed without its audit entry", n)
	}
}

// A role update is refused and rolled back when its audit entry cannot be
// written, leaving the stored role untouched.
func TestRoleUpdateRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	app := h.app(tenant, owner)
	path := "/v1/apps/" + app + "/roles"
	created := h.do("POST", path, map[string]any{
		"name":        "auditor",
		"permissions": map[string]any{"table": []string{"read"}},
	}, tenant, owner, "member")
	if created.status != http.StatusCreated {
		t.Fatalf("create role: status=%d code=%q body=%v", created.status, created.code(), created.body)
	}
	bad := h.withSink(failingAudit{})

	res := bad.do("PATCH", path+"/"+created.str("id"), map[string]any{"name": "auditor-2"}, tenant, owner, "member")
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("patch role under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1 AND name=$2", app, "auditor-2"); n != 0 {
		t.Fatalf("renamed role rows = %d, want 0: the write committed without its audit entry", n)
	}
	if n := h.count("SELECT count(*) FROM roles WHERE app_id=$1 AND name=$2", app, "auditor"); n != 1 {
		t.Fatalf("original role rows = %d, want 1: the update was not rolled back", n)
	}
}

// A role binding is refused and rolled back when its audit entry cannot be
// written.
func TestBindingCreateRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	member := h.user(tenant, "member")
	app := h.app(tenant, owner)
	roleID := h.roleID(app, policy.SystemRoleName(policy.SystemReader))
	before := h.count("SELECT count(*) FROM role_bindings WHERE app_id=$1", app)
	bad := h.withSink(failingAudit{})

	res := bad.do("POST", "/v1/apps/"+app+"/role-bindings", map[string]any{
		"role_id": roleID, "principal_type": "user", "principal_id": member,
		"resource_type": "app", "resource_id": app,
	}, tenant, owner, "member")
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("create binding under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if got := h.count("SELECT count(*) FROM role_bindings WHERE app_id=$1", app); got != before {
		t.Fatalf("role_bindings rows = %d, want %d: the write committed without its audit entry", got, before)
	}
}
