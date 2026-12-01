package app_test

import (
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/app"
	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/comments"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/io"
	"github.com/bitnp/onp-backend/internal/notifications"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/search"
	"github.com/bitnp/onp-backend/internal/views"
)

// routeTable reads the production route table with zero-value services:
// Routes only builds method values, so the table is readable without a
// database or a started service. The table is the single source of truth for
// the chi registrations and for the public-path predicate, which is what makes
// it worth asserting on directly.
func routeTable(t *testing.T) httpx.Routes {
	t.Helper()
	rt := &app.Runtime{
		Identity:      new(identity.Service),
		Policy:        new(policy.Service),
		Data:          new(data.Service),
		Records:       new(records.Service),
		Query:         new(query.Service),
		Views:         new(views.Service),
		Comments:      new(comments.Service),
		Notifications: new(notifications.Service),
		Collab:        new(collab.Service),
		Config:        new(configsvc.Service),
		Audit:         new(audit.Service),
		Jobs:          new(jobs.Service),
		Search:        new(search.Service),
		IO:            new(io.Service),
		// The asynchronous audit export is its own endpoint set so the audit
		// slice keeps the job framework optional; the table still describes it.
		AuditExport: new(audit.AsyncExport),
	}
	return rt.Routes()
}

// TestRouteTableKeepsEveryOperationOfTheHandWrittenMounts is the refactor's
// equivalence check. The expectation below is the method+path list dumped from
// chi after the last hand-written Mount registration (81 operations, all under
// /v1, GET /v1/collab included). The three list roots that used to be
// registered as Route("/x") + Get("/") appear in their canonical form without
// a trailing slash: that spelling is now the only one the router accepts.
//
// Adding, removing or renaming a route is a deliberate act: update the table
// below together with the slice's Routes().
func TestRouteTableKeepsEveryOperationOfTheHandWrittenMounts(t *testing.T) {
	want := []string{
		"DELETE /apps/{app_id}",
		"DELETE /apps/{app_id}/role-bindings/{binding_id}",
		"DELETE /apps/{app_id}/roles/{role_id}",
		"DELETE /comments/{comment_id}",
		"DELETE /groups/{group_id}",
		"DELETE /groups/{group_id}/members",
		"DELETE /tables/{table_id}",
		"DELETE /tables/{table_id}/fields/{field_id}",
		"DELETE /tables/{table_id}/records/{record_id}",
		"DELETE /views/{view_id}",
		"DELETE /views/{view_id}/sharing/tokens/{token_id}",
		"GET /admin/alerts",
		"GET /admin/audit",
		"GET /admin/audit/export",
		"GET /admin/config",
		"GET /admin/config/versions",
		"GET /admin/features",
		"GET /admin/limits",
		"GET /admin/tenants/{tenant_id}/config",
		"GET /admin/usage",
		"GET /apps",
		"GET /artifacts/{artifact_id}/content",
		"GET /apps/{app_id}",
		"GET /apps/{app_id}/role-bindings",
		"GET /apps/{app_id}/roles",
		"GET /apps/{app_id}/roles/{role_id}",
		"GET /apps/{app_id}/tables",
		"GET /auth/me",
		"GET /collab",
		"GET /groups",
		"GET /groups/{group_id}",
		"GET /groups/{group_id}/members",
		"GET /imports/{import_id}",
		"GET /jobs/{job_id}",
		"GET /notifications",
		"GET /records/{record_id}/history",
		"GET /tables/{table_id}",
		"GET /tables/{table_id}/fields",
		"GET /tables/{table_id}/history",
		"GET /tables/{table_id}/imports",
		"GET /tables/{table_id}/records",
		"GET /tables/{table_id}/records:search",
		"GET /tables/{table_id}/records/{record_id}",
		"GET /tables/{table_id}/views",
		"GET /tenants",
		"GET /tenants/{tenant_id}",
		"GET /users",
		"GET /users/{user_id}",
		"GET /views/{view_id}",
		"GET /views/{view_id}/form",
		"GET /records/{record_id}/comments",
		"GET /views/{view_id}/records",
		"GET /views/{view_id}/sharing",
		"GET /shared/views/{token}/records",
		"GET /exports/{export_id}",
		"GET /tables/{table_id}/exports",
		"PATCH /apps/{app_id}",
		"PATCH /apps/{app_id}/roles/{role_id}",
		"PATCH /comments/{comment_id}",
		"PATCH /groups/{group_id}",
		"PATCH /tables/{table_id}",
		"PATCH /tables/{table_id}/fields/{field_id}",
		"PATCH /tables/{table_id}/records/{record_id}",
		"PATCH /tenants/{tenant_id}",
		"PATCH /users/{user_id}",
		"PATCH /views/{view_id}",
		"PATCH /views/{view_id}/form",
		"PATCH /views/{view_id}/sharing",
		"POST /admin/alerts/{alert_id}:ack",
		"POST /admin/audit/exports",
		"POST /admin/config:rollback",
		"POST /admin/search:reindex",
		"POST /apps",
		"POST /apps/{app_id}/restore",
		"POST /apps/{app_id}/role-bindings",
		"POST /apps/{app_id}/roles",
		"POST /apps/{app_id}/tables",
		"POST /auth/login",
		"POST /auth/logout",
		"POST /auth/refresh",
		"POST /groups",
		"POST /groups/{group_id}/members",
		"POST /jobs/{job_id}/cancel",
		"POST /jobs/{job_id}/retry",
		"POST /notifications:read",
		"POST /tables/{table_id}/fields",
		"POST /tables/{table_id}/exports",
		"POST /tables/{table_id}/imports",
		"POST /tables/{table_id}/fields/reorder",
		"POST /tables/{table_id}/fields/{field_id}/restore",
		"POST /tables/{table_id}/records",
		"POST /tables/{table_id}/records/{record_id}/restore",
		"POST /records/{record_id}/comments",
		"POST /records/{record_id}/history:restore",
		"POST /tables/{table_id}/history:restore",
		"POST /tables/{table_id}/records:aggregate",
		"POST /tables/{table_id}/records:batchCreate",
		"POST /tables/{table_id}/records:batchDelete",
		"POST /tables/{table_id}/records:batchUpdate",
		"POST /tables/{table_id}/records:query",
		"POST /tables/{table_id}/records:validate",
		"POST /tables/{table_id}/restore",
		"POST /tables/{table_id}/views",
		"POST /tenants",
		"POST /users",
		"POST /users/{user_id}/password-reset",
		"POST /views/{view_id}/duplicate",
		"POST /views/{view_id}/sharing/tokens",
		"PUT /admin/config",
		"PUT /admin/features",
		"PUT /admin/limits",
		"PUT /admin/tenants/{tenant_id}/config",
	}
	routes := routeTable(t)
	got := make([]string, 0, len(routes))
	for _, route := range routes {
		got = append(got, route.Method+" "+route.Path)
	}
	sort.Strings(got)
	sort.Strings(want)

	if len(got) != len(want) {
		t.Fatalf("route table has %d operations, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("route table differs from the pre-refactor mounts at row %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

// TestRouteTableIsWellFormed keeps the table usable as the single source of
// truth: no empty field, no duplicate method+path pair, nothing that bypasses
// the /v1 prefix.
func TestRouteTableIsWellFormed(t *testing.T) {
	routes := routeTable(t)
	seen := make(map[string]struct{}, len(routes))
	for _, route := range routes {
		if route.Method == "" {
			t.Fatalf("route %q has no method", route.Path)
		}
		if route.Path == "" {
			t.Fatalf("route %s has no path", route.Method)
		}
		if route.Handler == nil {
			t.Fatalf("route %s %s has no handler", route.Method, route.Path)
		}
		if !strings.HasPrefix(route.Path, "/") {
			t.Fatalf("route %s path %q must start with /", route.Method, route.Path)
		}
		if route.Path == httpx.APIPrefix || strings.HasPrefix(route.Path, httpx.APIPrefix+"/") {
			t.Fatalf("route %s path %q must be relative to %s", route.Method, route.Path, httpx.APIPrefix)
		}
		key := route.Method + " " + route.Path
		if _, ok := seen[key]; ok {
			t.Fatalf("duplicate route %s", key)
		}
		seen[key] = struct{}{}
	}
	if err := routes.Validate(); err != nil {
		t.Fatalf("the production route table does not validate: %v", err)
	}
}

// TestPublicRoutesAreExactlyTheAuthNoneSet locks the authentication boundary:
// the middleware skips bearer authentication for exactly three operations, the
// two identity credential endpoints and the collaboration handshake, which
// authenticates itself.
func TestPublicRoutesAreExactlyTheAuthNoneSet(t *testing.T) {
	want := []string{
		"GET " + httpx.APIPrefix + "/collab",
		"POST " + httpx.APIPrefix + "/auth/login",
		"POST " + httpx.APIPrefix + "/auth/refresh",
	}
	routes := routeTable(t)
	var got []string
	for _, route := range routes {
		if route.Auth == httpx.AuthNone {
			got = append(got, route.Method+" "+route.RequestPath())
		}
	}
	sort.Strings(got)
	if len(got) != len(want) {
		t.Fatalf("route table declares %d public operations, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("public operations differ: got %v, want %v", got, want)
		}
	}

	// The predicate the server's authentication middleware calls must agree
	// with the table, and must be method-sensitive: the same path under
	// another method stays private.
	public := routes.PublicPaths()
	for _, route := range routes {
		req := httptest.NewRequest(route.Method, route.RequestPath(), nil)
		if isPublic := public(req); isPublic != (route.Auth == httpx.AuthNone) {
			t.Errorf("public(%s %s) = %v, but the table says Auth %v", route.Method, route.Path, isPublic, route.Auth)
		}
	}
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/v1/auth/login", true},
		{"POST", "/v1/auth/refresh", true},
		{"GET", "/v1/collab", true},
		{"GET", "/v1/auth/login", false},
		{"POST", "/v1/auth/logout", false},
		{"GET", "/v1/auth/me", false},
		{"GET", "/v1/apps", false},
	} {
		if got := public(httptest.NewRequest(c.method, c.path, nil)); got != c.want {
			t.Errorf("public(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}
