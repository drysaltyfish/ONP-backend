package identity_test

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

func dig(t *testing.T, root any, path ...string) any {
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

func enumOf(t *testing.T, node any) []string {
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

func TestOpenAPIIdentityContract(t *testing.T) {
	doc := openAPIDoc(t)

	// Every mounted identity endpoint is documented.
	for _, path := range []string{
		"/auth/login", "/auth/refresh", "/auth/logout", "/auth/me",
		"/tenants", "/tenants/{tenant_id}",
		"/users", "/users/{user_id}", "/users/{user_id}/password-reset",
		"/groups", "/groups/{group_id}", "/groups/{group_id}/members",
	} {
		if _, ok := dig(t, doc, "paths").(map[string]any)[path]; !ok {
			t.Fatalf("openapi is missing documented path %q", path)
		}
	}

	// Login documents the 423 lock response with Retry-After.
	locked := dig(t, doc, "paths", "/auth/login", "post", "responses", "423")
	ref, _ := locked.(map[string]any)["$ref"].(string)
	if ref != "#/components/responses/Locked" {
		t.Fatalf("login 423 = %v, want the Locked response", locked)
	}
	header := dig(t, doc, "components", "responses", "Locked", "headers", "Retry-After")
	if dig(t, header, "schema", "type") != "integer" {
		t.Fatalf("Retry-After schema = %v", header)
	}

	// Platform administrators have no tenant, so User.tenant_id is nullable.
	if got := dig(t, doc, "components", "schemas", "User", "properties", "tenant_id", "nullable"); got != true {
		t.Fatalf("User.tenant_id nullable = %v, want true", got)
	}
	if got := dig(t, doc, "paths", "/auth/me", "get", "responses", "200",
		"content", "application/json", "schema", "properties", "tenant_id", "nullable"); got != true {
		t.Fatalf("/auth/me tenant_id nullable = %v, want true", got)
	}
	meScopes := dig(t, doc, "paths", "/auth/me", "get", "responses", "200",
		"content", "application/json", "schema", "properties", "scopes", "items", "enum")
	if got := enumOf(t, meScopes); len(got) != 3 {
		t.Fatalf("/auth/me scopes enum = %v", got)
	}

	// Tenant administrators may PATCH scopes, but only tenant-level scopes.
	scopes := dig(t, doc, "paths", "/users/{user_id}", "patch", "requestBody", "content",
		"application/json", "schema", "properties", "scopes", "items", "enum")
	if got := enumOf(t, scopes); len(got) != 2 || got[0] != "tenant_admin" || got[1] != "member" {
		t.Fatalf("users PATCH scopes enum = %v, want [tenant_admin member]", got)
	}

	// Reserved limit overrides answer 422 in this slice.
	if _, ok := dig(t, doc, "paths", "/tenants/{tenant_id}", "patch", "responses").(map[string]any)["422"]; !ok {
		t.Fatal("tenant PATCH must document 422 for reserved limit overrides")
	}

	// The error envelope shape is part of the contract.
	required := dig(t, doc, "components", "schemas", "ErrorResponse", "properties", "error", "required")
	if got := enumOf(t, required); len(got) != 3 || got[0] != "code" || got[1] != "message" || got[2] != "request_id" {
		t.Fatalf("ErrorResponse required = %v", got)
	}
}
