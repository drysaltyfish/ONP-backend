package policy_test

import (
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected a typed error, got %v", err)
	}
	if e.Code != code {
		t.Fatalf("code = %q, want %q (message %q)", e.Code, code, e.Message)
	}
}

func TestValidateRoleName(t *testing.T) {
	if err := policy.ValidateRoleName(" 审计员 "); err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}
	requireCode(t, policy.ValidateRoleName("   "), "validation.invalid")
	long := ""
	for i := 0; i < policy.MaxRoleNameLength+1; i++ {
		long += "字"
	}
	requireCode(t, policy.ValidateRoleName(long), "validation.invalid")
}

func predicateJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal predicate: %v", err)
	}
	return raw
}

func TestParsePredicate(t *testing.T) {
	valid := []any{
		map[string]any{"field": "f1", "op": "eq", "value": "x"},
		map[string]any{"and": []any{
			map[string]any{"field": "f1", "op": "eq", "value": "x"},
			map[string]any{"not": map[string]any{"field": "f2", "op": "is_empty"}},
		}},
		map[string]any{"or": []any{map[string]any{"field": "f1", "op": "gt", "value": 3}}},
	}
	for _, in := range valid {
		if _, err := policy.ParsePredicate(predicateJSON(t, in)); err != nil {
			t.Fatalf("valid predicate %v rejected: %v", in, err)
		}
	}
	if p, err := policy.ParsePredicate(nil); err != nil || p != nil {
		t.Fatalf("absent predicate = %v, %v; want nil, nil", p, err)
	}

	invalid := []any{
		"plain string",
		[]any{map[string]any{"field": "f1", "op": "eq"}},
		map[string]any{"nope": "x"},
		map[string]any{"and": "not-a-list"},
		map[string]any{"and": []any{}, "field": "f1"},
		map[string]any{"field": "", "op": "eq"},
		map[string]any{"field": "f1"},
	}
	for _, in := range invalid {
		_, err := policy.ParsePredicate(predicateJSON(t, in))
		requireCode(t, err, "validation.invalid")
	}

	// Depth is bounded by the DSL contract.
	deep := any(map[string]any{"field": "f1", "op": "eq", "value": 1})
	for i := 0; i < policy.MaxPredicateDepth+1; i++ {
		deep = map[string]any{"and": []any{deep}}
	}
	_, err := policy.ParsePredicate(predicateJSON(t, deep))
	requireCode(t, err, "validation.invalid")
}

func TestParseFieldPerms(t *testing.T) {
	perms, err := policy.ParseFieldPerms(predicateJSON(t, map[string]any{
		"f1": map[string]any{"read": false},
		"f2": map[string]any{"write": true},
	}))
	if err != nil {
		t.Fatalf("valid field perms rejected: %v", err)
	}
	if len(perms) != 2 || perms["f1"].Read == nil || *perms["f1"].Read != false {
		t.Fatalf("parsed field perms = %v", perms)
	}

	for _, in := range []any{
		map[string]any{"": map[string]any{"read": false}},
		map[string]any{"f1": "false"},
		map[string]any{"f1": map[string]any{"read": "no"}},
	} {
		_, err := policy.ParseFieldPerms(predicateJSON(t, in))
		requireCode(t, err, "validation.invalid")
	}
}

func TestReferencedFields(t *testing.T) {
	predicate := map[string]any{"and": []any{
		map[string]any{"field": "f1", "op": "eq", "value": 1},
		map[string]any{"or": []any{
			map[string]any{"field": "f2", "op": "eq", "value": 2},
			map[string]any{"field": "f1", "op": "neq", "value": 3},
		}},
	}}
	fields := policy.ReferencedFields(predicate, policy.FieldPerms{"f3": {Read: boolPtr(false)}})
	if !equalStrings(fields, []string{"f1", "f2", "f3"}) {
		t.Fatalf("referenced fields = %v, want [f1 f2 f3]", fields)
	}
	if got := policy.ReferencedFields(nil, nil); len(got) != 0 {
		t.Fatalf("empty referenced fields = %v", got)
	}
}

func TestValidateBindingForRole(t *testing.T) {
	scoped := policy.Role{ID: "role1", Name: "scoped", RowPredicate: creatorPredicate()}
	plain := policy.Role{ID: "role2", Name: "plain"}

	base := policy.RoleBinding{RoleID: "role2", PrincipalType: policy.PrincipalUser, PrincipalID: "u1", ResourceType: policy.BindApp, ResourceID: "app1"}
	if err := policy.ValidateBindingForRole(plain, base); err != nil {
		t.Fatalf("valid app binding rejected: %v", err)
	}

	// A view binding is the M2 level: it may only grant view actions and never
	// carries a row predicate or field permissions (D2.6).
	viewOnly := policy.Role{ID: "role3", Name: "viewer",
		Permissions: policy.Permissions{policy.ResourceView: {policy.ActionRead}}}
	view := base
	view.RoleID = "role3"
	view.ResourceType = policy.BindView
	view.ResourceID = "view1"
	if err := policy.ValidateBindingForRole(viewOnly, view); err != nil {
		t.Fatalf("view binding rejected: %v", err)
	}

	// The reader role also carries table and record actions, so it cannot be
	// bound to a view: that would widen records through a view binding.
	reader := policy.Role{ID: "role4", Name: "reader", Permissions: policy.Permissions{
		policy.ResourceTable:  {policy.ActionRead},
		policy.ResourceRecord: {policy.ActionRead},
	}}
	viewReader := view
	viewReader.RoleID = "role4"
	requireCode(t, policy.ValidateBindingForRole(reader, viewReader), "validation.permission_scope")

	// A scoped role (row predicate or field permissions) never binds to a view.
	viewScoped := view
	viewScoped.RoleID = "role1"
	requireCode(t, policy.ValidateBindingForRole(scoped, viewScoped), "validation.permission_scope")

	dashboard := base
	dashboard.ResourceType = "dashboard"
	requireCode(t, policy.ValidateBindingForRole(plain, dashboard), "validation.unsupported_resource_type")

	scopedApp := base
	scopedApp.RoleID = "role1"
	requireCode(t, policy.ValidateBindingForRole(scoped, scopedApp), "validation.permission_scope")

	scopedTable := scopedApp
	scopedTable.ResourceType = policy.BindTable
	if err := policy.ValidateBindingForRole(scoped, scopedTable); err != nil {
		t.Fatalf("scoped table binding rejected: %v", err)
	}

	badPrincipal := base
	badPrincipal.PrincipalType = "robot"
	requireCode(t, policy.ValidateBindingForRole(plain, badPrincipal), "validation.invalid")

	missingID := base
	missingID.PrincipalID = ""
	requireCode(t, policy.ValidateBindingForRole(plain, missingID), "validation.invalid")

	missingResource := base
	missingResource.ResourceID = ""
	requireCode(t, policy.ValidateBindingForRole(plain, missingResource), "validation.invalid")
}
