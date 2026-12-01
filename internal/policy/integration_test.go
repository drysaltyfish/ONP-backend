package policy_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
)

func serviceTableResource(tenantID, appID, tableID string) policy.Resource {
	return policy.Resource{Type: policy.ResourceTable, ID: tableID, TenantID: tenantID, AppID: appID, TableID: tableID}
}

func mustAllow(t *testing.T, d policy.Decision) {
	t.Helper()
	if !d.Allowed {
		t.Fatalf("denied, want allowed (code %q reason %q)", d.Code, d.Reason)
	}
}

func mustDeny(t *testing.T, d policy.Decision, wantCode string) {
	t.Helper()
	if d.Allowed {
		t.Fatalf("allowed, want denied with %q", wantCode)
	}
	if wantCode != "" && d.Code != wantCode {
		t.Fatalf("code = %q, want %q", d.Code, wantCode)
	}
}

func (h *harness) subject(t *testing.T, ctx context.Context) policy.Subject {
	t.Helper()
	sub, err := h.Runtime.Policy.SubjectFrom(ctx)
	if err != nil {
		t.Fatalf("subject: %v", err)
	}
	return sub
}

// Seeding creates exactly the four system roles, and the app-level owner
// binding is inherited by every table, view and record of the app.
func TestSeedSystemRolesAndOwnerInheritance(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	ctx := h.as(tenant, owner)

	roles, err := h.Runtime.Policy.ListRoles(ctx, app)
	if err != nil {
		t.Fatalf("list roles: %v", err)
	}
	if len(roles) != 4 {
		t.Fatalf("seeded roles = %d, want 4", len(roles))
	}
	for _, r := range roles {
		if !r.System {
			t.Fatalf("seeded role %q is not marked system", r.Name)
		}
		if r.AppID != app || r.TenantID != tenant {
			t.Fatalf("seeded role %q scope = %s/%s", r.Name, r.TenantID, r.AppID)
		}
	}

	sub := h.subject(t, ctx)
	for _, table := range []string{"tbl-1", "tbl-2"} {
		res := serviceTableResource(tenant, app, table)
		for _, perm := range []policy.Permission{
			policy.PermTableRead, policy.PermTableCreate, policy.PermTableDelete, policy.PermTableManage,
			policy.PermRecordRead, policy.PermRecordCreate, policy.PermRecordUpdate, policy.PermRecordDelete,
			policy.PermViewRead, policy.PermViewManage,
		} {
			mustAllow(t, h.decide(ctx, sub, res, perm))
		}
	}
	appRes := policy.Resource{Type: policy.ResourceApp, ID: app, TenantID: tenant, AppID: app}
	mustAllow(t, h.decide(ctx, sub, appRes, policy.PermAppManage))

	// A second, unrelated app shares nothing with the first.
	otherApp := h.app(tenant, h.user(tenant, "other-owner"))
	mustDeny(t, h.decide(ctx, sub, serviceTableResource(tenant, otherApp, "tbl-1"), policy.PermTableRead), policy.CodePermDenied)
}

// The reader role grants reads only; the editor can write records but not
// delete them.
func TestReaderAndEditorActions(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)

	reader := h.user(tenant, "reader")
	h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemReader), policy.PrincipalUser, reader, policy.BindApp, app)
	readerCtx := h.as(tenant, reader)
	readerSub := h.subject(t, readerCtx)
	res := serviceTableResource(tenant, app, "tbl-1")

	mustAllow(t, h.decide(readerCtx, readerSub, res, policy.PermTableRead))
	mustAllow(t, h.decide(readerCtx, readerSub, res, policy.PermRecordRead))
	mustAllow(t, h.decide(readerCtx, readerSub, res, policy.PermViewRead))
	mustDeny(t, h.decide(readerCtx, readerSub, res, policy.PermRecordCreate), policy.CodePermDenied)
	mustDeny(t, h.decide(readerCtx, readerSub, res, policy.PermViewManage), policy.CodePermDenied)
	// Readers cannot manage roles even though they may read the app.
	roleRes := policy.Resource{Type: policy.ResourceRole, ID: app, TenantID: tenant, AppID: app}
	mustDeny(t, h.decide(readerCtx, readerSub, roleRes, policy.PermRoleManage), policy.CodePermDenied)

	editor := h.user(tenant, "editor")
	h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemEditor), policy.PrincipalUser, editor, policy.BindApp, app)
	editorCtx := h.as(tenant, editor)
	editorSub := h.subject(t, editorCtx)
	mustAllow(t, h.decide(editorCtx, editorSub, res, policy.PermRecordCreate))
	mustAllow(t, h.decide(editorCtx, editorSub, res, policy.PermRecordUpdate))
	mustDeny(t, h.decide(editorCtx, editorSub, res, policy.PermRecordDelete), policy.CodePermDenied)
	mustDeny(t, h.decide(editorCtx, editorSub, res, policy.PermTableDelete), policy.CodePermDenied)
}

// A group binding is inherited by its members and disappears when the member
// leaves, as soon as the authorization change event arrives.
func TestGroupBindingInheritance(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)

	groupID := h.group(tenant, "editors")
	member := h.user(tenant, "member")
	h.join(groupID, member, tenant)
	h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemEditor), policy.PrincipalGroup, groupID, policy.BindApp, app)

	ctx := h.as(tenant, member)
	sub := h.subject(t, ctx)
	if len(sub.GroupIDs) != 1 || sub.GroupIDs[0] != groupID {
		t.Fatalf("subject groups = %v, want [%s]", sub.GroupIDs, groupID)
	}
	res := serviceTableResource(tenant, app, "tbl-1")
	mustAllow(t, h.decide(ctx, sub, res, policy.PermRecordCreate))

	// Identity publishes authz.changed when membership changes; the policy
	// service reacts through the event bus.
	h.leave(groupID, member)
	h.Runtime.Policy.OnEvent(ctx, ports.Event{Kind: policy.EventAuthzChanged, TenantID: tenant})
	sub = h.subject(t, ctx)
	mustDeny(t, h.decide(ctx, sub, res, policy.PermRecordCreate), policy.CodePermDenied)
}

// Decisions never cross a tenant boundary, even when IDs collide.
func TestDecideTenantIsolation(t *testing.T) {
	h := newHarness(t)
	tntA := h.tenant()
	tenantA, ownerA := tntA.TenantID, tntA.UserID
	appA := h.app(tenantA, ownerA)

	tntB := h.tenant()
	tenantB, userB := tntB.TenantID, tntB.UserID
	ctxB := h.as(tenantB, userB)
	subB := h.subject(t, ctxB)

	mustDeny(t, h.decide(ctxB, subB, serviceTableResource(tenantA, appA, "tbl-1"), policy.PermTableRead), policy.CodePermDenied)
	// The same app id inside the outsider's own tenant still has no grant.
	mustDeny(t, h.decide(ctxB, subB, serviceTableResource(tenantB, appA, "tbl-1"), policy.PermTableRead), policy.CodePermDenied)
}

// A scoped role bound to a table drives the readable/writable field sets and
// the merged row predicate that the query layer applies.
func TestDescribeWithScopedRole(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	ownerCtx := h.as(tenant, owner)

	// The table and its fields come from the production data-model path, so the
	// field ownership check runs against the real checker.
	tableID, fields := h.table(tenant, owner, app, "f1", "f2", "f3", "f_creator")

	role, err := h.Runtime.Policy.CreateRole(ownerCtx, app, policy.RoleInput{
		Name:         "own-records",
		Permissions:  map[string][]string{"table": {"read"}, "record": {"read", "create", "update"}},
		RowPredicate: predicateJSON(t, map[string]any{"field": fields["f_creator"], "op": "eq", "value": "u1"}),
		FieldPerms:   predicateJSON(t, map[string]any{fields["f2"]: map[string]any{"read": false, "write": false}}),
	})
	if err != nil {
		t.Fatalf("create role: %v", err)
	}
	if !role.System == false {
		t.Fatalf("custom role marked system: %+v", role)
	}
	member := h.user(tenant, "member")
	h.bind(t, tenant, app, role, policy.PrincipalUser, member, policy.BindTable, tableID)

	ctx := h.as(tenant, member)
	sub := h.subject(t, ctx)
	res := serviceTableResource(tenant, app, tableID)
	desc := h.describe(ctx, sub, res, []string{fields["f1"], fields["f2"], fields["f3"]})
	if !equalStrings(desc.ReadableFields, []string{fields["f1"], fields["f3"]}) {
		t.Fatalf("readable = %v, want the first and third field", desc.ReadableFields)
	}
	if !equalStrings(desc.OmittedFields, []string{fields["f2"]}) {
		t.Fatalf("omitted = %v, want the second field", desc.OmittedFields)
	}
	if !equalStrings(desc.WritableFields, []string{fields["f1"], fields["f3"]}) {
		t.Fatalf("writable = %v, want the first and third field", desc.WritableFields)
	}
	if desc.RowPredicate == nil || desc.RowPredicate["field"] != fields["f_creator"] {
		t.Fatalf("row predicate = %v", desc.RowPredicate)
	}
	if !desc.Can(policy.ResourceTable, policy.ActionRead) || desc.Can(policy.ResourceTable, policy.ActionDelete) {
		t.Fatalf("effective table actions = %v", desc.Actions)
	}

	fieldSets := h.describe(ctx, sub, res, []string{fields["f1"], fields["f2"]})
	if !equalStrings(fieldSets.ReadableFields, []string{fields["f1"]}) {
		t.Fatalf("readable = %v, want only the first field", fieldSets.ReadableFields)
	}
	if !equalStrings(fieldSets.WritableFields, []string{fields["f1"]}) {
		t.Fatalf("writable = %v, want only the first field", fieldSets.WritableFields)
	}
}

// A role without any grant leaves the visitor with an empty description: no
// field is readable, so the response can omit every key.
func TestDescribeWithoutGrants(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	stranger := h.user(tenant, "stranger")

	ctx := h.as(tenant, stranger)
	sub := h.subject(t, ctx)
	desc := h.describe(ctx, sub, serviceTableResource(tenant, app, "tbl-1"), []string{"f1", "f2"})
	if len(desc.Actions) != 0 || len(desc.ReadableFields) != 0 || len(desc.WritableFields) != 0 {
		t.Fatalf("description for an ungranted subject = %+v", desc)
	}
	if !equalStrings(desc.OmittedFields, []string{"f1", "f2"}) {
		t.Fatalf("omitted = %v", desc.OmittedFields)
	}
}

// The route helpers render the same decisions as Decide/Describe.
func TestRouteHelpers(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")
	res := serviceTableResource(tenant, app, "tbl-1")

	sub, err := h.Runtime.Policy.Authorize(h.as(tenant, owner), res, policy.PermTableRead)
	if err != nil {
		t.Fatalf("owner authorize: %v", err)
	}
	if sub.UserID != owner || sub.TenantID != tenant {
		t.Fatalf("authorized subject = %+v", sub)
	}

	if _, err := h.Runtime.Policy.Authorize(h.as(tenant, member), res, policy.PermTableRead); errorCode(err) != policy.CodePermDenied {
		t.Fatalf("member authorize code = %q, want %q", errorCode(err), policy.CodePermDenied)
	}
	if _, err := h.Runtime.Policy.Authorize(context.Background(), res, policy.PermTableRead); errorCode(err) != "auth.token_missing" {
		t.Fatalf("anonymous authorize code = %q", errorCode(err))
	}

	desc, err := h.Runtime.Policy.DescribeFor(h.as(tenant, owner), res, []string{"f1", "f2"})
	if err != nil {
		t.Fatalf("describe for owner: %v", err)
	}
	if !equalStrings(desc.ReadableFields, []string{"f1", "f2"}) || !desc.Can(policy.ResourceTable, policy.ActionRead) {
		t.Fatalf("owner description = %+v", desc)
	}
}
