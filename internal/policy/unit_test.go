package policy_test

import (
	"sort"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

func actionNames(in []policy.Action) []string {
	out := make([]string, 0, len(in))
	for _, a := range in {
		out = append(out, string(a))
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The registry is the single source of truth for what a role may declare.
func TestActionRegistry(t *testing.T) {
	want := map[policy.ResourceType][]string{
		policy.ResourceApp:    {"manage", "read"},
		policy.ResourceTable:  {"comment:create", "comment:manage", "create", "delete", "manage", "read", "update"},
		policy.ResourceView:   {"manage", "read"},
		policy.ResourceRecord: {"create", "delete", "read", "update"},
		policy.ResourceRole:   {"manage"},
	}
	for rt, actions := range want {
		if got := actionNames(policy.RegisteredActions(rt)); !equalStrings(got, actions) {
			t.Fatalf("registered actions for %q = %v, want %v", rt, got, actions)
		}
	}

	for _, tc := range []struct {
		rt     policy.ResourceType
		a      policy.Action
		accept bool
	}{
		{policy.ResourceApp, policy.ActionManage, true},
		{policy.ResourceApp, policy.ActionCreate, false},
		{policy.ResourceTable, policy.ActionDelete, true},
		{policy.ResourceView, policy.ActionUpdate, false},
		{policy.ResourceRecord, policy.ActionManage, true},
		{policy.ResourceRecord, policy.ActionUpdate, true},
		{policy.ResourceRole, policy.ActionRead, false},
		// Comments are a table action family, not a resource family of their
		// own: a record never declares comment:create.
		{policy.ResourceTable, policy.ActionCommentCreate, true},
		{policy.ResourceTable, policy.ActionCommentManage, true},
		{policy.ResourceRecord, policy.ActionCommentCreate, false},
	} {
		if got := policy.IsRegistered(tc.rt, tc.a); got != tc.accept {
			t.Fatalf("IsRegistered(%s, %s) = %v, want %v", tc.rt, tc.a, got, tc.accept)
		}
	}
}

func TestManageImpliesAllActions(t *testing.T) {
	for _, rt := range []policy.ResourceType{policy.ResourceApp, policy.ResourceTable, policy.ResourceView, policy.ResourceRecord, policy.ResourceRole} {
		got := policy.ImpliedActions(rt, []policy.Action{policy.ActionManage})
		want := actionNames(policy.RegisteredActions(rt))
		if !equalStrings(actionNames(got), want) {
			t.Fatalf("manage on %q implies %v, want %v", rt, actionNames(got), want)
		}
	}
}

// The four seeded system roles must match the specification exactly. The
// specification describes effective action sets, so manage is expanded first.
func TestSystemRoleDefinitions(t *testing.T) {
	cases := []struct {
		name string
		perm policy.Permissions
		want map[string][]string
	}{
		{"owner", policy.SystemRolePermissions(policy.SystemOwner), map[string][]string{
			"app":    {"manage", "read"},
			"table":  {"comment:create", "comment:manage", "create", "delete", "manage", "read", "update"},
			"view":   {"manage", "read"},
			"record": {"create", "delete", "read", "update"},
			"role":   {"manage"},
		}},
		{"admin", policy.SystemRolePermissions(policy.SystemAdmin), map[string][]string{
			"app":    {"read"},
			"table":  {"comment:create", "comment:manage", "create", "delete", "manage", "read", "update"},
			"view":   {"manage", "read"},
			"record": {"create", "delete", "read", "update"},
			"role":   {"manage"},
		}},
		{"editor", policy.SystemRolePermissions(policy.SystemEditor), map[string][]string{
			"app":    {"read"},
			"table":  {"comment:create", "comment:manage", "create", "read", "update"},
			"view":   {"manage", "read"},
			"record": {"create", "read", "update"},
		}},
		{"reader", policy.SystemRolePermissions(policy.SystemReader), map[string][]string{
			"app":    {"read"},
			"table":  {"comment:create", "read"},
			"view":   {"read"},
			"record": {"read"},
		}},
	}
	for _, tc := range cases {
		effective := policy.Permissions{}
		for rt, actions := range tc.perm {
			effective[rt] = policy.ImpliedActions(rt, actions)
		}
		if len(effective) != len(tc.want) {
			t.Fatalf("%s effective permissions = %v, want %v", tc.name, effective, tc.want)
		}
		for rt, actions := range tc.want {
			got := actionNames(effective[policy.ResourceType(rt)])
			if !equalStrings(got, actions) {
				t.Fatalf("%s role %q actions = %v, want %v", tc.name, rt, got, actions)
			}
		}
	}

	for _, r := range []policy.SystemRole{policy.SystemOwner, policy.SystemAdmin, policy.SystemEditor, policy.SystemReader} {
		if policy.SystemRoleName(r) == "" {
			t.Fatalf("system role %q has no display name", r)
		}
	}
}

// Custom roles may only declare registered actions; unknown types and actions
// are rejected with field-level validation errors.
func TestValidatePermissions(t *testing.T) {
	good, err := policy.ParsePermissions(map[string][]string{
		"table":  {"read", "create"},
		"record": {"read"},
	})
	if err != nil {
		t.Fatalf("valid permissions rejected: %v", err)
	}
	if got := actionNames(good[policy.ResourceTable]); !equalStrings(got, []string{"create", "read"}) {
		t.Fatalf("parsed table actions = %v", got)
	}

	for _, tc := range []struct {
		name string
		in   map[string][]string
	}{
		{"unknown resource", map[string][]string{"dashboard": {"read"}}},
		{"unknown action", map[string][]string{"table": {"explode"}}},
		{"action not on type", map[string][]string{"record": {"explode"}}},
		{"empty action", map[string][]string{"table": {""}}},
	} {
		_, err := policy.ParsePermissions(tc.in)
		if err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		}
		if e, ok := errs.As(err); !ok || e.Code != "validation.invalid" {
			t.Fatalf("%s: got %v, want validation.invalid", tc.name, err)
		}
	}
}

// Comments are a table action family: comment:create and comment:manage are
// declared on the table resource, manage implies both, and a custom role may
// name them explicitly. Comment is not a binding resource type, so there is no
// separate family to declare them on.
func TestCommentActionsAreTableActions(t *testing.T) {
	if got := policy.PermTableCommentCreate.String(); got != "table:comment:create" {
		t.Fatalf("comment create permission = %q", got)
	}
	if got := policy.PermTableCommentManage.String(); got != "table:comment:manage" {
		t.Fatalf("comment manage permission = %q", got)
	}

	implied := actionNames(policy.ImpliedActions(policy.ResourceTable,
		[]policy.Action{policy.ActionManage}))
	if !containsName(implied, "comment:create") || !containsName(implied, "comment:manage") {
		t.Fatalf("manage does not imply the comment actions: %v", implied)
	}
	// manage on another family never reaches the table comment actions.
	viewImplied := actionNames(policy.ImpliedActions(policy.ResourceView,
		[]policy.Action{policy.ActionManage}))
	if containsName(viewImplied, "comment:create") || containsName(viewImplied, "comment:manage") {
		t.Fatalf("view manage leaks the table comment actions: %v", viewImplied)
	}

	parsed, err := policy.ParsePermissions(map[string][]string{
		"table": {"read", "comment:create", "comment:manage"},
	})
	if err != nil {
		t.Fatalf("comment actions are not declarable: %v", err)
	}
	if got := actionNames(parsed[policy.ResourceTable]); !equalStrings(got,
		[]string{"comment:create", "comment:manage", "read"}) {
		t.Fatalf("parsed table actions = %v", got)
	}
	// A role that names only comment:create cannot manage comments.
	createOnly, err := policy.ParsePermissions(map[string][]string{"table": {"comment:create"}})
	if err != nil {
		t.Fatalf("comment:create alone is not declarable: %v", err)
	}
	if containsName(actionNames(createOnly[policy.ResourceTable]), "comment:manage") {
		t.Fatalf("comment:create implies comment:manage: %v", createOnly)
	}
}

// containsName reports whether names holds want.
func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}
