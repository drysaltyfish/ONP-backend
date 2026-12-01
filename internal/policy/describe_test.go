package policy_test

import (
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/policy"
)

func boolPtr(v bool) *bool { return &v }

func scopedGrant(tableID string, p policy.PrincipalType, id string, perms policy.Permissions, predicate map[string]any, fields policy.FieldPerms) policy.Grant {
	g := tableGrant(tableID, p, id, perms)
	g.RowPredicate = predicate
	g.FieldPerms = fields
	return g
}

func creatorPredicate() map[string]any {
	return map[string]any{"field": "f_creator", "op": "eq", "value": "u1"}
}

func regionPredicate(region string) map[string]any {
	return map[string]any{"field": "f_region", "op": "eq", "value": region}
}

func equalFieldSets(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// An unscoped role grants every candidate field and no row restriction.
func TestDescribeGrantsDefaults(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	reader := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemReader))
	desc := policy.DescribeGrants([]policy.Grant{reader}, sub, res, []string{"f1", "f2", "f3"})

	if !equalFieldSets(desc.ReadableFields, []string{"f1", "f2", "f3"}) {
		t.Fatalf("readable = %v", desc.ReadableFields)
	}
	if len(desc.WritableFields) != 0 {
		t.Fatalf("writable = %v, want none for a reader", desc.WritableFields)
	}
	if len(desc.OmittedFields) != 0 {
		t.Fatalf("omitted = %v", desc.OmittedFields)
	}
	if desc.RowPredicate != nil {
		t.Fatalf("row predicate = %v, want nil for an unrestricted role", desc.RowPredicate)
	}
	if !desc.Can(policy.ResourceTable, policy.ActionRead) {
		t.Fatal("reader description must grant table:read")
	}
	if desc.Can(policy.ResourceRecord, policy.ActionCreate) {
		t.Fatal("reader description must not grant record:create")
	}
}

// Explicit false removes only that role's grant: the field is still readable
// when another role grants it.
func TestDescribeGrantsFieldUnion(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	restricted := scopedGrant("tbl1", policy.PrincipalUser, "u1",
		policy.SystemRolePermissions(policy.SystemEditor), nil,
		policy.FieldPerms{"f2": {Read: boolPtr(false)}, "f3": {Write: boolPtr(false)}})

	desc := policy.DescribeGrants([]policy.Grant{restricted}, sub, res, []string{"f1", "f2", "f3"})
	if !equalFieldSets(desc.ReadableFields, []string{"f1", "f3"}) {
		t.Fatalf("readable = %v", desc.ReadableFields)
	}
	if !equalFieldSets(desc.OmittedFields, []string{"f2"}) {
		t.Fatalf("omitted = %v", desc.OmittedFields)
	}
	if !equalFieldSets(desc.WritableFields, []string{"f1", "f2"}) {
		t.Fatalf("writable = %v", desc.WritableFields)
	}

	// A second role without restrictions restores f2: false is role-local.
	reader := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemReader))
	desc = policy.DescribeGrants([]policy.Grant{restricted, reader}, sub, res, []string{"f1", "f2", "f3"})
	if !equalFieldSets(desc.ReadableFields, []string{"f1", "f2", "f3"}) {
		t.Fatalf("readable with a second role = %v", desc.ReadableFields)
	}
	if len(desc.OmittedFields) != 0 {
		t.Fatalf("omitted with a second role = %v", desc.OmittedFields)
	}
}

// Row predicates of read-granting roles are ORed; an unrestricted role
// dominates the union and a non-reader predicate is ignored.
func TestDescribeGrantsPredicateOR(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	editor := policy.SystemRolePermissions(policy.SystemEditor)

	a := scopedGrant("tbl1", policy.PrincipalUser, "u1", editor, creatorPredicate(), nil)
	b := scopedGrant("tbl1", policy.PrincipalGroup, "g1", editor, regionPredicate("north"), nil)
	sub.GroupIDs = []string{"g1"}

	desc := policy.DescribeGrants([]policy.Grant{a, b}, sub, res, nil)
	raw, err := json.Marshal(desc.RowPredicate)
	if err != nil {
		t.Fatalf("marshal predicate: %v", err)
	}
	var decoded struct {
		Or []map[string]any `json:"or"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("predicate is not an or-group: %s", raw)
	}
	if len(decoded.Or) != 2 {
		t.Fatalf("predicate = %s, want two OR branches", raw)
	}
	if decoded.Or[0]["field"] != "f_creator" || decoded.Or[1]["field"] != "f_region" {
		t.Fatalf("predicate branches = %s", raw)
	}

	// An unrestricted reader makes the union unrestricted.
	unrestricted := tableGrant("tbl1", policy.PrincipalGroup, "g1", editor)
	desc = policy.DescribeGrants([]policy.Grant{a, unrestricted}, sub, res, nil)
	if desc.RowPredicate != nil {
		t.Fatalf("predicate = %v, want nil when any reader is unrestricted", desc.RowPredicate)
	}

	// A role that cannot read does not contribute its predicate.
	creator := policy.Permissions{policy.ResourceRecord: {policy.ActionCreate}}
	onlyCreator := scopedGrant("tbl1", policy.PrincipalUser, "u1", creator, creatorPredicate(), nil)
	desc = policy.DescribeGrants([]policy.Grant{onlyCreator}, sub, res, nil)
	if desc.RowPredicate != nil {
		t.Fatalf("predicate = %v, want nil for a write-only role", desc.RowPredicate)
	}
}

// Tenant isolation short-circuits to an empty description.
func TestDescribeGrantsForeignTenant(t *testing.T) {
	sub := policy.Subject{TenantID: "t2", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	owner := appGrant("app1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemOwner))
	desc := policy.DescribeGrants([]policy.Grant{owner}, sub, res, []string{"f1"})
	if len(desc.Actions) != 0 || len(desc.ReadableFields) != 0 {
		t.Fatalf("foreign description = %+v, want empty", desc)
	}
	if !equalFieldSets(desc.OmittedFields, []string{"f1"}) {
		t.Fatalf("omitted = %v", desc.OmittedFields)
	}
}

// The field-level question has one interface: DescribeGrants reports the
// readable and writable sets, and a restricted field is in neither. A view
// binding and a subject without grants contribute nothing.
func TestDescribeGrantsFieldSets(t *testing.T) {
	sub := policy.Subject{TenantID: "t1", UserID: "u1"}
	res := tableResource("t1", "app1", "tbl1")
	restricted := scopedGrant("tbl1", policy.PrincipalUser, "u1",
		policy.SystemRolePermissions(policy.SystemEditor), nil,
		policy.FieldPerms{"secret": {Read: boolPtr(false), Write: boolPtr(false)}})

	desc := policy.DescribeGrants([]policy.Grant{restricted}, sub, res, []string{"name", "secret"})
	if !equalFieldSets(desc.ReadableFields, []string{"name"}) {
		t.Fatalf("readable = %v, want only name", desc.ReadableFields)
	}
	if !equalFieldSets(desc.WritableFields, []string{"name"}) {
		t.Fatalf("writable = %v, want only name", desc.WritableFields)
	}
	if !equalFieldSets(desc.OmittedFields, []string{"secret"}) {
		t.Fatalf("omitted = %v, want the restricted field", desc.OmittedFields)
	}

	reader := tableGrant("tbl1", policy.PrincipalUser, "u1", policy.SystemRolePermissions(policy.SystemReader))
	desc = policy.DescribeGrants([]policy.Grant{reader}, sub, res, []string{"name"})
	if !equalFieldSets(desc.ReadableFields, []string{"name"}) || len(desc.WritableFields) != 0 {
		t.Fatalf("reader sets = readable %v / writable %v, want read-only",
			desc.ReadableFields, desc.WritableFields)
	}

	if desc := policy.DescribeGrants(nil, sub, res, []string{"name"}); len(desc.ReadableFields) != 0 {
		t.Fatalf("readable without grants = %v, want none", desc.ReadableFields)
	}
}
