package policy_test

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// openAPIDoc loads the API contract once per test.
func openAPIDoc(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../docs/api/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	return doc
}

func digPath(t *testing.T, root any, path ...string) any {
	t.Helper()
	current := root
	for _, key := range path {
		m, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not an object (got %T)", path, key, current)
		}
		next, ok := m[key]
		if !ok {
			t.Fatalf("path %v: key %q is missing", path, key)
		}
		current = next
	}
	return current
}

func stringSlice(t *testing.T, node any) []string {
	t.Helper()
	items, ok := node.([]any)
	if !ok {
		t.Fatalf("enum is %T, want list", node)
	}
	out := make([]string, 0, len(items))
	for _, v := range items {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// Every mounted role and binding endpoint is documented under /v1 paths, and
// the Role/RoleBinding schemas describe the M1 fields.
func TestOpenAPIPolicyContract(t *testing.T) {
	doc := openAPIDoc(t)
	paths := digPath(t, doc, "paths").(map[string]any)

	mounted := map[string][]string{
		"/apps/{app_id}/roles":                      {"get", "post"},
		"/apps/{app_id}/roles/{role_id}":            {"get", "patch", "delete"},
		"/apps/{app_id}/role-bindings":              {"get", "post"},
		"/apps/{app_id}/role-bindings/{binding_id}": {"delete"},
	}
	for path, methods := range mounted {
		node, ok := paths[path]
		if !ok {
			t.Fatalf("openapi is missing documented path %q", path)
		}
		for _, method := range methods {
			if _, ok := node.(map[string]any)[method]; !ok {
				t.Fatalf("openapi path %q is missing method %q", path, method)
			}
		}
	}

	roleShape, ok := digPath(t, doc, "components", "schemas", "Role", "properties").(map[string]any)
	if !ok {
		t.Fatal("Role schema has no properties")
	}
	for _, field := range []string{"id", "app_id", "name", "system", "permissions", "row_predicate", "field_perms"} {
		if _, ok := roleShape[field]; !ok {
			t.Fatalf("Role schema is missing %q", field)
		}
	}

	bindingShape, ok := digPath(t, doc, "components", "schemas", "RoleBinding", "properties").(map[string]any)
	if !ok {
		t.Fatal("RoleBinding schema has no properties")
	}
	for _, field := range []string{"id", "role_id", "principal_type", "principal_id", "resource_type", "resource_id"} {
		if _, ok := bindingShape[field]; !ok {
			t.Fatalf("RoleBinding schema is missing %q", field)
		}
	}
	principals := stringSlice(t, digPath(t, bindingShape, "principal_type", "enum"))
	if len(principals) != 2 || !contains(principals, "user") || !contains(principals, "group") {
		t.Fatalf("RoleBinding.principal_type enum = %v", principals)
	}
	resources := stringSlice(t, digPath(t, bindingShape, "resource_type", "enum"))
	if !contains(resources, "app") || !contains(resources, "table") {
		t.Fatalf("RoleBinding.resource_type enum = %v", resources)
	}
}
