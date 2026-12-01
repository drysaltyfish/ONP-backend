// The list endpoints of the audit, policy, identity, notification and comment
// slices resolve their page size through the tenant configuration, like every
// other list of the service.
package app_test

import (
	"net/http"
	"testing"
)

// TestTenantPageCapAppliesToEveryListEndpoint is the review finding of ticket
// 35: eight list endpoints passed no limit provider to the pagination entry
// point, so a tenant that lowered limit.page_size still served ?limit=1000.
// The provider is the same configuration snapshot the other lists read, so the
// lowered cap is a 422 on each of them.
func TestTenantPageCapAppliesToEveryListEndpoint(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	recordID, _ := run.record(table.tableID, map[string]any{table.title: "x"})["id"].(string)
	const cap = 30
	run.owner.do(http.MethodPut, "/v1/admin/limits", map[string]any{
		"limit.page_size": cap,
	}).must(http.StatusNoContent)

	// Every list a tenant can read is capped by its own limit.page_size. The
	// platform tenant list is not one of them: it is a cross-tenant read whose
	// caller has no active tenant, so the platform cap applies and the request
	// stays served.
	for _, path := range []string{
		"/v1/users?limit=1000",
		"/v1/groups?limit=1000",
		"/v1/apps/" + table.appID + "/roles?limit=1000",
		"/v1/apps/" + table.appID + "/role-bindings?limit=1000",
		"/v1/notifications?limit=1000",
		"/v1/records/" + recordID + "/comments?limit=1000",
		"/v1/admin/audit?limit=1000",
		"/v1/admin/alerts?limit=1000",
	} {
		res := run.owner.do(http.MethodGet, path, nil)
		if code := res.mustFail(http.StatusUnprocessableEntity); code != "limit.page_size_exceeded" {
			t.Fatalf("GET %s: code = %q, want limit.page_size_exceeded: %s", path, code, res.raw)
		}
	}
	run.platform.do(http.MethodGet, "/v1/tenants?limit=1000", nil).must(http.StatusOK)

	// A page size inside the cap is still served: the provider narrows the cap,
	// it does not disable the lists.
	run.owner.do(http.MethodGet, "/v1/notifications?limit=10", nil).must(http.StatusOK)
}
