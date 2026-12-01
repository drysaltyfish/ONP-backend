// The end-to-end case of refactor-07 ticket 12: a tenant that lowers
// limit.page_size must keep its plain list reads working.
package app_test

import (
	"fmt"
	"net/http"
	"testing"
)

// TestPageSizeDefaultConvergesToTheTenantCap is the HTTP-level case of ticket
// 12. The default page size is a server value, so a request without ?limit
// must be served with the default converged to the tenant cap instead of the
// default being judged against that cap.
//
// Before the fix it answered 422 limit.page_size_exceeded, because the
// resolver compared the default 100 with the lowered cap of 50.
func TestPageSizeDefaultConvergesToTheTenantCap(t *testing.T) {
	run := newM2Run(t)
	const cap = 30
	run.owner.do(http.MethodPut, "/v1/admin/limits", map[string]any{
		"limit.page_size": cap,
	}).must(http.StatusNoContent)

	// More rows than the cap, so the answer's length tells which page size the
	// absent limit resolved to. The sample stays below the tenant table count
	// limit (50): every created app also creates its starter table.
	const apps = cap + 10
	for i := 0; i < apps; i++ {
		run.owner.do(http.MethodPost, "/v1/apps", map[string]any{
			"name": fmt.Sprintf("page-limit-app-%02d", i),
		}).must(http.StatusCreated)
	}

	// A request without ?limit is served, and the default page size is the cap.
	page := run.owner.do(http.MethodGet, "/v1/apps", nil).must(http.StatusOK)
	if got := len(page.items()); got != cap {
		t.Fatalf("GET /v1/apps without limit under a %d page cap returned %d rows, want %d: %s",
			cap, got, cap, page.raw)
	}
	if total := page.number("total"); total != apps {
		t.Fatalf("total = %v, want %d: %s", total, apps, page.raw)
	}

	// An explicit limit above the cap is still refused, with the documented
	// code: the fix narrows the default, not the cap.
	over := run.owner.do(http.MethodGet, fmt.Sprintf("/v1/apps?limit=%d", cap+1), nil)
	if code := over.mustFail(http.StatusUnprocessableEntity); code != "limit.page_size_exceeded" {
		t.Fatalf("code = %q, want limit.page_size_exceeded: %s", code, over.raw)
	}
}
