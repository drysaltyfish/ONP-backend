package query_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/query"
)

// TestPageDefaultSizeConvergesToTheTenantCap pins the service seam behind the
// HTTP entries of a page read (ticket 12): Request.Limit == 0 means the
// request carried no limit, and the default page size is a server value that
// converges to the tenant cap instead of being judged against it. Only an
// explicit limit can exceed the cap.
func TestPageDefaultSizeConvergesToTheTenantCap(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 3)
	h.setPageLimit(f.tenant, 3)

	page, err := h.query.Page(h.ctx(f.tenant, f.owner), f.table, query.Request{})
	if err != nil {
		t.Fatalf("a read without limit under a lowered cap must not fail: %v", err)
	}
	// The absence of a limit defaults to the cap: all three seeded rows fit and
	// the item count is bounded by the cap, not by 100.
	if len(page.Items) != 3 {
		t.Fatalf("items = %d, want 3 (the converged page size)", len(page.Items))
	}

	// An explicit limit above the cap is still refused, and the details name
	// the requested value and the effective cap.
	_, err = h.query.Page(h.ctx(f.tenant, f.owner), f.table, query.Request{Limit: 4})
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected typed error, got %v", err)
	}
	if e.Code != "limit.page_size_exceeded" || e.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %s/%d, want limit.page_size_exceeded/422", e.Code, e.Status)
	}
	if current, _ := e.Details["current"].(int); current != 4 {
		t.Fatalf("details.current = %v, want 4", e.Details["current"])
	}
	if limit, _ := e.Details["limit"].(int); limit != 3 {
		t.Fatalf("details.limit = %v, want 3", e.Details["limit"])
	}
}
