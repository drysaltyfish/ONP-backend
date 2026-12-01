package policy_test

import (
	"context"
	"sort"
	"testing"

	"github.com/bitnp/onp-backend/internal/policy"
)

func nestedMap(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	out, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("body[%q] = %T, want object", key, m[key])
	}
	return out
}

func stringSet(t *testing.T, v any) []string {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("value = %T, want array", v)
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, _ := item.(string)
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// A custom role can be created, read, listed, patched and deleted through the
// HTTP surface.
func TestRoleCRUDOverHTTP(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	path := "/v1/apps/" + app + "/roles"

	created := h.do("POST", path, map[string]any{
		"name":        "auditor",
		"permissions": map[string]any{"table": []string{"read"}, "record": []string{"read"}},
	}, tenant, owner, "member")
	if created.status != 201 {
		t.Fatalf("create role: status=%d code=%q body=%v", created.status, created.code(), created.body)
	}
	if created.str("name") != "auditor" || created.body["system"] != false {
		t.Fatalf("created role = %v", created.body)
	}
	if got := stringSet(t, nestedMap(t, created.body, "permissions")["table"]); len(got) != 1 || got[0] != "read" {
		t.Fatalf("created permissions = %v", created.body["permissions"])
	}
	roleID := created.str("id")

	list := h.do("GET", path, nil, tenant, owner, "member")
	if list.status != 200 || len(list.items()) != 5 {
		t.Fatalf("list roles: status=%d items=%d body=%v", list.status, len(list.items()), list.body)
	}

	got := h.do("GET", path+"/"+roleID, nil, tenant, owner, "member")
	if got.status != 200 || got.str("id") != roleID {
		t.Fatalf("get role: status=%d body=%v", got.status, got.body)
	}

	patched := h.do("PATCH", path+"/"+roleID, map[string]any{
		"name":        "auditor-2",
		"permissions": map[string]any{"table": []string{"read", "create"}},
	}, tenant, owner, "member")
	if patched.status != 200 || patched.str("name") != "auditor-2" {
		t.Fatalf("patch role: status=%d body=%v", patched.status, patched.body)
	}
	if got := stringSet(t, nestedMap(t, patched.body, "permissions")["table"]); len(got) != 2 {
		t.Fatalf("patched permissions = %v", patched.body["permissions"])
	}

	if deleted := h.do("DELETE", path+"/"+roleID, nil, tenant, owner, "member"); deleted.status != 204 {
		t.Fatalf("delete role: status=%d code=%q", deleted.status, deleted.code())
	}
	if missing := h.do("GET", path+"/"+roleID, nil, tenant, owner, "member"); missing.status != 404 {
		t.Fatalf("get deleted role: status=%d body=%v", missing.status, missing.body)
	}
	if !h.auditHas(tenant, "role.create") || !h.auditHas(tenant, "role.update") || !h.auditHas(tenant, "role.delete") {
		t.Fatalf("audit actions = %v", h.auditActions(tenant))
	}
}

// Role validation rejects actions outside the registry, malformed predicates
// and duplicate names.
func TestRoleValidationAndConflicts(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	path := "/v1/apps/" + app + "/roles"

	cases := []struct {
		name string
		body map[string]any
		want int
		code string
	}{
		{
			name: "unknown action",
			body: map[string]any{"name": "bad", "permissions": map[string]any{"table": []string{"explode"}}},
			want: 422, code: "validation.invalid",
		},
		{
			name: "unknown resource",
			body: map[string]any{"name": "bad2", "permissions": map[string]any{"dashboard": []string{"read"}}},
			want: 422, code: "validation.invalid",
		},
		{
			name: "malformed predicate",
			body: map[string]any{"name": "bad3", "permissions": map[string]any{}, "row_predicate": map[string]any{"and": []any{}}},
			want: 422, code: "validation.invalid",
		},
		{
			name: "malformed field perms",
			body: map[string]any{"name": "bad4", "permissions": map[string]any{}, "field_perms": map[string]any{"f1": map[string]any{"read": "no"}}},
			want: 422, code: "validation.invalid",
		},
		{
			name: "empty name",
			body: map[string]any{"name": "   ", "permissions": map[string]any{}},
			want: 422, code: "validation.invalid",
		},
	}
	for _, tc := range cases {
		res := h.do("POST", path, tc.body, tenant, owner, "member")
		if res.status != tc.want || res.code() != tc.code {
			t.Fatalf("%s: status=%d code=%q body=%v", tc.name, res.status, res.code(), res.body)
		}
	}

	ok := h.do("POST", path, map[string]any{"name": "unique", "permissions": map[string]any{}}, tenant, owner, "member")
	if ok.status != 201 {
		t.Fatalf("create role: status=%d body=%v", ok.status, ok.body)
	}
	dup := h.do("POST", path, map[string]any{"name": "unique", "permissions": map[string]any{}}, tenant, owner, "member")
	if dup.status != 409 || dup.code() != "role.name_conflict" {
		t.Fatalf("duplicate role: status=%d code=%q", dup.status, dup.code())
	}
}

// System roles cannot be renamed or deleted, but their row predicate and field
// permissions are editable.
func TestSystemRoleGuards(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	ownerRole := h.roleFor(t, app, policy.SystemOwner)
	path := "/v1/apps/" + app + "/roles/" + ownerRole.ID

	if res := h.do("DELETE", path, nil, tenant, owner, "member"); res.status != 409 || res.code() != "role.system" {
		t.Fatalf("delete system role: status=%d code=%q", res.status, res.code())
	}
	if res := h.do("PATCH", path, map[string]any{"name": "renamed"}, tenant, owner, "member"); res.status != 409 || res.code() != "role.system" {
		t.Fatalf("rename system role: status=%d code=%q", res.status, res.code())
	}
	res := h.do("PATCH", path, map[string]any{
		"row_predicate": map[string]any{"field": "f1", "op": "eq", "value": "x"},
	}, tenant, owner, "member")
	if res.status != 200 {
		t.Fatalf("patch system role scope: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if nestedMap(t, res.body, "row_predicate")["field"] != "f1" {
		t.Fatalf("patched system role = %v", res.body)
	}
}

// A role that is still bound cannot be deleted.
func TestRoleBoundDeleteGuard(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")

	role, err := h.Runtime.Policy.CreateRole(h.as(tenant, owner), app, policy.RoleInput{
		Name: "operator", Permissions: map[string][]string{"table": {"read"}},
	})
	if err != nil {
		t.Fatalf("create role: %v", err)
	}
	binding := h.bind(t, tenant, app, role, policy.PrincipalUser, member, policy.BindApp, app)

	path := "/v1/apps/" + app + "/roles/" + role.ID
	if res := h.do("DELETE", path, nil, tenant, owner, "member"); res.status != 409 || res.code() != "role.bound" {
		t.Fatalf("delete bound role: status=%d code=%q", res.status, res.code())
	}
	if res := h.do("DELETE", "/v1/apps/"+app+"/role-bindings/"+binding.ID, nil, tenant, owner, "member"); res.status != 204 {
		t.Fatalf("delete binding: status=%d code=%q", res.status, res.code())
	}
	if res := h.do("DELETE", path, nil, tenant, owner, "member"); res.status != 204 {
		t.Fatalf("delete unbound role: status=%d code=%q", res.status, res.code())
	}
}

// Repeating the same binding returns the existing record and does not create a
// second one.
func TestBindingIdempotent(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")
	readerRole := h.roleFor(t, app, policy.SystemReader)

	body := map[string]any{
		"role_id": readerRole.ID, "principal_type": "user", "principal_id": member,
		"resource_type": "app", "resource_id": app,
	}
	first := h.do("POST", "/v1/apps/"+app+"/role-bindings", body, tenant, owner, "member")
	if first.status != 201 {
		t.Fatalf("create binding: status=%d code=%q body=%v", first.status, first.code(), first.body)
	}
	second := h.do("POST", "/v1/apps/"+app+"/role-bindings", body, tenant, owner, "member")
	if second.status != 201 || second.str("id") != first.str("id") {
		t.Fatalf("repeated binding: status=%d id=%q want %q", second.status, second.str("id"), first.str("id"))
	}

	var count int
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM role_bindings WHERE app_id=$1 AND principal_id=$2", app, member).Scan(&count); err != nil {
		t.Fatalf("count bindings: %v", err)
	}
	if count != 1 {
		t.Fatalf("bindings stored = %d, want 1", count)
	}
	listed := h.do("GET", "/v1/apps/"+app+"/role-bindings", nil, tenant, owner, "member")
	if listed.status != 200 || len(listed.items()) != 2 { // owner + member
		t.Fatalf("list bindings: status=%d items=%v", listed.status, listed.items())
	}
	if !h.auditHas(tenant, "role.binding.create") {
		t.Fatalf("audit actions = %v", h.auditActions(tenant))
	}
}

// Binding validation covers the M1 scope rules and the field ownership check.
func TestBindingValidationErrors(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")
	readerRole := h.roleFor(t, app, policy.SystemReader)
	path := "/v1/apps/" + app + "/role-bindings"

	base := func() map[string]any {
		return map[string]any{
			"role_id": readerRole.ID, "principal_type": "user", "principal_id": member,
			"resource_type": "app", "resource_id": app,
		}
	}

	// A view binding only accepts a role that grants view actions; the reader
	// role also carries table and record actions, so it is refused instead of
	// turning a view grant into a record grant.
	view := base()
	view["resource_type"] = "view"
	view["resource_id"] = "view-1"
	if res := h.do("POST", path, view, tenant, owner, "member"); res.status != 422 || res.code() != "validation.permission_scope" {
		t.Fatalf("view binding: status=%d code=%q", res.status, res.code())
	}

	// The table and its fields are real, so the binding checks run against the
	// production data checker instead of a fake.
	tableID, tableFields := h.table(tenant, owner, app, "f1", "f2")
	scoped, err := h.Runtime.Policy.CreateRole(h.as(tenant, owner), app, policy.RoleInput{
		Name: "own", Permissions: map[string][]string{"table": {"read"}},
		RowPredicate: predicateJSON(t, map[string]any{"field": tableFields["f1"], "op": "eq", "value": "x"}),
	})
	if err != nil {
		t.Fatalf("create scoped role: %v", err)
	}
	scopedApp := base()
	scopedApp["role_id"] = scoped.ID
	if res := h.do("POST", path, scopedApp, tenant, owner, "member"); res.status != 422 || res.code() != "validation.permission_scope" {
		t.Fatalf("scoped app binding: status=%d code=%q", res.status, res.code())
	}

	scopedTable := base()
	scopedTable["role_id"] = scoped.ID
	scopedTable["resource_type"] = "table"
	scopedTable["resource_id"] = tableID
	if res := h.do("POST", path, scopedTable, tenant, owner, "member"); res.status != 201 {
		t.Fatalf("scoped table binding: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}

	// A role referencing a field of another table is refused.
	_, otherFields := h.table(tenant, owner, app, "other-field")
	other, err := h.Runtime.Policy.CreateRole(h.as(tenant, owner), app, policy.RoleInput{
		Name: "other", Permissions: map[string][]string{"table": {"read"}},
		RowPredicate: predicateJSON(t, map[string]any{"field": otherFields["other-field"], "op": "eq", "value": "x"}),
	})
	if err != nil {
		t.Fatalf("create other role: %v", err)
	}
	wrong := base()
	wrong["role_id"] = other.ID
	wrong["resource_type"] = "table"
	wrong["resource_id"] = tableID
	if res := h.do("POST", path, wrong, tenant, owner, "member"); res.status != 422 || res.code() != "validation.invalid" {
		t.Fatalf("foreign field binding: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}

	unknownUser := base()
	unknownUser["principal_id"] = "01HXUNKNOWNUSER000000000000"
	if res := h.do("POST", path, unknownUser, tenant, owner, "member"); res.status != 404 {
		t.Fatalf("unknown principal: status=%d code=%q", res.status, res.code())
	}

	otherApp := base()
	otherApp["resource_id"] = "01HXOTHERAPP0000000000000000"
	if res := h.do("POST", path, otherApp, tenant, owner, "member"); res.status != 404 {
		t.Fatalf("foreign app resource: status=%d code=%q", res.status, res.code())
	}
}

// Cross-tenant and cross-app identifiers answer 404 so existence never leaks.
func TestTenantIsolationReturns404(t *testing.T) {
	h := newHarness(t)
	tntA := h.tenant()
	tenantA, ownerA := tntA.TenantID, tntA.UserID
	appA := h.app(tenantA, ownerA)
	roleA := h.roleFor(t, appA, policy.SystemReader)

	tntB := h.tenant()
	tenantB, adminB := tntB.TenantID, tntB.UserID

	// Tenant B's administrator reaches the policy surface but never tenant A's
	// rows.
	path := "/v1/apps/" + appA + "/roles/" + roleA.ID
	if res := h.do("GET", path, nil, tenantB, adminB, "tenant_admin"); res.status != 404 {
		t.Fatalf("cross-tenant get role: status=%d code=%q", res.status, res.code())
	}
	if res := h.do("DELETE", path, nil, tenantB, adminB, "tenant_admin"); res.status != 404 {
		t.Fatalf("cross-tenant delete role: status=%d code=%q", res.status, res.code())
	}
	if res := h.do("GET", "/v1/apps/"+appA+"/roles", nil, tenantB, adminB, "tenant_admin"); res.status != 200 || len(res.items()) != 0 {
		t.Fatalf("cross-tenant list roles: status=%d items=%d", res.status, len(res.items()))
	}

	ownerBinding := h.bind(t, tenantA, appA, roleA, policy.PrincipalUser, ownerA, policy.BindApp, appA)
	if res := h.do("DELETE", "/v1/apps/"+appA+"/role-bindings/"+ownerBinding.ID, nil, tenantB, adminB, "tenant_admin"); res.status != 404 {
		t.Fatalf("cross-tenant delete binding: status=%d code=%q", res.status, res.code())
	}

	// Binding a tenant A role from tenant B's app cannot resolve the role.
	appB := h.app(tenantB, adminB)
	binding := map[string]any{
		"role_id": roleA.ID, "principal_type": "user", "principal_id": adminB,
		"resource_type": "app", "resource_id": appB,
	}
	if res := h.do("POST", "/v1/apps/"+appB+"/role-bindings", binding, tenantB, adminB, "member"); res.status != 404 {
		t.Fatalf("cross-tenant role binding: status=%d code=%q", res.status, res.code())
	}
}

// The seams consumed by tickets 02 and 06 answer from the same tables the
// decisions use.
func TestSeamsForOtherSlices(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")
	groupID := h.group(tenant, "readers")
	h.join(groupID, member, tenant)

	ctx := context.Background()
	apps, err := h.Runtime.Policy.AppIDsForSubject(ctx, policy.Subject{TenantID: tenant, UserID: owner})
	if err != nil {
		t.Fatalf("app ids: %v", err)
	}
	if len(apps) != 1 || apps[0] != app {
		t.Fatalf("owner app ids = %v, want [%s]", apps, app)
	}
	strangerApps, err := h.Runtime.Policy.AppIDsForSubject(ctx, policy.Subject{TenantID: tenant, UserID: member})
	if err != nil {
		t.Fatalf("app ids: %v", err)
	}
	if len(strangerApps) != 0 {
		t.Fatalf("ungranted member app ids = %v", strangerApps)
	}

	readerRole := h.roleFor(t, app, policy.SystemReader)
	bound := h.bind(t, tenant, app, readerRole, policy.PrincipalGroup, groupID, policy.BindApp, app)
	if grouped, err := h.Runtime.Policy.GroupBound(ctx, tenant, groupID); err != nil || !grouped {
		t.Fatalf("group bound = %v, %v", grouped, err)
	}
	if err := h.Runtime.Policy.DeleteBinding(h.as(tenant, owner), app, bound.ID); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	if grouped, err := h.Runtime.Policy.GroupBound(ctx, tenant, groupID); err != nil || grouped {
		t.Fatalf("group bound after unbind = %v, %v", grouped, err)
	}
	if code := errorCode(policy.GroupBoundError()); code != "group.bound" {
		t.Fatalf("group bound error code = %q", code)
	}
}
