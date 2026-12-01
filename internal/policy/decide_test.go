package policy_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/policy"
)

func appGrant(appID string, p policy.PrincipalType, id string, perms policy.Permissions) policy.Grant {
	return policy.Grant{
		BindingID: "b-" + appID + "-" + id, PrincipalType: p, PrincipalID: id,
		BindingResource: policy.BindApp, BindingResourceID: appID,
		RoleID: "r-" + id, RoleName: "role", Permissions: perms,
	}
}

func tableGrant(tableID string, p policy.PrincipalType, id string, perms policy.Permissions) policy.Grant {
	return policy.Grant{
		BindingID: "b-" + tableID + "-" + id, PrincipalType: p, PrincipalID: id,
		BindingResource: policy.BindTable, BindingResourceID: tableID,
		RoleID: "r-" + id, RoleName: "role", Permissions: perms,
	}
}

func tableResource(tenant, appID, tableID string) policy.Resource {
	return policy.Resource{Type: policy.ResourceTable, ID: tableID, TenantID: tenant, AppID: appID, TableID: tableID}
}

func mustDecide(t *testing.T, d policy.Decision, want bool, wantCode string) {
	t.Helper()
	if d.Allowed != want {
		t.Fatalf("allowed = %v, want %v (code %q reason %q)", d.Allowed, want, d.Code, d.Reason)
	}
	if !want && d.Code != wantCode {
		t.Fatalf("code = %q, want %q", d.Code, wantCode)
	}
}

// App-level grants are inherited by every table, view and record of the app.
func TestEvaluateAppBindingInherits(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	owner := appGrant("app1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemOwner))

	for _, perm := range []policy.Permission{
		policy.PermTableRead, policy.PermTableCreate, policy.PermTableManage,
		policy.PermRecordRead, policy.PermRecordCreate, policy.PermRecordUpdate, policy.PermRecordDelete,
		policy.PermViewRead, policy.PermViewManage,
	} {
		mustDecide(t, policy.Evaluate([]policy.Grant{owner}, sub, res, perm), true, "")
	}

	appRes := policy.Resource{Type: policy.ResourceApp, ID: "app1", TenantID: "t1", AppID: "app1"}
	mustDecide(t, policy.Evaluate([]policy.Grant{owner}, sub, appRes, policy.PermAppManage), true, "")
	mustDecide(t, policy.Evaluate([]policy.Grant{owner}, sub, appRes, policy.PermAppRead), true, "")
	roleRes := policy.Resource{Type: policy.ResourceRole, ID: "app1", TenantID: "t1", AppID: "app1"}
	mustDecide(t, policy.Evaluate([]policy.Grant{owner}, sub, roleRes, policy.PermRoleManage), true, "")
}

// A table binding only affects its own table: siblings stay untouched.
func TestEvaluateTableBindingIsScoped(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	editor := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemEditor))
	grants := []policy.Grant{editor}

	mustDecide(t, policy.Evaluate(grants, sub, tableResource("t1", "app1", "tbl1"), policy.PermRecordCreate), true, "")
	mustDecide(t, policy.Evaluate(grants, sub, tableResource("t1", "app1", "tbl2"), policy.PermRecordCreate), false, policy.CodePermDenied)
	// The app itself is not readable through a table binding.
	appRes := policy.Resource{Type: policy.ResourceApp, ID: "app1", TenantID: "t1", AppID: "app1"}
	mustDecide(t, policy.Evaluate(grants, sub, appRes, policy.PermAppRead), false, policy.CodePermDenied)
}

// The same subject may hold several roles: actions are unioned across the
// user grants and every group grant.
func TestEvaluateUserAndGroupUnion(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1", GroupIDs: []string{"g1"}}
	res := tableResource("t1", "app1", "tbl1")
	grants := []policy.Grant{
		tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemReader)),
		tableGrant("tbl1", policy.PrincipalGroup, "g1", policy.SystemRolePermissions(policy.SystemEditor)),
	}
	mustDecide(t, policy.Evaluate(grants, sub, res, policy.PermTableRead), true, "")
	mustDecide(t, policy.Evaluate(grants, sub, res, policy.PermRecordCreate), true, "")
	mustDecide(t, policy.Evaluate(grants, sub, res, policy.PermRecordDelete), false, policy.CodePermDenied)

	// A grant for a group the subject does not belong to is ignored.
	stranger := []policy.Grant{tableGrant("tbl1", policy.PrincipalGroup, "g2", policy.SystemRolePermissions(policy.SystemOwner))}
	mustDecide(t, policy.Evaluate(stranger, sub, res, policy.PermRecordRead), false, policy.CodePermDenied)
}

// Bindings from another app or tenant never apply.
func TestEvaluateIsolation(t *testing.T) {
	owner := appGrant("app-other", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemOwner))
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	mustDecide(t, policy.Evaluate([]policy.Grant{owner}, sub, tableResource("t1", "app1", "tbl1"), policy.PermTableRead), false, policy.CodePermDenied)

	crossTenant := appGrant("app1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemOwner))
	foreign := tableResource("t2", "app1", "tbl1")
	mustDecide(t, policy.Evaluate([]policy.Grant{crossTenant}, sub, foreign, policy.PermTableRead), false, policy.CodePermDenied)
}

// g.manage implies every declared action of that family.
func TestEvaluateManageImplication(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	admin := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.Permissions{policy.ResourceTable: {policy.ActionManage}})
	for _, a := range []policy.Action{policy.ActionRead, policy.ActionCreate, policy.ActionUpdate, policy.ActionDelete, policy.ActionManage} {
		mustDecide(t, policy.Evaluate([]policy.Grant{admin}, sub, res, policy.Permission{Resource: policy.ResourceTable, Action: a}), true, "")
	}
	// Manage on tables does not grant record management.
	mustDecide(t, policy.Evaluate([]policy.Grant{admin}, sub, res, policy.PermRecordDelete), false, policy.CodePermDenied)
}

// A role that grants nothing denies every action, even when the subject is
// the app creator. Platform administrators are not special inside an app.
func TestEvaluateNoGrantDenies(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	mustDecide(t, policy.Evaluate(nil, sub, res, policy.PermTableRead), false, policy.CodePermDenied)
	mustDecide(t, policy.Evaluate(nil, sub, res, policy.PermRecordRead), false, policy.CodePermDenied)
}

func viewGrant(viewID string, p policy.PrincipalType, id string, perms policy.Permissions) policy.Grant {
	return policy.Grant{
		BindingID: "b-" + viewID + "-" + id, PrincipalType: p, PrincipalID: id,
		BindingResource: policy.BindView, BindingResourceID: viewID,
		RoleID: "r-" + id, RoleName: "role", Permissions: perms,
	}
}

func viewResource(tenant, appID, tableID, viewID string) policy.Resource {
	return policy.Resource{
		Type: policy.ResourceView, ID: viewID, TenantID: tenant,
		AppID: appID, TableID: tableID, ViewID: viewID,
	}
}

// A view binding is the narrowest level: it grants view:read/view:manage on its
// own view and never table, record or field permissions (D2.6/D8.3).
func TestEvaluateViewBindingGrantsViewOnly(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := viewResource("t1", "app1", "tbl1", "v1")

	reader := viewGrant("v1", policy.PrincipalUser, "u1",
		policy.Permissions{policy.ResourceView: {policy.ActionRead}})
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, sub, res, policy.PermViewRead), true, "")
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, sub, res, policy.PermViewManage), false, policy.CodePermDenied)
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, sub, res, policy.PermTableRead), false, policy.CodePermDenied)
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, sub, res, policy.PermRecordRead), false, policy.CodePermDenied)
	if desc := policy.DescribeGrants([]policy.Grant{reader}, sub, res, []string{"f1"}); len(desc.ReadableFields) != 0 {
		t.Fatalf("a view binding must not grant field read: %v", desc.ReadableFields)
	}

	// manage implies read on the same view.
	manager := viewGrant("v1", policy.PrincipalUser, "u1",
		policy.Permissions{policy.ResourceView: {policy.ActionManage}})
	mustDecide(t, policy.Evaluate([]policy.Grant{manager}, sub, res, policy.PermViewRead), true, "")
	mustDecide(t, policy.Evaluate([]policy.Grant{manager}, sub, res, policy.PermViewManage), true, "")

	// A view binding covers exactly one view.
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, sub,
		viewResource("t1", "app1", "tbl1", "v2"), policy.PermViewRead), false, policy.CodePermDenied)
	// A view binding of another tenant never applies.
	mustDecide(t, policy.Evaluate([]policy.Grant{reader}, policy.Subject{TenantID: "t2", UserID: "u1"},
		viewResource("t1", "app1", "tbl1", "v1"), policy.PermViewRead), false, policy.CodePermDenied)

	// Even a stored view grant that carries record permissions cannot widen
	// records: the binding level itself only speaks about the view.
	widened := viewGrant("v1", policy.PrincipalUser, "u1", policy.Permissions{
		policy.ResourceView:   {policy.ActionRead},
		policy.ResourceRecord: {policy.ActionRead},
	})
	mustDecide(t, policy.Evaluate([]policy.Grant{widened}, sub, res, policy.PermRecordRead), false, policy.CodePermDenied)
	desc := policy.DescribeGrants([]policy.Grant{widened}, sub, res, []string{"f1"})
	if len(desc.ReadableFields) != 0 || len(desc.OmittedFields) != 1 {
		t.Fatalf("a view binding widened the readable fields: %+v", desc)
	}
	if !desc.Can(policy.ResourceView, policy.ActionRead) {
		t.Fatalf("a view binding must still describe view:read: %+v", desc.Actions)
	}

	// A table binding still covers the view resource: view actions are
	// inherited from the table, only the binding level differs.
	tableReader := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemReader))
	mustDecide(t, policy.Evaluate([]policy.Grant{tableReader}, sub, res, policy.PermViewRead), true, "")
}
